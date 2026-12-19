package accounts

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/analytics"
	"portexa/internal/storage"
)

type analyticsPortfolio struct{ input analytics.Input }

func newAnalyticsPortfolio(from, to int64, memberCap int) *analyticsPortfolio {
	count := int((to-from)/analytics.Minute) + 1
	p := &analyticsPortfolio{input: analytics.Input{FromMS: from, ToMS: to, Currency: "USD", Label: "portfolio",
		Samples: make([]analytics.Sample, count), Coverage: make([]bool, count-1), Events: []analytics.Event{}, LedgerReasons: []string{},
		UnresolvedTimesByDay: map[string]int{}}}
	var windowsBuf []analytics.ValuationWindow
	if memberCap > 0 && count > 0 {
		windowsBuf = make([]analytics.ValuationWindow, count*memberCap)
	}
	for i := range p.input.Samples {
		p.input.Samples[i].TimeMS = from + int64(i)*analytics.Minute
		if memberCap > 0 {
			off := i * memberCap
			p.input.Samples[i].Windows = windowsBuf[off : off : off+memberCap]
		}
	}
	for i := range p.input.Coverage {
		p.input.Coverage[i] = true
	}
	return p
}

func analyticsMember(a storage.Account, at int64) bool {
	return a.IncludedAtMS != nil && at >= *a.IncludedAtMS && (a.RemovedAtMS == nil || at < *a.RemovedAtMS)
}

