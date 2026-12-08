package accounts

import (
	"github.com/shopspring/decimal"
	"portexa/internal/analytics"
	"portexa/internal/storage"
)

type scaledValuation struct {
	row            *storage.Snapshot
	maxAge         int64
	obsToMS        int64
	spanOK         bool
	scaled         bool
	reason         string
	included       int
	unknownCadence bool
	balance        decimal.Decimal
	credit         decimal.Decimal
	equity         decimal.Decimal
	floating       decimal.Decimal
	tolerance      decimal.Decimal
}

func (source *analyticsSource) prepareValuation(row *storage.Snapshot, unit string) scaledValuation {
	if row == nil {
		return scaledValuation{maxAge: analytics.MaxAge}
	}
	maxAge := analytics.MaxAge
	if !row.RestVerified {
		maxAge = analytics.EffectiveMaxAgeMS(row.CollectionIntervalSeconds)
	}
	reason := ""
	if row.UnitRevision != source.account.UnitRevision || source.account.Currency == nil || row.NativeCurrency != *source.account.Currency {
		reason = "unit_changed"
	}
	sv := scaledValuation{
		row:            row,
		maxAge:         maxAge,
		obsToMS:        row.ObservedToMS,
		spanOK:         row.ObservedToMS-row.ObservedFromMS <= analytics.MaxAge,
		reason:         reason,
		unknownCadence: row.CollectionIntervalSeconds == nil,
	}
	if unit == "USD" {
		if row.USDScale == nil {
			sv.reason = "unit_unconfirmed"
		} else if !row.USDScale.Equal(analyticsDecimalOne) {
			scale := *row.USDScale
			sv.scaled = true
			sv.balance = row.Balance.Mul(scale)
			sv.credit = row.Credit.Mul(scale)
			sv.equity = row.Equity.Mul(scale)
			sv.floating = row.FloatingNetProfit.Mul(scale)
			sv.tolerance = analytics.Tolerance.Mul(scale)
		}
	}
	if sv.reason == "" {
		sv.included = 1
	}
	return sv
}

func (sv *scaledValuation) fillInto(dst *analytics.Sample, at int64) {
	dst.TimeMS = at
	dst.Expected = 1
	row := sv.row
	if row == nil {
		dst.Reason = "missing_samples"
		dst.Tolerance = analytics.Tolerance
		dst.MaxAgeMS = analytics.MaxAge
		return
	}
	dst.ID = row.ID
	dst.ObservedFromMS = row.ObservedFromMS
	dst.ObservedToMS = row.ObservedToMS
	dst.MaxAgeMS = sv.maxAge
	if !sv.spanOK || at-sv.obsToMS > sv.maxAge || sv.obsToMS-at > analytics.MaxAge {
		dst.Reason = "missing_samples"
		dst.Tolerance = analytics.Tolerance
		return
	}
	dst.Reason = sv.reason
	dst.Included = sv.included
	dst.UnknownCadence = sv.unknownCadence
	if sv.scaled {
		dst.Balance = sv.balance
		dst.Credit = sv.credit
		dst.Equity = sv.equity
		dst.Floating = sv.floating
		dst.Tolerance = sv.tolerance
	} else {
		dst.Balance = row.Balance
		dst.Credit = row.Credit
		dst.Equity = row.Equity
		dst.Floating = row.FloatingNetProfit
		dst.Tolerance = analytics.Tolerance
	}
}

func (sv *scaledValuation) sampleAt(at int64) analytics.Sample {
	var p analytics.Sample
	sv.fillInto(&p, at)
	return p
}

func (source *analyticsSource) valuation(row *storage.Snapshot, at int64, unit string) analytics.Sample {
	sv := source.prepareValuation(row, unit)
	return sv.sampleAt(at)
}

func (source *analyticsSource) laterValuationUsable(p analytics.Sample) bool {
	if analytics.SampleReason(p, source.input.Events) != "" {
		return false
	}
	from, to := min(p.TimeMS, p.ObservedFromMS-999), p.ObservedToMS+1
	if !source.covered(from, to) || analyticsMember(source.account, p.TimeMS) != analyticsMember(source.account, p.ObservedToMS) {
		return false
	}
	for _, issue := range source.input.ScopedReasons {
		if issue.FromMS < to && issue.ToMS > from {
			return false
		}
	}
	ranges := eventWallRanges(source.entries, from, to)
	for _, wall := range source.unresolvedWalls {
		if wallCouldAffect(wall, ranges) {
			return false
		}
	}
	return true
}
