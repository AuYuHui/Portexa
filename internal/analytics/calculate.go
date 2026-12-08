package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/shopspring/decimal"
)

var (
	decimalOne     = decimal.NewFromInt(1)
	decimalNegOne  = decimal.NewFromInt(-1)
	decimalHundred = decimal.NewFromInt(100)
)

type totals struct {
	balance, credit, capital, realized, income, costs, deposits, withdrawals, floatingCapital decimal.Decimal
	unknown                                                                                   bool
	trades                                                                                    int
}

func eventsBetween(events []Event, from, to int64) []Event {
	if len(events) == 0 || to <= from {
		return nil
	}
	a := sort.Search(len(events), func(i int) bool { return events[i].TimeMS >= from })
	if a == len(events) || events[a].TimeMS >= to {
		return nil
	}
	b := a + sort.Search(len(events)-a, func(i int) bool { return events[a+i].TimeMS >= to })
	return events[a:b]
}

func totalEvents(events []Event) totals {
	var sum totals
	for _, event := range events {
		if event.Kind == "credit" {
			sum.credit = sum.credit.Add(event.Amount)
			continue
		}
		balanceAmount := event.Amount
		if event.BalanceAmount != nil {
			balanceAmount = *event.BalanceAmount
		}
		sum.balance = sum.balance.Add(balanceAmount)
		if event.CreditAmount != nil {
			sum.credit = sum.credit.Add(*event.CreditAmount)
		}
		sum.floatingCapital = sum.floatingCapital.Add(event.FloatingCapital)
		if event.Capital() {
			sum.capital = sum.capital.Add(event.Amount)
		}
		switch event.Kind {
		case "trade":
			sum.realized = sum.realized.Add(event.Amount)
			sum.trades++
		case "trade_booking":
			sum.realized = sum.realized.Add(event.Amount)
		case "rebate", "profit_share_income", "interest", "dividend":
			sum.income = sum.income.Add(event.Amount)
		case "fee", "profit_share_expense":
			sum.costs = sum.costs.Add(event.Amount)
		case "deposit":
			sum.deposits = sum.deposits.Add(event.Amount)
		case "withdrawal":
			sum.withdrawals = sum.withdrawals.Add(event.Amount.Abs())
		case "unclassified", "adjustment":
			sum.unknown = true
		}
	}
	return sum
}

func equity(sample Sample) decimal.Decimal {
	if sample.Credit.IsZero() {
		return sample.Equity
	}
	return sample.Equity.Sub(sample.Credit)
}
func tolerance(a, b Sample) decimal.Decimal { return decimal.Max(a.Tolerance, b.Tolerance) }

func reconcile(a, b Sample, sum totals) (decimal.Decimal, decimal.Decimal, bool) {
	balance := b.Balance.Sub(a.Balance).Sub(sum.balance)
	credit := b.Credit.Sub(a.Credit).Sub(sum.credit)
	epsilon := tolerance(a, b)
	return balance, credit, balance.Abs().LessThanOrEqual(epsilon) && credit.Abs().LessThanOrEqual(epsilon)
}

func structuralOK(eq decimal.Decimal, sample Sample) bool {
	if sample.Floating.IsZero() && eq.Equal(sample.Balance) {
		return true
	}
	diff := eq.Sub(sample.Balance)
	if diff.Equal(sample.Floating) {
		return true
	}
	return diff.Sub(sample.Floating).Abs().LessThanOrEqual(sample.Tolerance)
}