func (s *Service) addAnalyticsPortfolio(ctx context.Context, tx *gorm.DB, p *analyticsPortfolio, source *analyticsSource) error {
	a, input := source.account, &p.input
	input.Fingerprint += source.account.ID + ":" + source.input.Fingerprint + "|"
	input.RawSamples += source.input.RawSamples
	active := false
	startIdx, endIdx := 0, len(source.input.Samples)
	if a.IncludedAtMS != nil && *a.IncludedAtMS > input.FromMS {
		startIdx = int((*a.IncludedAtMS - input.FromMS + analytics.Minute - 1) / analytics.Minute)
	}
	if a.RemovedAtMS != nil {
		remEnd := int((*a.RemovedAtMS - input.FromMS + analytics.Minute - 1) / analytics.Minute)
		if remEnd < endIdx {
			endIdx = remEnd
		}
	}
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx > len(source.input.Samples) {
		endIdx = len(source.input.Samples)
	}
	for i := startIdx; i < endIdx; i++ {
		sample := source.input.Samples[i]
		if !analyticsMember(a, sample.TimeMS) {
			continue
		}
		active = true
		slot := &input.Samples[i]
		slot.Expected++
		if sample.Reason != "" {
			slot.Reason = sample.Reason
			continue
		}
		slot.Included++
		alignedFrom, alignedTo := sample.ObservedFromMS, sample.ObservedToMS
		if sample.RestCarried {
			alignedFrom, alignedTo = sample.TimeMS, sample.TimeMS
		}
		if slot.AlignedFromMS == 0 || alignedFrom < slot.AlignedFromMS {
			slot.AlignedFromMS = alignedFrom
		}
		slot.AlignedToMS = max(slot.AlignedToMS, alignedTo)
		slot.RestCarried = slot.RestCarried || sample.RestCarried
		if len(sample.Windows) > 0 {
			slot.Windows = append(slot.Windows, sample.Windows...)
		} else {
			slot.Windows = append(slot.Windows, analytics.ValuationWindow{
				AccountID: a.ID,
				FromMS:    sample.ObservedFromMS,
				ToMS:      sample.ObservedToMS,
			})
		}
		slot.UnknownCadence = slot.UnknownCadence || sample.UnknownCadence
		if slot.ObservedFromMS == 0 || sample.ObservedFromMS < slot.ObservedFromMS {
			slot.ObservedFromMS = sample.ObservedFromMS
		}
		slot.ObservedToMS = max(slot.ObservedToMS, sample.ObservedToMS)
		if slot.Included == 1 {
			slot.Balance = sample.Balance
			slot.Credit = sample.Credit
			slot.Equity = sample.Equity
			slot.Floating = sample.Floating
			slot.Tolerance = sample.Tolerance
		} else {
			slot.Balance = slot.Balance.Add(sample.Balance)
			if !sample.Credit.IsZero() {
				slot.Credit = slot.Credit.Add(sample.Credit)
			}
			slot.Equity = slot.Equity.Add(sample.Equity)
			if !sample.Floating.IsZero() {
				slot.Floating = slot.Floating.Add(sample.Floating)
			}
			slot.Tolerance = slot.Tolerance.Add(sample.Tolerance)
		}
		slot.MaxAgeMS = max(slot.MaxAgeMS, sample.MaxAgeMS)
	}
	covStart, covEnd := 0, len(input.Coverage)
	if a.IncludedAtMS != nil {
		if *a.IncludedAtMS > input.FromMS {
			covStart = int((*a.IncludedAtMS - input.FromMS) / analytics.Minute)
		}
		if a.RemovedAtMS != nil {
			remCov := int((*a.RemovedAtMS - input.FromMS + analytics.Minute - 1) / analytics.Minute)
			if remCov < covEnd {
				covEnd = remCov
			}
		}
		if covStart < 0 {
			covStart = 0
		}
		if covEnd > len(input.Coverage) {
			covEnd = len(input.Coverage)
		}
		for i := covStart; i < covEnd; i++ {
			from, to := input.FromMS+int64(i)*analytics.Minute, input.FromMS+int64(i+1)*analytics.Minute
			if source.input.Coverage[i] || *a.IncludedAtMS >= to || (a.RemovedAtMS != nil && *a.RemovedAtMS <= from) {
				continue
			}
			input.Coverage[i] = false
			if n := len(input.HistoryGaps); n > 0 && input.HistoryGaps[n-1].AccountID == a.ID && input.HistoryGaps[n-1].ToMS == from {
				input.HistoryGaps[n-1].ToMS = to
			} else {
				input.HistoryGaps = append(input.HistoryGaps, analytics.HistoryGap{AccountID: a.ID, FromMS: from, ToMS: to})
			}
		}
	}
	if !active {
		return nil
	}
	input.LedgerReasons = append(input.LedgerReasons, source.input.LedgerReasons...)
	for _, issue := range source.input.ScopedReasons {
		if analyticsMember(a, issue.FromMS) {
			input.ScopedReasons = append(input.ScopedReasons, issue)
		}
	}
	// This source is also the contribution row. Retain the common ranking
	// period, but only count intervals fully inside membership for estimates.
	// The portfolio has already consumed its own entry/exit minute coverage.
	clear(source.input.Coverage[:min(startIdx, len(source.input.Coverage))])
	clear(source.input.Coverage[max(0, endIdx-1):])
	if len(source.unresolvedWalls) > 0 {
		source.input.UnresolvedTimes = source.unresolvedInMembership(input.FromMS, input.ToMS)
		input.UnresolvedTimes += source.input.UnresolvedTimes
		for _, day := range analytics.CalendarDays(input.FromMS, input.ToMS) {
			count := source.unresolvedInMembership(day.FromMS, day.ToMS)
			source.input.UnresolvedTimesByDay[day.Date] = count
			input.UnresolvedTimesByDay[day.Date] += count
		}
	}
	for _, event := range source.input.Events {
		if !analyticsMember(a, event.TimeMS) {
			continue
		}
		input.Events = append(input.Events, event)
		if event.TimeMS >= input.FromMS && event.TimeMS < input.ToMS && (event.Kind == "unclassified" || event.Kind == "adjustment") {
			input.Unclassified++
		}
	}
	if a.IncludedAtMS != nil && *a.IncludedAtMS > input.FromMS && *a.IncludedAtMS < input.ToMS {
		var first storage.Snapshot
		found := tx.WithContext(ctx).Where("account_id=? AND observed_to_ms=?", a.ID, *a.IncludedAtMS).Order("id").Limit(1).Find(&first)
		if found.Error != nil {
			return found.Error
		}
		if found.RowsAffected == 0 || first.USDScale == nil || first.UnitRevision != a.UnitRevision {
			input.ScopedReasons = append(input.ScopedReasons, analytics.ScopedReason{FromMS: *a.IncludedAtMS, ToMS: *a.IncludedAtMS + 1, Reason: "membership_unresolved", Capital: true})
		} else {
			balance, credit := first.Balance.Mul(*first.USDScale), first.Credit.Mul(*first.USDScale)
			input.Events = append(input.Events, analytics.Event{TimeMS: *a.IncludedAtMS, AccountID: a.ID, Kind: "membership_in",
				Amount: first.Equity.Sub(first.Credit).Mul(*first.USDScale), SourceRunID: first.SyncRunID,
				BalanceAmount: &balance, CreditAmount: &credit, FloatingCapital: first.FloatingNetProfit.Mul(*first.USDScale)})
		}
	}
	if a.RemovedAtMS != nil && *a.RemovedAtMS > input.FromMS && *a.RemovedAtMS <= input.ToMS {
		var last storage.Snapshot
		found := tx.WithContext(ctx).
			Where("account_id=? AND observed_to_ms<=?", a.ID, *a.RemovedAtMS).
			Order("observed_to_ms DESC, id DESC").
			Limit(1).
			Find(&last)
		if found.Error != nil {
			return found.Error
		}
		validExit := found.RowsAffected > 0 &&
			last.USDScale != nil &&
			last.UnitRevision == a.UnitRevision &&
			(a.Currency == nil || last.NativeCurrency == *a.Currency) &&
			(a.IncludedAtMS == nil || last.ObservedToMS >= *a.IncludedAtMS)
		if !validExit {
			reasonAt := *a.RemovedAtMS
			if reasonAt >= input.ToMS {
				reasonAt = input.ToMS - 1
			}
			input.ScopedReasons = append(input.ScopedReasons, analytics.ScopedReason{FromMS: reasonAt, ToMS: reasonAt + 1, Reason: "membership_unresolved", Capital: true})
		} else {
			balance := last.Balance.Mul(*last.USDScale).Neg()
			credit := last.Credit.Mul(*last.USDScale).Neg()
			floating := last.FloatingNetProfit.Mul(*last.USDScale).Neg()
			amount := last.Equity.Sub(last.Credit).Mul(*last.USDScale).Neg()
			eventTime := *a.RemovedAtMS
			if eventTime%analytics.Minute == 0 {
				eventTime--
			}
			input.Events = append(input.Events, analytics.Event{
				TimeMS:          eventTime,
				AccountID:       a.ID,
				Kind:            "membership_out",
				Amount:          amount,
				SourceRunID:     last.SyncRunID,
				BalanceAmount:   &balance,
				CreditAmount:    &credit,
				FloatingCapital: floating,
			})
			input.Fingerprint += fmt.Sprintf("membership-out:%s:%s:%d|", a.ID, last.ID, last.ObservedToMS)
		}
	}
	return nil
}

