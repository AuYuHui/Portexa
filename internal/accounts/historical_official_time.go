package accounts

import (
	"context"
	"math"
	"time"

	"gorm.io/gorm"
	"portexa/internal/storage"
)

// Use the complete rule sequence before slicing a query. A one-day query in
// the middle of a calibration must see the same adjacent rules as a month.
func historicalRules(ctx context.Context, tx *gorm.DB, server storage.Server, rules []serverTimeRule, from, to int64) ([]timeRuleEntry, error) {
	official, ok := officialClockRule(server)
	if !ok || official.Kind != "broker_us_dst" {
		return trendTimeEntries(rules, from, to), nil
	}
	all := trendTimeEntries(rules, 0, math.MaxInt64)
	selected := make([]timeRuleEntry, 0, len(all))
	for i, entry := range all {
		if entry.FromUTCMS >= to || entry.UntilUTCMS != nil && *entry.UntilUTCMS <= from {
			continue
		}
		if i > 0 && i+1 < len(all) && confirmsOfficialPeriod(official, all[i-1], entry, all[i+1]) {
			// Obsolete observations cannot establish a clock, but a contrary
			// observation must still veto continuity, even after removal.
			var conflict bool
			err := tx.WithContext(ctx).Raw(`SELECT EXISTS (
				SELECT 1 FROM trade_clock_observations
				WHERE server_id=? AND state='accepted' AND window_to_ms>=?
				AND window_from_ms<? AND offset_minutes<>?
			)`, server.ID, entry.FromUTCMS, *entry.UntilUTCMS, entry.OffsetMinutes).Scan(&conflict).Error
			if err != nil {
				return nil, err
			}
			if !conflict {
				official.FromUTCMS, official.UntilUTCMS = entry.FromUTCMS, entry.UntilUTCMS
				entry = official
			}
		}
		selected = append(selected, entry)
	}
	return selected, nil
}

// The independent broker policy must have been explicitly in effect on both
// sides. Never extrapolate a measured offset or cross a DST transition.
func confirmsOfficialPeriod(official, before, measured, after timeRuleEntry) bool {
	if measured.Kind != "observed_offset" || measured.PolicyID != "trade-events-v1" ||
		before.UntilUTCMS == nil || *before.UntilUTCMS != measured.FromUTCMS ||
		measured.UntilUTCMS == nil || *measured.UntilUTCMS != after.FromUTCMS {
		return false
	}
	for _, edge := range []timeRuleEntry{before, after} {
		if edge.Kind != official.Kind || edge.Zone != official.Zone || edge.PolicyID != official.PolicyID ||
			edge.SourceRef != official.SourceRef {
			return false
		}
	}
	zone, err := official.loadLocation()
	if err != nil {
		return false
	}
	start := time.UnixMilli(measured.FromUTCMS)
	_, until := start.In(zone).ZoneBounds()
	if !until.IsZero() && until.UnixMilli() < after.FromUTCMS {
		return false
	}
	loc, _, err := serverLocation(official, start)
	if err != nil {
		return false
	}
	_, seconds := start.In(loc).Zone()
	return seconds == measured.OffsetMinutes*60
}