func sampleReasonAndEquity(sample Sample, events []Event, evScan *int) (string, decimal.Decimal) {
	if sample.Reason != "" {
		return sample.Reason, decimal.Zero
	}
	if sample.ObservedToMS == 0 {
		return "missing_samples", decimal.Zero
	}
	eq := equity(sample)
	if !structuralOK(eq, sample) {
		return "structural_mismatch", decimal.Zero
	}
	if len(events) == 0 {
		return "", eq
	}
	if len(sample.Windows) == 0 {
		from, to := min(sample.ObservedFromMS-999, sample.TimeMS), max(sample.ObservedToMS+1, sample.TimeMS+1)
		idx := *evScan
		if idx > 0 && (idx >= len(events) || events[idx-1].TimeMS >= from) {
			idx = sort.Search(len(events), func(i int) bool { return events[i].TimeMS >= from })
		} else {
			for idx < len(events) && events[idx].TimeMS < from {
				idx++
			}
		}
		*evScan = idx
		if idx < len(events) && events[idx].TimeMS < to {
			return "boundary_event", decimal.Zero
		}
		return "", eq
	}
	minFrom, maxTo := min(sample.Windows[0].FromMS-999, sample.TimeMS), max(sample.Windows[0].ToMS+1, sample.TimeMS+1)
	for k := 1; k < len(sample.Windows); k++ {
		w := sample.Windows[k]
		if f := min(w.FromMS-999, sample.TimeMS); f < minFrom {
			minFrom = f
		}
		if t := max(w.ToMS+1, sample.TimeMS+1); t > maxTo {
			maxTo = t
		}
	}
	idx := *evScan
	if idx > 0 && (idx >= len(events) || events[idx-1].TimeMS >= minFrom) {
		idx = sort.Search(len(events), func(i int) bool { return events[i].TimeMS >= minFrom })
	} else {
		for idx < len(events) && events[idx].TimeMS < minFrom {
			idx++
		}
	}
	*evScan = idx
	if idx >= len(events) || events[idx].TimeMS >= maxTo {
		return "", eq
	}
	for _, window := range sample.Windows {
		from, to := min(window.FromMS-999, sample.TimeMS), max(window.ToMS+1, sample.TimeMS+1)
		a := idx
		for a < len(events) && events[a].TimeMS < from {
			a++
		}
		for i := a; i < len(events) && events[i].TimeMS < to; i++ {
			if window.AccountID == "" || events[i].AccountID == window.AccountID {
				return "boundary_event", decimal.Zero
			}
		}
	}
	return "", eq
}

// SampleReason checks each contributing account from its collection window to
// the minute label, including second-resolution timestamp uncertainty. A later
// valuation is usable only when no intervening ledger event changes its state.
func SampleReason(sample Sample, events []Event) string {
	if sample.Reason != "" {
		return sample.Reason
	}
	if sample.ObservedToMS == 0 {
		return "missing_samples"
	}
	eq := equity(sample)
	if !structuralOK(eq, sample) {
		return "structural_mismatch"
	}
	if len(events) == 0 {
		return ""
	}
	if len(sample.Windows) == 0 {
		from, to := min(sample.ObservedFromMS-999, sample.TimeMS), max(sample.ObservedToMS+1, sample.TimeMS+1)
		a := sort.Search(len(events), func(i int) bool { return events[i].TimeMS >= from })
		if a < len(events) && events[a].TimeMS < to {
			return "boundary_event"
		}
		return ""
	}
	for _, window := range sample.Windows {
		from, to := min(window.FromMS-999, sample.TimeMS), max(window.ToMS+1, sample.TimeMS+1)
		a := sort.Search(len(events), func(i int) bool { return events[i].TimeMS >= from })
		for i := a; i < len(events) && events[i].TimeMS < to; i++ {
			if window.AccountID == "" || events[i].AccountID == window.AccountID {
				return "boundary_event"
			}
		}
	}
	return ""
}

func effectiveSampleBounds(reasons []string) (int, int, bool) {
	start := 0
	for start < len(reasons) && reasons[start] == "no_members" {
		start++
	}
	if start >= len(reasons) {
		return 0, len(reasons) - 1, false
	}
	end := len(reasons) - 1
	for end > start && reasons[end] == "no_members" {
		end--
	}
	return start, end, true
}

func scopedReasonInRange(issues []ScopedReason, from, to int64, ledgerOnly bool) string {
	for _, issue := range issues {
		if ledgerOnly && issue.Capital {
			continue
		}
		if issue.FromMS < to && issue.ToMS > from {
			return issue.Reason
		}
	}
	return ""
}