func (s *Service) finishAnalyticsPortfolio(ctx context.Context, tx *gorm.DB, p *analyticsPortfolio, sources []*analyticsSource, view *AnalyticsReport) error {
	input := &p.input
	sourceByID := make(map[string]*analyticsSource, len(sources))
	for _, source := range sources {
		sourceByID[source.account.ID] = source
	}
	// A transfer initiated before the selected range may still be in transit.
	// Do not erase it merely because the outgoing event predates the chart.
	seen := make(map[string]bool, len(input.Events))
	for _, event := range input.Events {
		if event.Kind == "transfer_in" || event.Kind == "transfer_out" {
			seen[transferKey(event)] = true
		}
	}
	type priorDayKey struct {
		serverID string
		day      int64
	}
	priorEntries := map[priorDayKey][]timeRuleEntry{}
	for _, source := range sources {
		if source.account.USDScale == nil || source.account.IncludedAtMS == nil {
			continue
		}
		var prior []analyticsOrder
		query := withClassification(currentHistory(tx.WithContext(ctx), source.account.ID)).
			Where("o.command=6 AND o.event_time_wall<?", input.FromMS/1000+24*3600).
			Where(`(CASE WHEN c.based_trade_revision=o.revision THEN c.category ELSE o.automatic_category END)='transfer_out'
				OR (c.based_trade_revision IS NOT o.revision AND o.automatic_rule_version<>?)`, FundingRuleVersion).
			Select("o.*,c.category AS manual_category,c.based_trade_revision AS manual_based_revision,c.revision AS manual_revision").
			Order("o.event_time_wall,o.ticket").Limit(10_001)
		if err := query.Scan(&prior).Error; err != nil {
			return err
		}
		if len(prior) > 10_000 {
			return &InputError{"待核对历史转账过多，请先查看单账户分析"}
		}
		for _, order := range prior {
			kind, key := classificationKey(order)
			if kind != "transfer_out" {
				continue
			}
			stamp, ok := historyOrderUTC(order.HistoryOrder, source.entries)
			if !ok {
				wall := int64(order.EventTimeWall) * 1000
				const margin = int64(14 * time.Hour / time.Millisecond)
				dayKey := priorDayKey{serverID: source.server.ID, day: wall / (24 * 3600 * 1000)}
				entries, cached := priorEntries[dayKey]
				if !cached {
					dayStart := dayKey.day * 24 * 3600 * 1000
					var err error
					entries, _, err = historicalTimeEntries(ctx, tx, source.server, max(0, dayStart-margin), dayStart+24*3600*1000+margin)
					if err != nil {
						return err
					}
					priorEntries[dayKey] = entries
				}
				stamp, ok = historyOrderUTC(order.HistoryOrder, entries)
			}
			if !ok {
				input.CapitalReasons = append(input.CapitalReasons, "transfer_unresolved")
				continue
			}
			if stamp >= input.FromMS || !analyticsMember(source.account, stamp) {
				continue
			}
			event := analytics.Event{TimeMS: stamp, AccountID: source.account.ID, Ticket: order.Ticket, Revision: order.Revision, Kind: kind,
				Amount: order.NetProfit.Mul(*source.account.USDScale), Classification: key, SourceRunID: order.SourceRunID}
			tKey := transferKey(event)
			if !seen[tKey] {
				input.Events = append(input.Events, event)
				seen[tKey] = true
			}
			input.Fingerprint += fmt.Sprintf("prior-transfer:%s:%s|", tKey, key)
		}
	}
	var matches []storage.TransferMatch
	if err := tx.WithContext(ctx).Where("out_ms<?", input.ToMS).Order("id").Limit(10_001).Find(&matches).Error; err != nil {
		return err
	}
	if len(matches) > 10_000 {
		return &InputError{"历史转账配对过多，请先查看单账户分析"}
	}
	candidates := make([]storage.TransferMatch, 0, len(matches))
	for _, match := range matches {
		outSource, outOK := sourceByID[match.OutAccountID]
		inSource, inOK := sourceByID[match.InAccountID]
		if !outOK || !inOK || !analyticsMember(outSource.account, match.OutMS) || !analyticsMember(inSource.account, match.InMS) {
			continue
		}
		if outSource.account.USDScale == nil || inSource.account.USDScale == nil ||
			outSource.server.ActiveTimeRulesetID == nil || inSource.server.ActiveTimeRulesetID == nil ||
			*outSource.server.ActiveTimeRulesetID != match.OutRuleset || *inSource.server.ActiveTimeRulesetID != match.InRuleset {
			continue
		}
		outKey := fmt.Sprintf("%s:%d:%d", match.OutAccountID, match.OutTicket, match.OutRevision)
		inKey := fmt.Sprintf("%s:%d:%d", match.InAccountID, match.InTicket, match.InRevision)
		if match.InMS <= input.FromMS && !seen[outKey] && !seen[inKey] {
			continue
		}
		candidates = append(candidates, match)
	}
	endpoints, err := batchTransferEndpoints(ctx, tx, sourceByID, candidates)
	if err != nil {
		return err
	}
	matched := map[string]bool{}
	transit := make([]decimal.Decimal, len(input.Samples)+1)
	for _, match := range candidates {
		out := endpoints[transferEndpointKey{accountID: match.OutAccountID, ticket: match.OutTicket, revision: match.OutRevision}]
		in := endpoints[transferEndpointKey{accountID: match.InAccountID, ticket: match.InTicket, revision: match.InRevision}]
		if out == nil || in == nil || out.key != match.OutClassification || in.key != match.InClassification ||
			out.ruleset != match.OutRuleset || in.ruleset != match.InRuleset || out.event.TimeMS != match.OutMS || in.event.TimeMS != match.InMS {
			continue
		}
		matched[transferKey(out.event)], matched[transferKey(in.event)] = true, true
		input.Fingerprint += "match:" + match.ID + "|"
		start := max(0, int((match.OutMS-input.FromMS+analytics.Minute-1)/analytics.Minute))
		end := max(0, int((match.InMS-input.FromMS+analytics.Minute-1)/analytics.Minute))
		start, end = min(start, len(input.Samples)), min(end, len(input.Samples))
		transit[start] = transit[start].Add(match.AmountUSD)
		transit[end] = transit[end].Sub(match.AmountUSD)
	}
	events := []analytics.Event{}
	for _, event := range input.Events {
		if event.Kind == "transfer_in" || event.Kind == "transfer_out" {
			if matched[transferKey(event)] {
				continue
			}
			until := event.TimeMS + 1
			if event.Kind == "transfer_out" {
				until = max(until, input.ToMS)
			}
			input.ScopedReasons = append(input.ScopedReasons, analytics.ScopedReason{FromMS: event.TimeMS, ToMS: until, Reason: "transfer_unresolved", Capital: true})
			if event.TimeMS < input.ToMS && len(view.Transfers) < 100 {
				view.Transfers = append(view.Transfers, event)
			}
		}
		events = append(events, event)
	}
	input.Events = events
	amount := decimal.Zero
	hasMembers := false
	firstMemberIdx := -1
	for i := range input.Samples {
		point := &input.Samples[i]
		if !transit[i].IsZero() {
			amount = amount.Add(transit[i])
		}
		if !amount.IsZero() {
			point.Balance = point.Balance.Add(amount)
			point.Equity = point.Equity.Add(amount)
		}
		skewLimit := max(analytics.MaxAge, point.MaxAgeMS)
		if point.Expected == 0 {
			point.Reason = "no_members"
		} else if point.Expected != point.Included {
			point.Reason = "missing_samples"
		} else if point.AlignedToMS-point.AlignedFromMS > skewLimit {
			point.Reason = "sampling_skew"
		}
		if point.Expected > 0 {
			if firstMemberIdx < 0 {
				firstMemberIdx = i
			}
			hasMembers = true
		}
	}
	if firstMemberIdx > 0 {
		firstMemberMS := input.Samples[firstMemberIdx].TimeMS
		filtered := input.Events[:0]
		for _, event := range input.Events {
			if event.Kind == "membership_in" && event.TimeMS <= firstMemberMS {
				continue
			}
			filtered = append(filtered, event)
		}
		input.Events = filtered
	}
	if !hasMembers {
		input.LedgerReasons = append(input.LedgerReasons, "no_members")
		for i := range input.Coverage {
			input.Coverage[i] = false
		}
	}
	sort.Slice(input.Events, func(i, j int) bool {
		a, b := input.Events[i], input.Events[j]
		if a.TimeMS != b.TimeMS {
			return a.TimeMS < b.TimeMS
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		return a.Ticket < b.Ticket
	})
	return nil
}

func transferKey(event analytics.Event) string {
	return fmt.Sprintf("%s:%d:%d", event.AccountID, event.Ticket, event.Revision)
}

// The account query may cover a longer history than its membership, even on
// the same Beijing date. Intersect before expanding unknown wall-clock ranges.
func (source *analyticsSource) unresolvedInMembership(from, to int64) int {
	a := source.account
	if a.IncludedAtMS == nil || *a.IncludedAtMS >= to || a.RemovedAtMS != nil && *a.RemovedAtMS <= from {
		return 0
	}
	idx := int((from - source.input.FromMS) / analytics.Minute)
	if sample := source.input.Samples[idx]; sample.Reason == "" {
		from = min(from, sample.ObservedFromMS-999)
	}
	from = max(from, *a.IncludedAtMS)
	to++ // Include the end valuation's uncertainty, but never a removed member.
	if a.RemovedAtMS != nil {
		to = min(to, *a.RemovedAtMS)
	}
	ranges := eventWallRanges(source.entries, from, to)
	count := 0
	for _, wall := range source.unresolvedWalls {
		if wallCouldAffect(wall, ranges) {
			count++
		}
	}
	return count
}
