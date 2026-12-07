package accounts

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/shopspring/decimal"
	"portexa/internal/storage"
)

type usdScaleKey struct {
	accountID    string
	unitRevision int64
	currency     string
}

// Markers are annotations only. They never adjust an asset curve or imply that
// the absence of markers proves complete cash-flow coverage.
func (s *Service) trendFundEvents(ctx context.Context, accounts []storage.Account, input TrendRequest, view *TrendSeries) error {
	const eventLimit = 500
	remaining := eventLimit
	calendar := map[string][]timeRuleEntry{}
	scaleCache := map[usdScaleKey]*decimal.Decimal{}
	for _, account := range accounts {
		if remaining <= 0 {
			view.EventsTruncated = true
			break
		}
		if view.Scope == "portfolio" && account.IncludedAtMS == nil {
			continue
		}
		entries, found := calendar[account.ServerID]
		if !found {
			var server storage.Server
			if err := s.Store.Read.WithContext(ctx).First(&server, "id=?", account.ServerID).Error; err != nil {
				return err
			}
			margin := int64(26 * time.Hour / time.Millisecond)
			var err error
			entries, _, err = historicalTimeEntries(ctx, s.Store.Read, server, max(0, input.FromMS-margin), input.ToMS+margin)
			if err != nil {
				return err
			}
			calendar[account.ServerID] = entries
		}
		var orders []analyticsOrder
		if err := withClassification(currentHistory(s.Store.Read.WithContext(ctx), account.ID)).
			Where("o.command=6 AND o.event_time_wall>=? AND o.event_time_wall<?",
				max(0, input.FromMS/1000-12*3600), input.ToMS/1000+14*3600).
			Select("o.*,c.category AS manual_category,c.based_trade_revision AS manual_based_revision,c.revision AS manual_revision").
			Order("o.event_time_wall,o.ticket").Limit(remaining + 1).Scan(&orders).Error; err != nil {
			return err
		}
		if len(orders) > remaining {
			view.EventsTruncated = true
			orders = orders[:remaining]
		}
		remaining -= len(orders)
		var wallRanges [][2]int64
		wallRangesReady := false
		for _, order := range orders {
			var category string
			if order.ManualCategory != nil && order.ManualBasedRevision != nil && *order.ManualBasedRevision == order.Revision {
				category = *order.ManualCategory
			} else {
				category, _, _ = currentAutomaticFundResult(order.HistoryOrder)
			}
			if category != "deposit" && category != "withdrawal" {
				continue
			}
			stamp, confirmed := historyOrderUTC(order.HistoryOrder, entries)
			if !confirmed {
				if !wallRangesReady {
					wallRanges = eventWallRanges(entries, input.FromMS, input.ToMS)
					wallRangesReady = true
				}
				if wallCouldAffect(order.EventTimeWall, wallRanges) {
					view.UnplacedEvents++
				}
				continue
			}
			if stamp < input.FromMS || stamp >= input.ToMS {
				continue
			}
			if view.Scope == "portfolio" && (stamp < *account.IncludedAtMS || account.RemovedAtMS != nil && stamp >= *account.RemovedAtMS) {
				continue
			}
			amount, currency := order.NetProfit, order.NativeCurrency
			if input.Unit == "USD" {
				sKey := usdScaleKey{accountID: account.ID, unitRevision: order.UnitRevision, currency: currency}
				scale, cached := scaleCache[sKey]
				if !cached {
					var snapshot storage.Snapshot
					found := s.Store.Read.WithContext(ctx).Select("usd_scale").
						Where("account_id=? AND unit_revision=? AND native_currency=? AND usd_scale IS NOT NULL", account.ID, order.UnitRevision, currency).
						Limit(1).Find(&snapshot)
					if found.Error != nil {
						return found.Error
					}
					scale = snapshot.USDScale
					scaleCache[sKey] = scale
				}
				if scale == nil {
					view.UnplacedEvents++
					continue
				}
				amount, currency = amount.Mul(*scale), "USD"
			}
			if len(view.Events) >= eventLimit {
				view.EventsTruncated = true
				break
			}
			view.Events = append(view.Events, TrendEvent{TimeMS: stamp, Kind: category,
				AccountID: account.ID, Ticket: order.Ticket, Amount: &amount, Currency: currency})
		}
	}
	sort.SliceStable(view.Events, func(i, j int) bool { return view.Events[i].TimeMS < view.Events[j].TimeMS })
	return nil
}

func trendTimeEntries(rules []serverTimeRule, from, to int64) []timeRuleEntry {
	byStart := map[int64]timeRuleEntry{}
	for _, rule := range rules {
		var list []timeRuleEntry
		if json.Unmarshal([]byte(rule.RulesJSON), &list) == nil {
			for _, entry := range list {
				byStart[entry.FromUTCMS] = entry
			}
		}
	}
	entries := make([]timeRuleEntry, 0, len(byStart))
	for _, entry := range byStart {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].FromUTCMS < entries[j].FromUTCMS })
	selected := []timeRuleEntry{}
	for i, entry := range entries {
		if i+1 < len(entries) && (entry.UntilUTCMS == nil || *entry.UntilUTCMS > entries[i+1].FromUTCMS) {
			until := entries[i+1].FromUTCMS
			entry.UntilUTCMS = &until
		}
		if entry.FromUTCMS < to && (entry.UntilUTCMS == nil || *entry.UntilUTCMS > from) {
			selected = append(selected, entry)
		}
	}
	return selected
}

