package analytics

import (
	"context"
	"github.com/shopspring/decimal"
	"sort"
	"time"
)

var beijing = time.FixedZone("Asia/Shanghai", 8*3600)

func monthly(days []Day) []Month {
	months := []Month{}
	for start := 0; start < len(days); {
		month := days[start].Date[:7]
		end := start
		for end < len(days) && days[end].Date[:7] == month {
			end++
		}
		date, _ := time.ParseInLocation("2006-01", month, beijing)
		part := days[start:end]
		months = append(months, Month{Month: month,
			NetProfit:      sumDailyMetrics(part, func(day Day) Metric { return day.NetProfit }),
			Realized:       sumDailyMetrics(part, func(day Day) Metric { return day.Realized }),
			FloatingChange: sumDailyMetrics(part, func(day Day) Metric { return day.FloatingChange }),
			Partial:        days[start].FromMS != date.UnixMilli() || days[end-1].ToMS != date.AddDate(0, 1, 0).UnixMilli()})
		start = end
	}
	return months
}

// Each monthly total depends only on its own daily evidence. Missing midnight
// valuations must not suppress a complete realized trading ledger.
func sumDailyMetrics(days []Day, selectMetric func(Day) Metric) Metric {
	sum, missing := decimal.Zero, false
	reasons := []string{}
	for _, day := range days {
		metric := selectMetric(day)
		if metric.Value == nil {
			missing = true
			reasons = append(reasons, metric.Reasons...)
		} else {
			sum = sum.Add(*metric.Value)
		}
	}
	if missing {
		return unavailable(reasons...)
	}
	return known(sum)
}

// CalendarDays supplies the same Beijing boundaries to source evidence and
// financial calculations. Metrics are populated only by calendar.
func CalendarDays(fromMS, toMS int64) []Day {
	days := []Day{}
	if toMS <= fromMS {
		return days
	}
	start := time.UnixMilli(fromMS).In(beijing)
	date := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, beijing)
	for date.UnixMilli() < toMS {
		end := date.AddDate(0, 0, 1)
		from, to := max(date.UnixMilli(), fromMS), min(end.UnixMilli(), toMS)
		days = append(days, Day{Date: date.Format("2006-01-02"), FromMS: from, ToMS: to,
			Partial: from != date.UnixMilli() || to != end.UnixMilli()})
		date = end
	}
	return days
}

