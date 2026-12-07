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

		ledgerReasons := make([]string, len(input.LedgerReasons), len(input.LedgerReasons)+4)
		copy(ledgerReasons, input.LedgerReasons)
		capitalReasons := make([]string, len(input.CapitalReasons), len(input.CapitalReasons)+2)
		copy(capitalReasons, input.CapitalReasons)
		for _, issue := range input.ScopedReasons {
			if issue.FromMS < to && issue.ToMS > from {
				if issue.Capital {
					capitalReasons = append(capitalReasons, issue.Reason)
				} else {
					ledgerReasons = append(ledgerReasons, issue.Reason)
				}
			}
		}
		historyComplete := sampleCount >= 2 && b-1 <= len(input.Coverage) && uncoveredPrefix[b-1]-uncoveredPrefix[a] == 0
		if !historyComplete {
			ledgerReasons = append(ledgerReasons, "history_incomplete")
		}
		unresolvedTimes := input.UnresolvedTimes
		if input.UnresolvedTimesByDay != nil {
			unresolvedTimes = input.UnresolvedTimesByDay[day.Date]
		}
		if unresolvedTimes > 0 {
			ledgerReasons = append(ledgerReasons, "time_unresolved")
		}

		events := eventsBetween(input.Events, from, to)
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
		if sampleCount < 2 {
			profitReasons = append(profitReasons, "insufficient_samples")
		} else {
			firstSample, lastSample := input.Samples[a], input.Samples[b-1]
			boundaryOffsetMS = max(0,
				firstSample.TimeMS-firstSample.ObservedFromMS, firstSample.ObservedToMS-firstSample.TimeMS,
				lastSample.TimeMS-lastSample.ObservedFromMS, lastSample.ObservedToMS-lastSample.TimeMS)
			laterBoundary = firstSample.ObservedToMS > firstSample.TimeMS || lastSample.ObservedToMS > lastSample.TimeMS
			if reasons[a] != "" {
				profitReasons = append(profitReasons, "missing_start", reasons[a])
			}
			if reasons[b-1] != "" {
				profitReasons = append(profitReasons, "missing_end", reasons[b-1])
			}
			if reasons[a] == "" && reasons[b-1] == "" {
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
			Partial: day.Partial, NetProfit: netProfit,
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