// Calculate uses all aligned source samples. Downsampling is a final display
// operation; financial metrics and daily values never use a reduced curve.
func Calculate(ctx context.Context, input Input, details bool) (Result, error) {
	result := Result{AccountID: input.AccountID, Label: input.Label, Currency: input.Currency,
		FromMS: input.FromMS, ToMS: input.ToMS, Points: []Point{}, Days: []Day{}, Months: []Month{}}
	q := Quality{Reasons: []string{}, ExpectedPoints: len(input.Samples), RawSamples: input.RawSamples,
		Unclassified: input.Unclassified, UnresolvedTimes: input.UnresolvedTimes, Reconciliation: "unavailable"}

	reasons := make([]string, len(input.Samples))
	eqs := make([]decimal.Decimal, len(input.Samples))
	var restCarriedPrefix []int
	if details {
		restCarriedPrefix = make([]int, len(input.Samples)+1)
	}
	evScan := 0
	for i, sample := range input.Samples {
		reason, eq := sampleReasonAndEquity(sample, input.Events, &evScan)
		reasons[i] = reason
		if reason == "" {
			eqs[i] = eq
			q.ValidPoints++
			if sample.RestCarried {
				q.RestCarriedPoints++
				if details {
					restCarriedPrefix[i+1] = restCarriedPrefix[i] + 1
				}
			} else if details {
				restCarriedPrefix[i+1] = restCarriedPrefix[i]
			}
			if sample.UnknownCadence {
				q.UnknownCadence++
			}
			if q.ObservedFromMS == 0 {
				q.ObservedFromMS = sample.ObservedFromMS
			}
			q.ObservedToMS = sample.ObservedToMS
		} else if details {
			restCarriedPrefix[i+1] = restCarriedPrefix[i]
		}
	}

	startIdx, endIdx, hasEffective := effectiveSampleBounds(reasons)
	effFromMS, effToMS := input.FromMS, input.ToMS
	if hasEffective {
		effFromMS = input.Samples[startIdx].TimeMS
		effToMS = input.Samples[endIdx].TimeMS
		q.EffectiveFromMS = effFromMS
		q.EffectiveToMS = effToMS
		q.AlignedStart = startIdx > 0
		q.ExpectedIntervals = endIdx - startIdx
	}

	ledgerReasons := append([]string{}, input.LedgerReasons...)
	capitalReasons := append([]string{}, input.CapitalReasons...)
	scopeFrom, scopeTo := effFromMS, effToMS
	if !hasEffective || endIdx <= startIdx {
		scopeFrom, scopeTo = input.FromMS, input.ToMS
	}
	for _, issue := range input.ScopedReasons {
		if issue.FromMS < scopeTo && issue.ToMS > scopeFrom {
			if issue.Capital {
				capitalReasons = append(capitalReasons, issue.Reason)
			} else {
				ledgerReasons = append(ledgerReasons, issue.Reason)
			}
		}
	}

	var uncoveredPrefix []int
	if details {
		uncoveredPrefix = make([]int, len(input.Coverage)+1)
	}
	for i, covered := range input.Coverage {
		if !covered {
			if details {
				uncoveredPrefix[i+1] = uncoveredPrefix[i] + 1
			}
		} else if details {
			uncoveredPrefix[i+1] = uncoveredPrefix[i]
		}
	}

	covStart, covEnd := 0, len(input.Coverage)
	expectedIntervals := max(0, len(input.Samples)-1)
	if hasEffective {
		covStart, covEnd = startIdx, min(endIdx, len(input.Coverage))
		expectedIntervals = endIdx - startIdx
	}
	coveredIntervals := 0
	for i := covStart; i < covEnd; i++ {
		if input.Coverage[i] {
			coveredIntervals++
		}
	}
	if hasEffective {
		q.CoveredIntervals = coveredIntervals
	}
	historyComplete := len(input.Coverage) == len(input.Samples)-1 && expectedIntervals >= 1 && coveredIntervals == expectedIntervals
	q.HistoryComplete = historyComplete
	if !historyComplete {
		ledgerReasons = append(ledgerReasons, "history_incomplete")
	}

	var unresolvedDayRanges [][2]int64
	hasEffectiveUnresolved := input.UnresolvedTimes > 0
	if input.UnresolvedTimes > 0 && input.UnresolvedTimesByDay != nil {
		hasEffectiveUnresolved = false
		for _, day := range CalendarDays(input.FromMS, input.ToMS) {
			if input.UnresolvedTimesByDay[day.Date] > 0 {
				unresolvedDayRanges = append(unresolvedDayRanges, [2]int64{day.FromMS, day.ToMS})
				if day.FromMS < scopeTo && day.ToMS > scopeFrom {
					hasEffectiveUnresolved = true
				}
			}
		}
	}
	if hasEffectiveUnresolved {
		ledgerReasons = append(ledgerReasons, "time_unresolved")
	}

	sum := totalEvents(eventsBetween(input.Events, effFromMS, effToMS))
	tradeReasons := unique(ledgerReasons)
	profitReasons := append([]string{}, tradeReasons...)
	profitReasons = append(profitReasons, capitalReasons...)
	fullSpan := !hasEffective || (startIdx == 0 && endIdx == len(input.Samples)-1)
	hasUnknownFunds := sum.unknown || (fullSpan && input.Unclassified > 0)
	if hasUnknownFunds {
		profitReasons = append(profitReasons, "unclassified_funds")
	}

	m := Metrics{Realized: known(sum.realized), OtherIncome: known(sum.income), Costs: known(sum.costs),
		CapitalNet: known(sum.capital), Deposits: known(sum.deposits), Withdrawals: known(sum.withdrawals)}
	if len(tradeReasons) > 0 {
		m.Realized, m.OtherIncome, m.Costs = unavailable(tradeReasons...), unavailable(tradeReasons...), unavailable(tradeReasons...)
	}
	if hasUnknownFunds {
		m.OtherIncome, m.Costs = unavailable("unclassified_funds"), unavailable("unclassified_funds")
	}
	if len(profitReasons) > 0 {
		m.CapitalNet, m.Deposits, m.Withdrawals = unavailable(profitReasons...), unavailable(profitReasons...), unavailable(profitReasons...)
	}

	if len(input.Samples) < 2 || (hasEffective && endIdx-startIdx < 1) {
		profitReasons = append(profitReasons, "insufficient_samples")
	} else {
		firstIdx, lastIdx := 0, len(input.Samples)-1
		if hasEffective {
			firstIdx, lastIdx = startIdx, endIdx
		}
		a, b := input.Samples[firstIdx], input.Samples[lastIdx]
		q.FirstSampleID, q.LastSampleID = a.ID, b.ID
		for _, sample := range []Sample{a, b} {
			q.BoundaryOffsetMS = max(q.BoundaryOffsetMS, sample.TimeMS-sample.ObservedFromMS, sample.ObservedToMS-sample.TimeMS)
			q.LaterBoundary = q.LaterBoundary || sample.ObservedToMS > sample.TimeMS
		}
		if reasons[firstIdx] != "" {
			profitReasons = append(profitReasons, "missing_start", reasons[firstIdx])
		}
		if reasons[lastIdx] != "" {
			profitReasons = append(profitReasons, "missing_end", reasons[lastIdx])
		}
		if reasons[firstIdx] == "" && reasons[lastIdx] == "" {
			m.FloatingChange = known(b.Floating.Sub(a.Floating).Sub(sum.floatingCapital))
			balance, credit, ok := reconcile(a, b, sum)
			q.BalanceResidual, q.CreditResidual, q.ReconciliationTolerance = ptr(balance), ptr(credit), ptr(tolerance(a, b))
			if len(tradeReasons) == 0 {
				q.Reconciliation = "passed"
				if !ok {
					q.Reconciliation = "failed"
					profitReasons = append(profitReasons, "reconciliation_mismatch")
				}
			}
			if len(profitReasons) == 0 {
				m.NetProfit = known(equity(b).Sub(equity(a)).Sub(sum.capital))
			}
		} else {
			m.FloatingChange = unavailable("missing_endpoints")
		}
	}
	if m.FloatingChange.Value == nil && len(m.FloatingChange.Reasons) == 0 {
		m.FloatingChange = unavailable("insufficient_samples")
	}
	if m.NetProfit.Value == nil {
		m.NetProfit = unavailable(profitReasons...)
	}

	pathReasons := append([]string{}, profitReasons...)
	nav, peak, cumulative, maximum := decimalOne, decimalOne, decimal.Zero, decimal.Zero
	returnPct, drawdown := decimal.Zero, decimal.Zero
	segment, peakMS := 0, effFromMS
	globalLedgerOK := len(input.LedgerReasons) == 0 && (input.UnresolvedTimes == 0 || input.UnresolvedTimesByDay != nil)
	globalCanLink := globalLedgerOK && len(input.CapitalReasons) == 0
	noIssues := len(tradeReasons) == 0 && len(profitReasons) == 0
	useRawPoints := details && len(input.Samples) > 2400
	var rawPoints []rawPoint
	if useRawPoints {
		rawPoints = make([]rawPoint, 0, len(input.Samples))
	} else if details {
		result.Points = make([]Point, 0, len(input.Samples))
	}

	var (
		verifiedNetProfit       decimal.Decimal
		verifiedFloating        decimal.Decimal
		verifiedRealized        decimal.Decimal
		verifiedMaxDD           decimal.Decimal
		verifiedNav             = decimalOne
		verifiedSegments        int
		verifiedLedgerIntervals int
		verifiedFromMS          int64
		verifiedToMS            int64
		segIntervals            int
		chainBroken             bool
		verifiedMatchesNav      = noIssues
		hasSegStart             bool
		segStartFloating        decimal.Decimal
		segFloatingCap          decimal.Decimal
		minNavSincePeak         = decimalOne
		hasMinNav               bool
		ddStale                 bool
	)

	unresIdx := 0
	intervalUnresolved := func(from, to int64) bool {
		if len(unresolvedDayRanges) == 0 {
			return false
		}
		for unresIdx < len(unresolvedDayRanges) && unresolvedDayRanges[unresIdx][1] <= from {
			unresIdx++
		}
		return unresIdx < len(unresolvedDayRanges) && unresolvedDayRanges[unresIdx][0] < to
	}

	evIdx := sort.Search(len(input.Events), func(k int) bool { return input.Events[k].TimeMS >= effFromMS })
	prevSampleTime := effFromMS
	nextEvents := func(from, to int64) []Event {
		if from >= prevSampleTime && to >= from {
			for evIdx < len(input.Events) && input.Events[evIdx].TimeMS < from {
				evIdx++
			}
			evEnd := evIdx
			for evEnd < len(input.Events) && input.Events[evEnd].TimeMS < to {
				evEnd++
			}
			ev := input.Events[evIdx:evEnd]
			evIdx = evEnd
			prevSampleTime = to
			return ev
		}
		return eventsBetween(input.Events, from, to)
	}

	hasScoped := len(input.ScopedReasons) > 0
	for i, sample := range input.Samples {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return result, err
			}
		}
		reason := reasons[i]
		eqSample := eqs[i]
		hasEq := reason == ""
		if hasEffective && (i < startIdx || i > endIdx) {
			if useRawPoints {
				rawPoints = append(rawPoints, rawPoint{timeMS: sample.TimeMS, segment: segment, reason: reason, eq: eqSample, hasEq: hasEq})
			} else if details {
				p := Point{TimeMS: sample.TimeMS, Segment: segment, Reason: reason}
				if hasEq {
					p.StatisticalEquity = ptr(eqSample)
				}
				result.Points = append(result.Points, p)
			}
			continue
		}
		isRangeStart := (!hasEffective && i == 0) || (hasEffective && i == startIdx)
		if isRangeStart {
			segment++
			segIntervals = 0
			nav, peak, cumulative, returnPct, drawdown = decimalOne, decimalOne, decimal.Zero, decimal.Zero, decimal.Zero
			minNavSincePeak, hasMinNav, ddStale = decimalOne, false, false
			peakMS = sample.TimeMS
			hasSeries := hasEq && noIssues
			if useRawPoints {
				rawPoints = append(rawPoints, rawPoint{
					timeMS: sample.TimeMS, segment: segment, reason: reason,
					eq: eqSample, hasEq: hasEq, hasSeries: hasSeries, nav: decimalOne, peak: decimalOne,
				})
			} else if details {
				p := Point{TimeMS: sample.TimeMS, Segment: segment, Reason: reason}
				if hasEq {
					p.StatisticalEquity = ptr(eqSample)
				}
				if hasSeries {
					p.NetProfit, p.ReturnPct, p.DrawdownPct = ptr(decimal.Zero), ptr(decimal.Zero), ptr(decimal.Zero)
				}
				result.Points = append(result.Points, p)
			}
			continue
		}

		a := input.Samples[i-1]
		covOK := i-1 < len(input.Coverage) && input.Coverage[i-1]
		unresolvedDay := intervalUnresolved(a.TimeMS, sample.TimeMS)
		scopedLedger := ""
		scopedAny := ""
		if hasScoped {
			scopedLedger = scopedReasonInRange(input.ScopedReasons, a.TimeMS, sample.TimeMS, true)
			scopedAny = scopedReasonInRange(input.ScopedReasons, a.TimeMS, sample.TimeMS, false)
		}
		ledgerIntervalOK := globalLedgerOK && covOK && scopedLedger == "" && !unresolvedDay
		intervalCanLink := globalCanLink && covOK && scopedAny == "" && !unresolvedDay
		valid := hasEq && reasons[i-1] == "" && intervalCanLink

		var events []Event
		if ledgerIntervalOK || valid {
			events = nextEvents(a.TimeMS, sample.TimeMS)
		}
		if ledgerIntervalOK {
			verifiedLedgerIntervals++
			for _, ev := range events {
				if ev.Trading() {
					verifiedRealized = verifiedRealized.Add(ev.Amount)
				}
			}
		}

		hasSeries := false
		if valid {
			var period totals
			var ok bool
			if len(events) == 0 {
				if sample.Balance.Equal(a.Balance) && sample.Credit.Equal(a.Credit) {
					ok = true
				} else {
					_, _, ok = reconcile(a, sample, period)
				}
			} else {
				period = totalEvents(events)
				_, _, ok = reconcile(a, sample, period)
			}
			if period.unknown {
				valid = false
				reason = "unclassified_funds"
			} else if !ok {
				valid = false
				reason = "reconciliation_mismatch"
			}
			if valid {
				eqA := eqs[i-1]
				var gain decimal.Decimal
				if len(events) == 0 {
					gain = eqSample.Sub(eqA)
				} else {
					gain = eqSample.Sub(eqA).Sub(period.capital)
				}
				denominator := eqA
				if len(events) > 0 {
					var spanDec decimal.Decimal
					spanReady := false
					for _, event := range events {
						if event.Capital() {
							if !spanReady {
								spanDec = decimal.NewFromInt(sample.TimeMS - a.TimeMS)
								spanReady = true
							}
							weight := decimal.NewFromInt(sample.TimeMS-event.TimeMS).DivRound(spanDec, 24)
							denominator = denominator.Add(event.Amount.Mul(weight))
						}
					}
				}
				if denominator.Sign() <= 0 || eqA.Sign() <= 0 {
					valid = false
					chainBroken = true
					reason = "nonpositive_capital"
				} else if gain.IsZero() {
					if nav.GreaterThanOrEqual(peak) {
						if result.Drawdown.TroughMS != 0 && result.Drawdown.RecoveredMS == nil {
							stamp := sample.TimeMS
							result.Drawdown.RecoveredMS = &stamp
						}
						peak, peakMS = nav, sample.TimeMS
						drawdown = decimal.Zero
						minNavSincePeak, hasMinNav, ddStale = nav, false, false
					}
					if segIntervals == 0 {
						verifiedSegments++
						if verifiedFromMS == 0 {
							verifiedFromMS = a.TimeMS
						}
						if useRawPoints && len(rawPoints) > 0 && !rawPoints[len(rawPoints)-1].hasSeries {
							prev := &rawPoints[len(rawPoints)-1]
							prev.hasSeries = true
							prev.netProfit = decimal.Zero
							prev.nav = decimalOne
							prev.peak = decimalOne
						} else if !useRawPoints && details && len(result.Points) > 0 && result.Points[len(result.Points)-1].NetProfit == nil {
							prev := &result.Points[len(result.Points)-1]
							prev.NetProfit, prev.ReturnPct, prev.DrawdownPct = ptr(decimal.Zero), ptr(decimal.Zero), ptr(decimal.Zero)
						}
					}
					segIntervals++
					verifiedToMS = sample.TimeMS
					if verifiedMatchesNav {
						if !hasSegStart {
							segStartFloating = a.Floating
							hasSegStart = true
						}
						if len(events) > 0 && !period.floatingCapital.IsZero() {
							segFloatingCap = segFloatingCap.Add(period.floatingCapital)
						}
					} else if len(events) > 0 || !sample.Floating.Equal(a.Floating) {
						verifiedFloating = verifiedFloating.Add(sample.Floating.Sub(a.Floating).Sub(period.floatingCapital))
					}
					hasSeries = true
					q.ValidIntervals++
				} else {
					r := gain.DivRound(denominator, 24)
					if r.LessThanOrEqual(decimalNegOne) {
						valid = false
						chainBroken = true
						reason = "return_chain_broken"
					} else {
						onePlusR := decimalOne.Add(r)
						nav = nav.Mul(onePlusR).Round(24)
						cumulative = cumulative.Add(gain)
						if details && !useRawPoints {
							returnPct = nav.Sub(decimalOne).Mul(decimalHundred)
						}
						ddComputed := false
						if nav.GreaterThanOrEqual(peak) {
							if result.Drawdown.TroughMS != 0 && result.Drawdown.RecoveredMS == nil {
								stamp := sample.TimeMS
								result.Drawdown.RecoveredMS = &stamp
							}
							peak, peakMS = nav, sample.TimeMS
							drawdown = decimal.Zero
							minNavSincePeak, hasMinNav, ddStale = nav, false, false
							ddComputed = true
						} else if !details || useRawPoints {
							if !hasMinNav || nav.LessThan(minNavSincePeak) {
								minNavSincePeak = nav
								hasMinNav = true
								drawdown = decimalOne.Sub(nav.DivRound(peak, 24)).Mul(decimalHundred)
								ddStale = false
								ddComputed = true
							} else {
								ddStale = true
							}
						} else {
							drawdown = decimalOne.Sub(nav.DivRound(peak, 24)).Mul(decimalHundred)
							ddStale = false
							ddComputed = true
						}
						if ddComputed && drawdown.GreaterThan(maximum) {
							maximum = drawdown
							result.Drawdown = Drawdown{PeakMS: peakMS, TroughMS: sample.TimeMS}
						}
						if segIntervals == 0 {
							verifiedSegments++
							if verifiedFromMS == 0 {
								verifiedFromMS = a.TimeMS
							}
							if useRawPoints && len(rawPoints) > 0 && !rawPoints[len(rawPoints)-1].hasSeries {
								prev := &rawPoints[len(rawPoints)-1]
								prev.hasSeries = true
								prev.netProfit = decimal.Zero
								prev.nav = decimalOne
								prev.peak = decimalOne
							} else if !useRawPoints && details && len(result.Points) > 0 && result.Points[len(result.Points)-1].NetProfit == nil {
								prev := &result.Points[len(result.Points)-1]
								prev.NetProfit, prev.ReturnPct, prev.DrawdownPct = ptr(decimal.Zero), ptr(decimal.Zero), ptr(decimal.Zero)
							}
						}
						segIntervals++
						verifiedToMS = sample.TimeMS
						if verifiedMatchesNav {
							if !hasSegStart {
								segStartFloating = a.Floating
								hasSegStart = true
							}
							if len(events) > 0 && !period.floatingCapital.IsZero() {
								segFloatingCap = segFloatingCap.Add(period.floatingCapital)
							}
						} else {
							if ddComputed && drawdown.GreaterThan(verifiedMaxDD) {
								verifiedMaxDD = drawdown
							}
							verifiedNetProfit = verifiedNetProfit.Add(gain)
							if len(events) > 0 || !sample.Floating.Equal(a.Floating) {
								verifiedFloating = verifiedFloating.Add(sample.Floating.Sub(a.Floating).Sub(period.floatingCapital))
							}
							verifiedNav = verifiedNav.Mul(onePlusR).Round(24)
						}
						hasSeries = true
						q.ValidIntervals++
					}
				}
			}
		}
		if !valid {
			if verifiedMatchesNav {
				if segIntervals > 0 {
					verifiedNetProfit = cumulative
					verifiedNav = nav
					verifiedMaxDD = maximum
					if hasSegStart {
						verifiedFloating = a.Floating.Sub(segStartFloating).Sub(segFloatingCap)
					}
				}
				verifiedMatchesNav = false
			}
			if reason == "" {
				switch {
				case !covOK:
					reason = "history_incomplete"
				case scopedAny != "":
					reason = scopedAny
				case unresolvedDay:
					reason = "time_unresolved"
				default:
					reason = "sampling_gap"
				}
			}
			pathReasons = append(pathReasons, "sampling_gap", reason)
			segment++
			segIntervals = 0
			nav, peak, cumulative, returnPct, drawdown = decimalOne, decimalOne, decimal.Zero, decimal.Zero, decimal.Zero
			minNavSincePeak, hasMinNav, ddStale = decimalOne, false, false
			peakMS = sample.TimeMS
		}
		if useRawPoints {
			rp := rawPoint{timeMS: sample.TimeMS, segment: segment, reason: reason, eq: eqSample, hasEq: hasEq, hasSeries: hasSeries}
			if hasSeries {
				rp.netProfit = cumulative
				rp.nav = nav
				rp.peak = peak
			}
			rawPoints = append(rawPoints, rp)
		} else if details {
			p := Point{TimeMS: sample.TimeMS, Segment: segment, Reason: reason}
			if hasEq {
				p.StatisticalEquity = ptr(eqSample)
			}
			if hasSeries {
				p.NetProfit, p.ReturnPct, p.DrawdownPct = ptr(cumulative), ptr(returnPct), ptr(drawdown)
			}
			result.Points = append(result.Points, p)
		}
	}

	if ddStale && nav.LessThan(peak) {
		drawdown = decimalOne.Sub(nav.DivRound(peak, 24)).Mul(decimalHundred)
	}

	pathReasons = unique(pathReasons)
	if hasEffective && endIdx > startIdx && len(pathReasons) == 0 && q.ValidIntervals == endIdx-startIdx {
		m.ReturnPct, m.MaxDrawdownPct, m.CurrentDrawdownPct = known(nav.Sub(decimalOne).Mul(decimalHundred)), known(maximum), known(drawdown)
	} else {
		m.ReturnPct, m.MaxDrawdownPct, m.CurrentDrawdownPct = unavailable(pathReasons...), unavailable(pathReasons...), unavailable(pathReasons...)
		result.Drawdown = Drawdown{}
	}

	hasMissingPrimaryKPI := m.NetProfit.Value == nil || m.ReturnPct.Value == nil || m.Realized.Value == nil || m.MaxDrawdownPct.Value == nil
	if hasEffective && endIdx > startIdx && hasMissingPrimaryKPI && (q.ValidIntervals > 0 || verifiedLedgerIntervals > 0) {
		if verifiedMatchesNav && segIntervals > 0 {
			verifiedNetProfit = cumulative
			verifiedNav = nav
			verifiedMaxDD = maximum
			if hasSegStart {
				verifiedFloating = input.Samples[endIdx].Floating.Sub(segStartFloating).Sub(segFloatingCap)
			}
		}
		summary := &VerifiedSummary{
			Intervals:         q.ValidIntervals,
			ExpectedIntervals: endIdx - startIdx,
			Segments:          verifiedSegments,
			FromMS:            verifiedFromMS,
			ToMS:              verifiedToMS,
		}
		if q.ValidIntervals > 0 {
			summary.NetProfit = ptr(verifiedNetProfit)
			summary.FloatingChange = ptr(verifiedFloating)
			if !chainBroken {
				summary.ReturnPct = ptr(verifiedNav.Sub(decimalOne).Mul(decimalHundred))
				summary.MaxDrawdownPct = ptr(verifiedMaxDD)
			}
		}
		if verifiedLedgerIntervals > 0 {
			summary.Realized = ptr(verifiedRealized)
		}
		result.VerifiedSummary = summary
	}

	q.Reasons = unique(append(profitReasons, pathReasons...))
	result.Metrics, result.Quality = m, q
	fingerprint := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d", Version, input.Fingerprint, input.FromMS, input.ToMS)))
	result.EvidenceID = hex.EncodeToString(fingerprint[:])
	if details {
		if useRawPoints {
			result.Points, result.Downsampled = reduceRawPoints(rawPoints)
		} else {
			result.Points, result.Downsampled = reducePoints(result.Points)
		}
		var err error
		result.Days, err = calendar(ctx, input, reasons, uncoveredPrefix, restCarriedPrefix)
		if err != nil {
			return result, err
		}
		result.Months = monthly(result.Days)
	}
	return result, nil
}