func calendar(ctx context.Context, input Input, reasons []string, uncoveredPrefix, restCarriedPrefix []int) ([]Day, error) {
	days := CalendarDays(input.FromMS, input.ToMS)
	for i := range days {
		if err := ctx.Err(); err != nil {
			return days, err
		}
		day := &days[i]
		from, to := day.FromMS, day.ToMS
		a := sort.Search(len(input.Samples), func(i int) bool { return input.Samples[i].TimeMS >= from })
		b := sort.Search(len(input.Samples), func(i int) bool { return input.Samples[i].TimeMS > to })
		sampleCount := b - a
		relStart, relEnd, dayHasEffective := effectiveSampleBounds(reasons[a:b])
		effA, effB := a, b
		effFrom, effTo := from, to
		if dayHasEffective {
			effA = a + relStart
			effB = a + relEnd + 1
			effFrom = input.Samples[effA].TimeMS
			effTo = input.Samples[effB-1].TimeMS
		}
		scopeFrom, scopeTo := effFrom, effTo
		if !dayHasEffective || effB-effA < 2 {
			scopeFrom, scopeTo = from, to
		}

		ledgerReasons := make([]string, len(input.LedgerReasons), len(input.LedgerReasons)+4)
		copy(ledgerReasons, input.LedgerReasons)
		capitalReasons := make([]string, len(input.CapitalReasons), len(input.CapitalReasons)+2)
		copy(capitalReasons, input.CapitalReasons)
		for _, issue := range input.ScopedReasons {
			if issue.FromMS < scopeTo && issue.ToMS > scopeFrom {
				if issue.Capital {
					capitalReasons = append(capitalReasons, issue.Reason)
				} else {
					ledgerReasons = append(ledgerReasons, issue.Reason)
				}
			}
		}
		effCount := effB - effA
		historyComplete := sampleCount >= 2 && effCount >= 2 && effB-1 <= len(input.Coverage) && uncoveredPrefix[effB-1]-uncoveredPrefix[effA] == 0
		var gaps []HistoryGap
		if !dayHasEffective || effFrom == to {
			ledgerReasons = append(ledgerReasons, "no_members")
		} else if !historyComplete {
			ledgerReasons = append(ledgerReasons, "history_incomplete")
			for _, gap := range input.HistoryGaps {
				gap.FromMS, gap.ToMS = max(scopeFrom, gap.FromMS), min(scopeTo, gap.ToMS)
				if gap.FromMS < gap.ToMS {
					gaps = append(gaps, gap)
				}
			}
		}
		unresolvedTimes := input.UnresolvedTimes
		if input.UnresolvedTimesByDay != nil {
			unresolvedTimes = input.UnresolvedTimesByDay[day.Date]
		}
		if unresolvedTimes > 0 {
			ledgerReasons = append(ledgerReasons, "time_unresolved")
		}

		events := eventsBetween(input.Events, effFrom, effTo)
		sum := totalEvents(events)
		tradeReasons := unique(ledgerReasons)
		profitReasons := make([]string, 0, len(tradeReasons)+len(capitalReasons)+6)
		profitReasons = append(profitReasons, tradeReasons...)
		profitReasons = append(profitReasons, capitalReasons...)
		if sum.unknown {
			profitReasons = append(profitReasons, "unclassified_funds")
		}

		realized := known(sum.realized)
		otherIncome := known(sum.income)
		costs := known(sum.costs)
		if len(tradeReasons) > 0 {
			realized, otherIncome, costs = unavailable(tradeReasons...), unavailable(tradeReasons...), unavailable(tradeReasons...)
		}
		if sum.unknown {
			otherIncome, costs = unavailable("unclassified_funds"), unavailable("unclassified_funds")
		}

		var floatingChange, netProfit Metric
		var boundaryOffsetMS int64
		var laterBoundary bool
		if sampleCount < 2 || (dayHasEffective && effCount < 2) {
			profitReasons = append(profitReasons, "insufficient_samples")
		} else {
			firstIdx, lastIdx := a, b-1
			if dayHasEffective {
				firstIdx, lastIdx = effA, effB-1
			}
			firstSample, lastSample := input.Samples[firstIdx], input.Samples[lastIdx]
			boundaryOffsetMS = max(0,
				firstSample.TimeMS-firstSample.ObservedFromMS, firstSample.ObservedToMS-firstSample.TimeMS,
				lastSample.TimeMS-lastSample.ObservedFromMS, lastSample.ObservedToMS-lastSample.TimeMS)
			laterBoundary = firstSample.ObservedToMS > firstSample.TimeMS || lastSample.ObservedToMS > lastSample.TimeMS
			if reasons[firstIdx] != "" {
				profitReasons = append(profitReasons, "missing_start", reasons[firstIdx])
			}
			if reasons[lastIdx] != "" {
				profitReasons = append(profitReasons, "missing_end", reasons[lastIdx])
			}
			if reasons[firstIdx] == "" && reasons[lastIdx] == "" {
				floatingChange = known(lastSample.Floating.Sub(firstSample.Floating).Sub(sum.floatingCapital))
				_, _, ok := reconcile(firstSample, lastSample, sum)
				if len(tradeReasons) == 0 && !ok {
					profitReasons = append(profitReasons, "reconciliation_mismatch")
				}
				if len(profitReasons) == 0 {
					netProfit = known(equity(lastSample).Sub(equity(firstSample)).Sub(sum.capital))
				}
			} else {
				floatingChange = unavailable("missing_endpoints")
			}
		}
		if floatingChange.Value == nil && len(floatingChange.Reasons) == 0 {
			floatingChange = unavailable("insufficient_samples")
		}
		if netProfit.Value == nil {
			netProfit = unavailable(profitReasons...)
		}
		var trades *int
		if realized.Value != nil {
			value := sum.trades
			trades = &value
		}
		*day = Day{Date: day.Date, FromMS: from, ToMS: to,
			Partial: day.Partial, NetProfit: netProfit, HistoryGaps: gaps,
			Realized: realized, FloatingChange: floatingChange,
			OtherIncome: otherIncome, Costs: costs, Trades: trades,
			BoundaryOffsetMS: boundaryOffsetMS, LaterBoundary: laterBoundary,
			RestCarriedPoints: restCarriedPrefix[b] - restCarriedPrefix[a]}
	}
	return days, nil
}

