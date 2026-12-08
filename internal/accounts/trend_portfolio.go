package accounts

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"portexa/internal/marketrest"
	"portexa/internal/storage"
)

type portfolioSlot struct {
	alignedFromMS, alignedToMS int64
	maxSkewMS                  int64
	point                      TrendPoint
	balance, equity, credit    decimal.Decimal
	floating                   decimal.Decimal
}

// Portfolio points are complete valuations of their historical membership,
// never the sum of whatever accounts happen to have responded. Financial
// returns and capital-flow reconciliation are deliberately separate reports.
func (s *Service) PortfolioTrend(ctx context.Context, input TrendRequest) (TrendSeries, error) {
	view, err := s.validateTrend(input)
	view.Scope, view.Unit = "portfolio", "USD"
	view.NativeCurrency, view.Currencies = "USD", []string{"USD"}
	view.CanConvertUSD = true
	view.AlignmentMS, view.MaxSampleAgeMS = trendAlignmentMS, trendMaxAgeMS
	if err != nil {
		return view, err
	}
	if input.Unit != "USD" {
		return view, &InputError{"组合走势仅支持USD"}
	}
	var accounts []storage.Account
	if err = s.Store.Read.WithContext(ctx).Select("id,server_id,label,login,currency,usd_scale,unit_revision,unit_verified_at_ms,included_at_ms,removed_at_ms,created_at_ms").
		Where("created_at_ms<? AND (removed_at_ms IS NULL OR removed_at_ms>=?)", input.ToMS, input.FromMS).
		Order("id").Find(&accounts).Error; err != nil {
		return view, err
	}
	start := (input.FromMS + trendAlignmentMS - 1) / trendAlignmentMS * trendAlignmentMS
	slots := make([]portfolioSlot, max(0, int((input.ToMS-start+trendAlignmentMS-1)/trendAlignmentMS)))
	for i := range slots {
		slots[i].point = TrendPoint{TimeMS: start + int64(i)*trendAlignmentMS, Currency: "USD", CadenceKnown: true}
	}
	boundaries := []int64{}
	for _, account := range accounts {
		if account.IncludedAtMS == nil {
			if account.USDScale != nil {
				view.PendingAccounts++
			} else {
				view.ExcludedAccounts++
			}
			continue
		}
		boundaries = append(boundaries, *account.IncludedAtMS)
		if view.IncludedFromMS == 0 || *account.IncludedAtMS < view.IncludedFromMS {
			view.IncludedFromMS = *account.IncludedAtMS
		}
		if account.RemovedAtMS != nil {
			boundaries = append(boundaries, *account.RemovedAtMS)
		}
		var changes []storage.AccountUnitChange
		if err := s.Store.Read.WithContext(ctx).Where("account_id=? AND effective_at_ms<?", account.ID, input.ToMS).
			Order("effective_at_ms,unit_revision").Find(&changes).Error; err != nil {
			return view, err
		}
		for _, change := range changes {
			boundaries = append(boundaries, change.EffectiveAtMS)
		}
		if err := s.addPortfolioAccount(ctx, account, input, slots, changes, &view); err != nil {
			return view, err
		}
		for _, event := range []struct {
			at   *int64
			kind string
		}{{account.IncludedAtMS, "account_included"}, {account.RemovedAtMS, "account_removed"}} {
			if event.at != nil && *event.at >= input.FromMS && *event.at < input.ToMS {
				view.Events = append(view.Events, TrendEvent{TimeMS: *event.at, Kind: event.kind, AccountID: account.ID, Currency: "USD"})
			}
		}
	}
	sort.Slice(boundaries, func(i, j int) bool { return boundaries[i] < boundaries[j] })
	reducer := newTrendReducer(input.FromMS, input.ToMS)
	segment, boundaryIndex := int64(0), 0
	previousValid := false
	for i := range slots {
		slot := &slots[i]
		p := slot.point
		changed := false
		for boundaryIndex < len(boundaries) && boundaries[boundaryIndex] <= p.TimeMS {
			changed = true
			boundaryIndex++
		}
		if len(p.MissingAccounts) > 0 {
			p.MissingAccounts = uniqueSortedStrings(p.MissingAccounts)
		}
		valid := p.ExpectedAccounts > 0 && p.ExpectedAccounts == p.IncludedAccounts
		skewLimit := max(trendMaxAgeMS, slot.maxSkewMS)
		if valid && slot.alignedToMS-slot.alignedFromMS > skewLimit {
			p.Reason, valid = "sampling_skew", false
		}
		if valid {
			if p.RestCarried {
				view.RestCarriedPoints++
			}
			p.Balance, p.Equity, p.Credit, p.FloatingNetProfit = &slot.balance, &slot.equity, &slot.credit, &slot.floating
			view.LastObservedToMS = max(view.LastObservedToMS, p.ObservedToMS)
		} else if p.ExpectedAccounts == 0 {
			p.Reason = "no_members"
		}
		if changed || !valid || !previousValid {
			segment++
		}
		p.Segment = segment
		reducer.add(p)
		previousValid = valid
	}
	reducer.finish(&view)
	view.Stale = view.Stale || view.LastObservedToMS == 0
	if err := s.trendFundEvents(ctx, accounts, input, &view); err != nil {
		return view, err
	}
	sort.SliceStable(view.Events, func(i, j int) bool { return view.Events[i].TimeMS < view.Events[j].TimeMS })
	return view, nil
}