// Try the actual offsets around the wall date, then require a unique inverse
// under a rule effective at that UTC instant. DST repeated/nonexistent times
// and expired observed offsets cannot become supposedly confirmed markers.
func historyOrderUTC(order storage.HistoryOrder, entries []timeRuleEntry) (int64, bool) {
	if len(entries) == 0 {
		return 0, false
	}
	wall := int64(order.EventTimeWall) * 1000
	if order.MT5WallTimeMS != nil {
		wall = *order.MT5WallTimeMS
	}
	const maxOffsetMS = int64(15 * time.Hour / time.Millisecond)
	minStamp := wall - maxOffsetMS
	maxStamp := wall + maxOffsetMS
	start, end := 0, len(entries)
	if len(entries) > 1 {
		end = sort.Search(len(entries), func(i int) bool { return entries[i].FromUTCMS > maxStamp })
		if end == 0 {
			return 0, false
		}
		idx := sort.Search(end, func(i int) bool { return entries[i].FromUTCMS >= minStamp })
		if idx > 0 {
			start = idx - 1
		}
	}
	var candidate int64
	candidateCount := 0
	addCandidate := func(stamp int64) bool {
		if candidateCount == 0 {
			candidate = stamp
			candidateCount = 1
			return true
		}
		if candidate == stamp {
			return true
		}
		candidateCount = 2
		return false
	}
	for i := start; i < end; i++ {
		entry := entries[i]
		if entry.UntilUTCMS != nil && *entry.UntilUTCMS <= minStamp {
			continue
		}
		switch entry.Kind {
		case "observed_offset":
			if entry.UntilUTCMS == nil || entry.PolicyID != "trade-events-v1" ||
				entry.OffsetMinutes < -720 || entry.OffsetMinutes > 840 || entry.OffsetMinutes%15 != 0 {
				continue
			}
			stamp := wall - int64(entry.OffsetMinutes)*60_000
			if stamp >= entry.FromUTCMS && stamp < *entry.UntilUTCMS {
				if !addCandidate(stamp) {
					return 0, false
				}
			}
		case "broker_us_dst":
			if entry.Zone != "America/New_York" {
				continue
			}
			newYork, err := entry.loadLocation()
			if err != nil {
				continue
			}
			for _, offsetSec := range [2]int64{7200, 10800} {
				stamp := wall - offsetSec*1000
				if stamp < entry.FromUTCMS || (entry.UntilUTCMS != nil && stamp >= *entry.UntilUTCMS) {
					continue
				}
				actualSec := int64(7200)
				if time.UnixMilli(stamp).In(newYork).IsDST() {
					actualSec = 10800
				}
				if actualSec == offsetSec {
					if !addCandidate(stamp) {
						return 0, false
					}
				}
			}
		case "iana":
			if entry.Zone == "Local" {
				continue
			}
			zone, err := entry.loadLocation()
			if err != nil {
				continue
			}
			const probeRadiusMS = int64(36 * time.Hour / time.Millisecond)
			center := time.UnixMilli(wall).In(zone)
			_, centerOffset := center.Zone()
			zStart, zEnd := center.ZoneBounds()
			if (zStart.IsZero() || zStart.UnixMilli() <= wall-probeRadiusMS) &&
				(zEnd.IsZero() || zEnd.UnixMilli() >= wall+probeRadiusMS) {
				stamp := wall - int64(centerOffset)*1000
				if stamp >= entry.FromUTCMS && (entry.UntilUTCMS == nil || stamp < *entry.UntilUTCMS) {
					_, actual := time.UnixMilli(stamp).In(zone).Zone()
					if actual == centerOffset {
						if !addCandidate(stamp) {
							return 0, false
						}
					}
				}
				continue
			}
			var offsets [16]int
			nOffsets := 0
			for hours := -36; hours <= 36; hours += 6 {
				probe := time.UnixMilli(wall + int64(hours)*int64(time.Hour/time.Millisecond))
				_, offset := probe.In(zone).Zone()
				dup := false
				for k := 0; k < nOffsets; k++ {
					if offsets[k] == offset {
						dup = true
						break
					}
				}
				if !dup && nOffsets < len(offsets) {
					offsets[nOffsets] = offset
					nOffsets++
				}
			}
			for k := 0; k < nOffsets; k++ {
				offset := offsets[k]
				stamp := wall - int64(offset)*1000
				if stamp < entry.FromUTCMS || (entry.UntilUTCMS != nil && stamp >= *entry.UntilUTCMS) {
					continue
				}
				_, actual := time.UnixMilli(stamp).In(zone).Zone()
				if actual == offset {
					if !addCandidate(stamp) {
						return 0, false
					}
				}
			}
		}
	}
	if candidateCount == 1 {
		return candidate, true
	}
	return 0, false
}