// Select complete display evidence after all financial computations. Every
// bucket retains endpoints, gaps and extrema of each financial series.
func reducePoints(points []Point) ([]Point, bool) {
	if len(points) <= 2400 {
		return points, false
	}
	selected := make([]bool, len(points))
	selectedCount := 0
	mark := func(idx int) {
		if idx >= 0 && !selected[idx] {
			selected[idx] = true
			selectedCount++
		}
	}
	for bucket := 0; bucket < 240; bucket++ {
		a, b := bucket*len(points)/240, (bucket+1)*len(points)/240
		mark(a)
		mark(b - 1)
		minProfit, maxProfit, minReturn, maxReturn, maxDD := -1, -1, -1, -1, -1
		for i := a; i < b; i++ {
			p := points[i]
			if p.NetProfit != nil {
				if minProfit < 0 || p.NetProfit.LessThan(*points[minProfit].NetProfit) {
					minProfit = i
				}
				if maxProfit < 0 || p.NetProfit.GreaterThan(*points[maxProfit].NetProfit) {
					maxProfit = i
				}
			}
			if p.ReturnPct != nil {
				if minReturn < 0 || p.ReturnPct.LessThan(*points[minReturn].ReturnPct) {
					minReturn = i
				}
				if maxReturn < 0 || p.ReturnPct.GreaterThan(*points[maxReturn].ReturnPct) {
					maxReturn = i
				}
			}
			if p.DrawdownPct != nil && (maxDD < 0 || p.DrawdownPct.GreaterThan(*points[maxDD].DrawdownPct)) {
				maxDD = i
			}
		}
		mark(minProfit)
		mark(maxProfit)
		mark(minReturn)
		mark(maxReturn)
		mark(maxDD)
	}
	// Segment IDs survive reduction. Renderers must insert a gap whenever the
	// ID changes, even when the intervening missing minute was not selected.
	out := make([]Point, 0, selectedCount)
	for i, p := range points {
		if selected[i] {
			out = append(out, p)
		}
	}
	return out, true
}

type rawPoint struct {
	timeMS    int64
	segment   int
	reason    string
	eq        decimal.Decimal
	netProfit decimal.Decimal
	nav       decimal.Decimal
	peak      decimal.Decimal
	hasEq     bool
	hasSeries bool
}

func rawPointHasGreaterDD(a, b *rawPoint) bool {
	aZero := a.nav.GreaterThanOrEqual(a.peak)
	bZero := b.nav.GreaterThanOrEqual(b.peak)
	if aZero {
		return false
	}
	if bZero {
		return true
	}
	if a.peak.Equal(b.peak) {
		return a.nav.LessThan(b.nav)
	}
	return a.nav.Mul(b.peak).LessThan(b.nav.Mul(a.peak))
}

// reduceRawPoints performs the exact same bucket extrema selection as reducePoints,
// using monotonic nav/peak order and deferring ReturnPct/DrawdownPct arithmetic and
// decimal pointer allocations to only the <= 1,680 selected display points.
func reduceRawPoints(points []rawPoint) ([]Point, bool) {
	n := len(points)
	selected := make([]bool, n)
	selectedCount := 0
	mark := func(idx int) {
		if idx >= 0 && !selected[idx] {
			selected[idx] = true
			selectedCount++
		}
	}
	for bucket := 0; bucket < 240; bucket++ {
		a, b := bucket*n/240, (bucket+1)*n/240
		mark(a)
		mark(b - 1)
		minProfit, maxProfit, minReturn, maxReturn, maxDD := -1, -1, -1, -1, -1
		for i := a; i < b; i++ {
			p := &points[i]
			if !p.hasSeries {
				continue
			}
			if minProfit < 0 || p.netProfit.LessThan(points[minProfit].netProfit) {
				minProfit = i
			}
			if maxProfit < 0 || p.netProfit.GreaterThan(points[maxProfit].netProfit) {
				maxProfit = i
			}
			if minReturn < 0 || p.nav.LessThan(points[minReturn].nav) {
				minReturn = i
			}
			if maxReturn < 0 || p.nav.GreaterThan(points[maxReturn].nav) {
				maxReturn = i
			}
			if maxDD < 0 || rawPointHasGreaterDD(p, &points[maxDD]) {
				maxDD = i
			}
		}
		mark(minProfit)
		mark(maxProfit)
		mark(minReturn)
		mark(maxReturn)
		mark(maxDD)
	}
	out := make([]Point, 0, selectedCount)
	for i := range points {
		if !selected[i] {
			continue
		}
		rp := &points[i]
		p := Point{TimeMS: rp.timeMS, Segment: rp.segment, Reason: rp.reason}
		if rp.hasEq {
			p.StatisticalEquity = ptr(rp.eq)
		}
		if rp.hasSeries {
			ret := decimal.Zero
			if !rp.nav.Equal(decimalOne) {
				ret = rp.nav.Sub(decimalOne).Mul(decimalHundred)
			}
			dd := decimal.Zero
			if rp.nav.LessThan(rp.peak) {
				dd = decimalOne.Sub(rp.nav.DivRound(rp.peak, 24)).Mul(decimalHundred)
			}
			p.NetProfit = ptr(rp.netProfit)
			p.ReturnPct = ptr(ret)
			p.DrawdownPct = ptr(dd)
		}
		out = append(out, p)
	}
	return out, true
}