func (s *Service) addPortfolioAccount(ctx context.Context, account storage.Account, input TrendRequest, slots []portfolioSlot, changes []storage.AccountUnitChange, view *TrendSeries) error {
	index, changeIndex := 0, -1
	missingLabel := trendAccountLabel(account)
	var last *storage.Snapshot
	var tail *storage.Snapshot
	var source *analyticsSource
	var sourceUntil int64
	fill := func(until int64, bridge bool) {
		for index < len(slots) && slots[index].point.TimeMS < until {
			slot := &slots[index]
			p := &slot.point
			index++
			for changeIndex+1 < len(changes) && changes[changeIndex+1].EffectiveAtMS <= p.TimeMS {
				changeIndex++
			}
			if p.TimeMS < *account.IncludedAtMS || account.RemovedAtMS != nil && p.TimeMS >= *account.RemovedAtMS {
				continue
			}
			p.ExpectedAccounts++
			maxAge := trendMaxAgeMS
			if last != nil {
				maxAge = effectiveMaxAgeMS(*last)
			}
			if last == nil || (!bridge && p.TimeMS-last.ObservedToMS > maxAge) || last.ObservedToMS-last.ObservedFromMS > trendMaxAgeMS {
				p.Reason = "missing_samples"
				p.MissingAccounts = append(p.MissingAccounts, missingLabel)
				continue
			}
			if last.USDScale == nil || last.NativeCurrency != "USD" && last.NativeCurrency != "USC" {
				p.Reason = "unit_unconfirmed"
				continue
			}
			if changeIndex >= 0 && changes[changeIndex].UnitRevision != last.UnitRevision {
				p.Reason = "unit_changed"
				continue
			}
			if p.IncludedAccounts == 0 || last.ObservedFromMS < p.ObservedFromMS {
				p.ObservedFromMS = last.ObservedFromMS
			}
			p.ObservedToMS = max(p.ObservedToMS, last.ObservedToMS)
			p.IncludedAccounts++
			alignedFrom, alignedTo := last.ObservedFromMS, last.ObservedToMS
			if p.TimeMS-last.ObservedToMS > maxAge {
				p.RestCarried = true
				alignedFrom, alignedTo = p.TimeMS, p.TimeMS
			}
			slot.maxSkewMS = max(slot.maxSkewMS, maxAge)
			view.MaxSampleAgeMS = max(view.MaxSampleAgeMS, maxAge)
			if slot.alignedFromMS == 0 || alignedFrom < slot.alignedFromMS {
				slot.alignedFromMS = alignedFrom
			}
			slot.alignedToMS = max(slot.alignedToMS, alignedTo)
			scale := *last.USDScale
			slot.balance = slot.balance.Add(last.Balance.Mul(scale))
			slot.equity = slot.equity.Add(last.Equity.Mul(scale))
			slot.credit = slot.credit.Add(last.Credit.Mul(scale))
			slot.floating = slot.floating.Add(last.FloatingNetProfit.Mul(scale))
		}
	}
	padding := (marketrest.Interval + marketrest.Grace).Milliseconds()
	err := s.visitPortfolioSnapshots(ctx, account.ID, max(0, input.FromMS-padding), min(input.ToMS+padding, s.Now().UnixMilli()+1), func(snapshot storage.Snapshot) error {
		bridge := false
		if last != nil {
			if restPairPossible(*last, snapshot) {
				var err error
				if source == nil || snapshot.ObservedToMS >= sourceUntil {
					_, end, _, boundsErr := snapshotRestBounds(s.Store.Read.WithContext(ctx), *last, time.UnixMilli(last.ObservedToMS))
					if boundsErr != nil {
						return boundsErr
					}
					// Rest proofs only need the bracketing snapshots' window. Loading
					// the full chart range needlessly decodes every weekday trade.
					sourceUntil = min(end.UnixMilli(), input.ToMS+padding)
					source, err = s.analyticsSource(ctx, account, AnalyticsRequest{FromMS: last.ObservedFromMS - 999, ToMS: sourceUntil, Unit: "USD"})
					if err != nil {
						return err
					}
				}
				bridge, err = s.restBridge(ctx, source, *last, snapshot, "USD")
				if err != nil {
					return err
				}
			} else if shortStableBridge(*last, snapshot) {
				bridge = true
			}
		}
		fill(snapshot.ObservedToMS, bridge)
		last = &snapshot
		if snapshot.ObservedToMS <= min(input.ToMS, s.Now().UnixMilli()) {
			tail = &snapshot
		}
		return nil
	})
	if err != nil {
		return err
	}
	fill(input.ToMS, false)
	at := min(input.ToMS, s.Now().UnixMilli())
	if analyticsMember(account, at-1) {
		limit := trendMaxAgeMS
		if tail != nil {
			limit = effectiveMaxAgeMS(*tail)
			if tail.RestVerified {
				if _, _, closed, err := snapshotRestBounds(s.Store.Read.WithContext(ctx), *tail, time.UnixMilli(at)); err != nil {
					return err
				} else if closed {
					limit = max(limit, (marketrest.Interval + marketrest.Grace).Milliseconds())
				}
			}
		}
		view.Stale = view.Stale || tail == nil || at-tail.ObservedToMS > limit
	}
	return ctx.Err()
}

func trendAccountLabel(account storage.Account) string {
	if label := strings.TrimSpace(account.Label); label != "" {
		return label
	}
	if account.Login != 0 {
		return strconv.FormatUint(account.Login, 10)
	}
	return account.ID
}

func uniqueSortedStrings(items []string) []string {
	sort.Strings(items)
	return slices.Compact(items)
}
