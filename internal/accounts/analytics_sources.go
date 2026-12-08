package accounts

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"portexa/internal/analytics"
	"portexa/internal/marketrest"
	"portexa/internal/storage"
	"portexa/mt5"
)

type analyticsCoverage struct {
	storage.HistoryCoverage
	SourceThroughMS int64
}

type coverageInterval struct {
	start   uint64
	end     uint64
	through int64
}

type coverageSeg struct {
	start   uint64
	end     uint64
	through int64
}

type coverageMaxHeap []coverageSeg

func (h coverageMaxHeap) Len() int           { return len(h) }
func (h coverageMaxHeap) Less(i, j int) bool { return h[i].through > h[j].through }
func (h coverageMaxHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *coverageMaxHeap) Push(x any)        { *h = append(*h, x.(coverageSeg)) }
func (h *coverageMaxHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type analyticsSource struct {
	account         storage.Account
	server          storage.Server
	entries         []timeRuleEntry
	mergedEntries   [][2]int64
	coverage        []analyticsCoverage
	covIntervals    []coverageInterval
	entryHint        int
	mergedHint       int
	covHint          int
	wallOffsetValid  bool
	wallOffsetEntry  int
	wallOffsetFromMS int64
	wallOffsetToMS   int64
	wallOffsetSec    int64
	covFastFromMS    int64
	covFastToMS      int64
	input            analytics.Input
	cutoff          int64
	hash            hash.Hash
	hashBuf         []byte
	readOrders      int
	unresolvedWalls []uint32
	restWindows     map[string]storage.MarketRestWindow
	restPolicies    map[int64]storage.MarketRestPolicy
}

func (s *Service) analyticsSource(ctx context.Context, account storage.Account, request AnalyticsRequest) (*analyticsSource, error) {
	return s.analyticsSourceTx(ctx, s.Store.Read, account, request, s.Now().UnixMilli())
}

func (s *Service) analyticsSourceTx(ctx context.Context, tx *gorm.DB, account storage.Account, request AnalyticsRequest, nowMS int64) (*analyticsSource, error) {
	from, to, unit := request.FromMS, request.ToMS, request.Unit
	source := &analyticsSource{account: account, cutoff: to, hash: sha256.New(), hashBuf: make([]byte, 0, 256)}
	source.input = analytics.Input{AccountID: account.ID, Label: account.Label, Currency: "USD", FromMS: from, ToMS: to,
		Events: []analytics.Event{}, LedgerReasons: []string{}}
	if unit == "native" && account.Currency != nil {
		source.input.Currency = *account.Currency
	}
	scaleKey := "unconfirmed"
	if account.USDScale != nil {
		scaleKey = account.USDScale.String()
	}
	fmt.Fprintf(source.hash, "account:%s:%d:%s:%s|", account.ID, account.UnitRevision, source.input.Currency, scaleKey)
	if account.Currency == nil || account.UnitVerifiedAtMS == nil || unit == "USD" && account.USDScale == nil {
		source.input.LedgerReasons = append(source.input.LedgerReasons, "unit_unconfirmed")
	}
	if err := tx.WithContext(ctx).First(&source.server, "id=?", account.ServerID).Error; err != nil {
		return nil, err
	}
	margin := int64(26 * time.Hour / time.Millisecond)
	entries, evidence, err := historicalTimeEntries(ctx, tx, source.server, max(0, from-margin-analytics.MaxAge-1000), to+margin)
	if err != nil {
		return nil, err
	}
	source.entries = entries
	if len(source.entries) == 0 {
		source.input.LedgerReasons = append(source.input.LedgerReasons, "time_unresolved")
	}
	fmt.Fprintf(source.hash, "calendar:%s|", evidence)
	var includedWall uint32
	hasIncludedWall := false
	if account.IncludedAtMS != nil {
		includedWall, hasIncludedWall = source.wall(*account.IncludedAtMS)
		if !hasIncludedWall && *account.IncludedAtMS < from-margin-analytics.MaxAge-1000 {
			incEntries, _, err := historicalTimeEntries(ctx, tx, source.server, max(0, *account.IncludedAtMS-margin), *account.IncludedAtMS+margin)
			if err != nil {
				return nil, err
			}
			probe := analyticsSource{entries: incEntries}
			includedWall, hasIncludedWall = probe.wall(*account.IncludedAtMS)
		}
	}
	var rawCoverage []struct {
		storage.HistoryCoverage
		SourceThroughMS *int64
	}
	covQuery := tx.WithContext(ctx).Table("history_coverage c").
		Where("c.account_id=? AND c.unit_revision=?", account.ID, account.UnitRevision).
		Order("c.start_wall,c.end_wall")
	if hasIncludedWall {
		covQuery = covQuery.Where("c.end_wall>?", includedWall)
	}
	if source.server.Protocol == "mt5" {
		covQuery = covQuery.Select(`c.*,(SELECT r.started_at_ms FROM history_runs r WHERE r.account_id=c.account_id AND r.coverage_id=c.id AND r.state='succeeded' AND r.completion_reason=? ORDER BY r.started_at_ms DESC LIMIT 1) AS source_through_ms`, mt5HistoryComplete)
	} else {
		covQuery = covQuery.Select(`c.*,(SELECT r.started_at_ms FROM history_runs r WHERE r.account_id=c.account_id AND r.coverage_id=c.id AND r.state='succeeded' ORDER BY r.started_at_ms DESC LIMIT 1) AS source_through_ms`)
	}
	if err := covQuery.Scan(&rawCoverage).Error; err != nil {
		return nil, err
	}
	source.coverage = make([]analyticsCoverage, 0, len(rawCoverage))
	for _, row := range rawCoverage {
		if row.SourceThroughMS == nil {
			continue
		}
		if hasIncludedWall && row.EndWall <= includedWall {
			continue
		}
		if hasIncludedWall && row.CheckedThroughWall != nil && *row.CheckedThroughWall <= includedWall {
			continue
		}
		c := analyticsCoverage{HistoryCoverage: row.HistoryCoverage, SourceThroughMS: *row.SourceThroughMS}
		source.coverage = append(source.coverage, c)
		fmt.Fprintf(source.hash, "coverage:%s:%d:%d:%d|", c.ID, c.StartWall, c.EndWall, c.SourceThroughMS)
		if c.CheckedThroughWall != nil {
			fmt.Fprintf(source.hash, "checked_through:%d|", *c.CheckedThroughWall)
		}
	}
	source.buildCoverageIndex()
	if wall, ok := source.wall(to - 1); ok {
		through := int64(0)
		for _, c := range source.coverage {
			if c.StartWall <= wall && c.EndWall > wall {
				through = max(through, c.SourceThroughMS)
			}
		}
		if through > 0 {
			source.cutoff = min(to, through/analytics.Minute*analytics.Minute)
		}
	}
	requestedCutoff := source.cutoff
	var last storage.Snapshot
	var lastMS sql.NullInt64
	if err := tx.WithContext(ctx).Raw(
		`SELECT observed_to_ms FROM account_snapshots WHERE account_id=? AND observed_to_ms<=? ORDER BY observed_to_ms DESC, id ASC LIMIT 1`,
		account.ID, source.cutoff,
	).Scan(&lastMS).Error; err != nil {
		return nil, err
	}
	if lastMS.Valid {
		latest := tx.WithContext(ctx).Where("account_id=? AND observed_to_ms=?", account.ID, lastMS.Int64).
			Order("id DESC").Limit(1).Find(&last)
		if latest.Error != nil {
			return nil, latest.Error
		}
		if latest.RowsAffected > 0 {
			source.cutoff = min(source.cutoff, (last.ObservedToMS+analytics.Minute-1)/analytics.Minute*analytics.Minute)
		}
	}
	if err := s.analyticsEvents(ctx, tx, source, from-(marketrest.Interval+marketrest.Grace).Milliseconds()-1000, to+(marketrest.Interval+marketrest.Grace).Milliseconds()+1, request); err != nil {
		return nil, err
	}
	// An already verified historical rest interval can cover a requested end
	// between samples. A live, unbracketed tail still uses the original cutoff.
	if last.RestVerified && source.cutoff < requestedCutoff && requestedCutoff-last.ObservedToMS <= (marketrest.Interval+marketrest.Grace).Milliseconds() {
		var after storage.Snapshot
		row := tx.WithContext(ctx).Where("account_id=? AND observed_to_ms>=? AND observed_to_ms<=?", account.ID, requestedCutoff, min(requestedCutoff+(marketrest.Interval+marketrest.Grace).Milliseconds(), nowMS)).Order("observed_to_ms,id").Limit(1).Find(&after)
		if row.Error != nil {
			return nil, row.Error
		}
		if row.RowsAffected > 0 {
			valid, err := analyticsRestBridge(ctx, tx, source, last, after, unit)
			if err != nil {
				return nil, err
			}
			if valid {
				source.cutoff = requestedCutoff
			}
		}
	}
	return source, nil
}

func (source *analyticsSource) buildCoverageIndex() {
	source.mergedEntries = source.mergedEntries[:0]
	for _, entry := range source.entries {
		if entry.UntilUTCMS == nil || *entry.UntilUTCMS <= entry.FromUTCMS {
			continue
		}
		from, until := entry.FromUTCMS, *entry.UntilUTCMS
		if n := len(source.mergedEntries); n > 0 && from <= source.mergedEntries[n-1][1] {
			if until > source.mergedEntries[n-1][1] {
				source.mergedEntries[n-1][1] = until
			}
		} else {
			source.mergedEntries = append(source.mergedEntries, [2]int64{from, until})
		}
	}

	segs := make([]coverageSeg, 0, len(source.coverage))
	xs := make([]uint64, 0, len(source.coverage)*2)
	for _, c := range source.coverage {
		end := c.EndWall
		if c.CheckedThroughWall != nil {
			end = *c.CheckedThroughWall
		}
		if end <= c.StartWall {
			continue
		}
		s, e := uint64(c.StartWall), uint64(end)
		segs = append(segs, coverageSeg{start: s, end: e, through: c.SourceThroughMS})
		xs = append(xs, s, e)
	}
	source.covIntervals = source.covIntervals[:0]
	if len(segs) == 0 {
		return
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].start < segs[j].start })
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	uniq := xs[:0]
	for _, x := range xs {
		if len(uniq) == 0 || uniq[len(uniq)-1] != x {
			uniq = append(uniq, x)
		}
	}
	h := coverageMaxHeap{}
	segIdx := 0
	for i := 0; i+1 < len(uniq); i++ {
		x0, x1 := uniq[i], uniq[i+1]
		for segIdx < len(segs) && segs[segIdx].start == x0 {
			heap.Push(&h, segs[segIdx])
			segIdx++
		}
		for len(h) > 0 && h[0].end <= x0 {
			heap.Pop(&h)
		}
		if len(h) == 0 {
			continue
		}
		through := h[0].through
		if n := len(source.covIntervals); n > 0 && source.covIntervals[n-1].end == x0 && source.covIntervals[n-1].through == through {
			source.covIntervals[n-1].end = x1
		} else {
			source.covIntervals = append(source.covIntervals, coverageInterval{start: x0, end: x1, through: through})
		}
	}
}

func (source *analyticsSource) wall(stamp int64) (uint32, bool) {
	entries := source.entries
	if len(entries) == 0 {
		return 0, false
	}
	idx := -1
	if source.entryHint >= 0 && source.entryHint < len(entries) {
		e := entries[source.entryHint]
		if stamp >= e.FromUTCMS && (e.UntilUTCMS == nil || stamp < *e.UntilUTCMS) {
			idx = source.entryHint
		} else if source.entryHint+1 < len(entries) {
			next := entries[source.entryHint+1]
			if stamp >= next.FromUTCMS && (next.UntilUTCMS == nil || stamp < *next.UntilUTCMS) {
				idx = source.entryHint + 1
			}
		}
	}
	if idx < 0 {
		cand := sort.Search(len(entries), func(i int) bool { return entries[i].FromUTCMS > stamp }) - 1
		if cand >= 0 && stamp >= entries[cand].FromUTCMS && (entries[cand].UntilUTCMS == nil || stamp < *entries[cand].UntilUTCMS) {
			idx = cand
		}
	}
	if idx < 0 {
		return 0, false
	}
	source.entryHint = idx
	entry := entries[idx]
	unixSec := stamp / 1000
	if stamp < 0 {
		unixSec = time.UnixMilli(stamp).Unix()
	}
	var offset int64
	switch entry.Kind {
	case "observed_offset":
		if entry.PolicyID != "trade-events-v1" || entry.OffsetMinutes < -720 || entry.OffsetMinutes > 840 || entry.OffsetMinutes%15 != 0 {
			return 0, false
		}
		offset = int64(entry.OffsetMinutes) * 60
	case "broker_us_dst":
		if entry.Zone != "America/New_York" {
			return 0, false
		}
		if source.wallOffsetValid && source.wallOffsetEntry == idx && stamp >= source.wallOffsetFromMS && stamp < source.wallOffsetToMS {
			offset = source.wallOffsetSec
		} else {
			ny, err := entry.loadLocation()
			if err != nil {
				return 0, false
			}
			local := time.UnixMilli(stamp).In(ny)
			offset = 7200
			if local.IsDST() {
				offset = 10800
			}
			zStart, zEnd := local.ZoneBounds()
			fromBound, toBound := int64(math.MinInt64), int64(math.MaxInt64)
			if !zStart.IsZero() {
				fromBound = zStart.UnixMilli()
			}
			if !zEnd.IsZero() {
				toBound = zEnd.UnixMilli()
			}
			source.wallOffsetValid = true
			source.wallOffsetEntry = idx
			source.wallOffsetFromMS = fromBound
			source.wallOffsetToMS = toBound
			source.wallOffsetSec = offset
		}
	case "iana":
		if entry.Zone == "Local" {
			return 0, false
		}
		if source.wallOffsetValid && source.wallOffsetEntry == idx && stamp >= source.wallOffsetFromMS && stamp < source.wallOffsetToMS {
			offset = source.wallOffsetSec
		} else {
			zone, err := entry.loadLocation()
			if err != nil {
				return 0, false
			}
			local := time.UnixMilli(stamp).In(zone)
			_, off := local.Zone()
			offset = int64(off)
			zStart, zEnd := local.ZoneBounds()
			fromBound, toBound := int64(math.MinInt64), int64(math.MaxInt64)
			if !zStart.IsZero() {
				fromBound = zStart.UnixMilli()
			}
			if !zEnd.IsZero() {
				toBound = zEnd.UnixMilli()
			}
			source.wallOffsetValid = true
			source.wallOffsetEntry = idx
			source.wallOffsetFromMS = fromBound
			source.wallOffsetToMS = toBound
			source.wallOffsetSec = offset
		}
	default:
		return 0, false
	}
	wall := unixSec + offset
	if wall < 0 || wall > 2147483647 {
		return 0, false
	}
	return uint32(wall), true
}

func (source *analyticsSource) utcCovered(from, to int64) bool {
	merged := source.mergedEntries
	if len(merged) == 0 {
		return false
	}
	idx := -1
	if source.mergedHint >= 0 && source.mergedHint < len(merged) {
		m := merged[source.mergedHint]
		if from >= m[0] && from < m[1] {
			idx = source.mergedHint
		} else if source.mergedHint+1 < len(merged) {
			next := merged[source.mergedHint+1]
			if from >= next[0] && from < next[1] {
				idx = source.mergedHint + 1
			}
		}
	}
	if idx < 0 {
		cand := sort.Search(len(merged), func(i int) bool { return merged[i][1] > from })
		if cand < len(merged) && merged[cand][0] <= from {
			idx = cand
		}
	}
	if idx < 0 {
		return false
	}
	source.mergedHint = idx
	return merged[idx][1] >= to
}

func (source *analyticsSource) covered(from, to int64) bool {
	if source.account.IncludedAtMS != nil {
		inc := *source.account.IncludedAtMS
		if to <= inc {
			return true
		}
		if from < inc {
			from = inc
		}
	}
	if source.covFastToMS > source.covFastFromMS && from >= source.covFastFromMS && to <= source.covFastToMS {
		return true
	}
	if !source.utcCovered(from, to) {
		return false
	}
	a, okA := source.wall(from)
	b, okB := source.wall(to - 1)
	// A discontinuous or repeated server minute needs its own verified window.
	if !okA || !okB || int64(b)-int64(a) != (to-1)/1000-from/1000 {
		return false
	}
	intervals := source.covIntervals
	if len(intervals) == 0 {
		return false
	}
	pos, end := uint64(a), uint64(b)+1
	idx := -1
	if source.covHint >= 0 && source.covHint < len(intervals) {
		iv := intervals[source.covHint]
		if pos >= iv.start && pos < iv.end {
			idx = source.covHint
		} else if source.covHint+1 < len(intervals) {
			next := intervals[source.covHint+1]
			if pos >= next.start && pos < next.end {
				idx = source.covHint + 1
			}
		}
	}
	if idx < 0 {
		idx = sort.Search(len(intervals), func(i int) bool { return intervals[i].end > pos })
	}
	startIdx := idx
	for pos < end {
		if idx >= len(intervals) || intervals[idx].start > pos || intervals[idx].through < to {
			return false
		}
		pos = intervals[idx].end
		source.covHint = idx
		idx++
	}
	// Cache the contiguous fast-path UTC window whenever a single merged rule,
	// constant-offset time rule segment, and coverage interval span forward.
	if idx == startIdx+1 && source.mergedHint >= 0 && source.mergedHint < len(source.mergedEntries) &&
		source.entryHint >= 0 && source.entryHint < len(source.entries) {
		iv := intervals[startIdx]
		m := source.mergedEntries[source.mergedHint]
		e := source.entries[source.entryHint]
		if from >= m[0] && from >= e.FromUTCMS {
			fastTo := m[1]
			if e.UntilUTCMS != nil && *e.UntilUTCMS < fastTo {
				fastTo = *e.UntilUTCMS
			}
			var offsetSec int64
			offsetOK := false
			if e.Kind == "observed_offset" {
				offsetSec = int64(e.OffsetMinutes) * 60
				offsetOK = true
			} else if source.wallOffsetValid && source.wallOffsetEntry == source.entryHint && from >= source.wallOffsetFromMS {
				if source.wallOffsetToMS < fastTo {
					fastTo = source.wallOffsetToMS
				}
				offsetSec = source.wallOffsetSec
				offsetOK = true
			}
			if offsetOK && iv.end <= 2147483647 {
				ivEndUTC := (int64(iv.end) - offsetSec) * 1000
				if ivEndUTC < fastTo {
					fastTo = ivEndUTC
				}
				if iv.through < fastTo {
					fastTo = iv.through
				}
				if fastTo > to {
					source.covFastFromMS = from
					source.covFastToMS = fastTo
				}
			}
		}
	}
	return true
}

func analyticsRestBridge(ctx context.Context, tx *gorm.DB, source *analyticsSource, a, b storage.Snapshot, unit string) (bool, error) {
	if !restPairPossible(a, b) {
		return false, nil
	}
	if a.RestWindowID != "" {
		if source.restWindows == nil {
			source.restWindows = map[string]storage.MarketRestWindow{}
		}
		w, ok := source.restWindows[a.RestWindowID]
		if !ok {
			if err := tx.WithContext(ctx).First(&w, "id=? AND account_id=? AND policy_revision=?", a.RestWindowID, a.AccountID, a.RestPolicyRevision).Error; err != nil {
				return false, err
			}
			source.restWindows[w.ID] = w
			fmt.Fprintf(source.hash, "rest-window:%s:%d:%d:%d:%s|", w.ID, w.FromMS, w.UntilMS, w.EffectiveAtMS, w.ModelIDsJSON)
		}
		if a.ObservedFromMS-999 < max(w.FromMS, w.EffectiveAtMS) || b.ObservedToMS >= w.UntilMS {
			return false, nil
		}
	}
	if source.restPolicies == nil {
		source.restPolicies = map[int64]storage.MarketRestPolicy{}
	}
	policy, ok := source.restPolicies[a.RestPolicyRevision]
	if !ok {
		var err error
		policy, err = readRestPolicy(tx.WithContext(ctx), a.RestPolicyRevision)
		if err != nil {
			return false, err
		}
		source.restPolicies[a.RestPolicyRevision] = policy
		fmt.Fprintf(source.hash, "rest-policy:%d:%s:%d:%s|", policy.Revision, policy.Template, policy.EffectiveAtMS, policy.ExcludedAccountsJSON)
	}
	if !restPolicyIncludes(policy, a.AccountID, a.ObservedFromMS-999) || len(source.input.LedgerReasons) > 0 {
		return false, nil
	}
	from, to := a.ObservedFromMS-999, b.ObservedToMS+1
	if !source.covered(from, to) {
		return false, nil
	}
	p := source.valuation(&a, a.ObservedToMS, unit)
	p.TimeMS = b.ObservedToMS
	if analytics.SampleReason(p, source.input.Events) != "" {
		return false, nil
	}
	for _, issue := range source.input.ScopedReasons {
		if issue.FromMS < to && issue.ToMS > from {
			return false, nil
		}
	}
	ranges := eventWallRanges(source.entries, from, to)
	for _, wall := range source.unresolvedWalls {
		if wallCouldAffect(wall, ranges) {
			return false, nil
		}
	}
	return true, nil
}

type analyticsOrder struct {
	storage.HistoryOrder
	ManualCategory      *string
	ManualBasedRevision *int64
	ManualRevision      *int64
}

func classificationKey(order analyticsOrder) (string, string) {
	if order.ManualCategory != nil && order.ManualBasedRevision != nil && *order.ManualBasedRevision == order.Revision {
		return *order.ManualCategory, "manual:" + strconv.FormatInt(*order.ManualRevision, 10)
	}
	category, _, version := currentAutomaticFundResult(order.HistoryOrder)
	return category, "automatic:" + version
}

func analyticsTradeDetails(order storage.HistoryOrder) *analytics.TradeDetails {
	detail := &analytics.TradeDetails{Side: "buy"}
	if order.Command == 1 {
		detail.Side = "sell"
	}
	if order.ExactLots != nil {
		detail.Lots = *order.ExactLots
	} else {
		detail.Lots = decimal.New(int64(order.VolumeHundredths), -2)
	}
	ticket := strconv.FormatInt(order.Ticket, 10)
	if order.MT5DealType == nil {
		detail.OrderTicket = ticket
		return detail
	}
	detail.DealTicket = ticket
	if order.MT5OrderTicket != nil && *order.MT5OrderTicket > 0 {
		detail.OrderTicket = strconv.FormatInt(*order.MT5OrderTicket, 10)
	}
	switch *order.MT5DealType {
	case mt5.DealBuyCanceled:
		detail.Side = "buy_canceled"
	case mt5.DealSellCanceled:
		detail.Side = "sell_canceled"
	}
	return detail
}

func (source *analyticsSource) writeOrderHash(ticket, revision int64, sourceHash []byte, category, classification string) {
	buf := source.hashBuf[:0]
	buf = append(buf, "order:"...)
	buf = strconv.AppendInt(buf, ticket, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, revision, 10)
	buf = append(buf, ':')
	n := len(buf)
	buf = append(buf, make([]byte, hex.EncodedLen(len(sourceHash)))...)
	hex.Encode(buf[n:], sourceHash)
	buf = append(buf, ':')
	buf = append(buf, category...)
	buf = append(buf, ':')
	buf = append(buf, classification...)
	buf = append(buf, '|')
	source.hash.Write(buf)
	source.hashBuf = buf
}

func (source *analyticsSource) writeEffectiveHash(ticket, instant int64, kind, key string) {
	buf := source.hashBuf[:0]
	buf = append(buf, "effective:"...)
	buf = strconv.AppendInt(buf, ticket, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, instant, 10)
	buf = append(buf, ':')
	buf = append(buf, kind...)
	buf = append(buf, ':')
	buf = append(buf, key...)
	buf = append(buf, '|')
	source.hash.Write(buf)
	source.hashBuf = buf
}

type rowCountLogger struct {
	logger.Interface
	sql string
	ran bool
}

func (l *rowCountLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.sql, _ = fc()
	l.ran = true
}

func (s *Service) analyticsEvents(ctx context.Context, tx *gorm.DB, source *analyticsSource, from, to int64, request AnalyticsRequest) (runErr error) {
	started := time.Now()
	capture := &rowCountLogger{Interface: logger.Discard}
	query := withClassification(currentHistory(tx.Session(&gorm.Session{Logger: capture}).WithContext(ctx), source.account.ID)).
		Where("o.command IN (0,1,6,7) AND o.event_time_wall>=? AND o.event_time_wall<?",
			max(0, from/1000-24*3600), to/1000+24*3600).
		Select(`o.ticket,o.revision,o.source_run_id,o.source_hash,o.unit_revision,o.native_currency,
			o.command,o.symbol,o.comment,o.automatic_category,o.automatic_reason,o.automatic_rule_version,
			o.volume_hundredths,o.event_time_wall,o.commission,o.swap,o.taxes,o.net_profit,
			o.mt5_deal_type,o.mt5_entry,o.mt5_order_ticket,o.mt5_wall_time_ms,o.exact_lots,o.fee,
			c.category,c.based_trade_revision,c.revision`).
		Order("o.event_time_wall,o.ticket")
	count := 0
	defer func() {
		if tx.Logger != nil && capture.ran {
			tx.Logger.Trace(ctx, started, func() (string, int64) {
				return capture.sql, int64(count)
			}, runErr)
		}
	}()
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		count++
		if count%512 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		source.readOrders = count
		if count > 200_000 {
			return &InputError{"分析区间交易过多，请缩短时间范围"}
		}
		var order analyticsOrder
		var commStr, swapStr, taxStr string
		var dealType, dealEntry, orderTicket, wallMS sql.NullInt64
		var exactLots, feeStr sql.NullString
		var manualCat sql.NullString
		var manualBased, manualRev sql.NullInt64
		order.AccountID = source.account.ID
		if err := rows.Scan(
			&order.Ticket, &order.Revision, &order.SourceRunID, &order.SourceHash, &order.UnitRevision, &order.NativeCurrency,
			&order.Command, &order.Symbol, &order.Comment, &order.AutomaticCategory, &order.AutomaticReason, &order.AutomaticRuleVersion,
			&order.VolumeHundredths, &order.EventTimeWall, &commStr, &swapStr, &taxStr, &order.NetProfit,
			&dealType, &dealEntry, &orderTicket, &wallMS, &exactLots, &feeStr,
			&manualCat, &manualBased, &manualRev,
		); err != nil {
			return err
		}
		if dealType.Valid {
			v := mt5.DealType(dealType.Int64)
			order.MT5DealType = &v
		}
		if dealEntry.Valid {
			v := mt5.DealEntry(dealEntry.Int64)
			order.MT5Entry = &v
		}
		if orderTicket.Valid {
			v := orderTicket.Int64
			order.MT5OrderTicket = &v
		}
		if wallMS.Valid {
			v := wallMS.Int64
			order.MT5WallTimeMS = &v
		}
		if exactLots.Valid && request.TradesOnly {
			v, err := decimal.NewFromString(exactLots.String)
			if err != nil {
				return err
			}
			order.ExactLots = &v
		}
		if manualCat.Valid {
			v := manualCat.String
			order.ManualCategory = &v
		}
		if manualBased.Valid {
			v := manualBased.Int64
			order.ManualBasedRevision = &v
		}
		if manualRev.Valid {
			v := manualRev.Int64
			order.ManualRevision = &v
		}
		if order.AutomaticRuleVersion != FundingRuleVersion &&
			(order.ManualCategory == nil || order.ManualBasedRevision == nil || *order.ManualBasedRevision != order.Revision) {
			if commStr != "" && commStr != "0" {
				if order.Commission, err = decimal.NewFromString(commStr); err != nil {
					return err
				}
			}
			if swapStr != "" && swapStr != "0" {
				if order.Swap, err = decimal.NewFromString(swapStr); err != nil {
					return err
				}
			}
			if taxStr != "" && taxStr != "0" {
				if order.Taxes, err = decimal.NewFromString(taxStr); err != nil {
					return err
				}
			}
			if feeStr.Valid {
				v, err := decimal.NewFromString(feeStr.String)
				if err != nil {
					return err
				}
				order.Fee = &v
			}
		}

		category, classification := classificationKey(order)
		source.writeOrderHash(order.Ticket, order.Revision, order.SourceHash, category, classification)
		instant, ok := historyOrderUTC(order.HistoryOrder, source.entries)
		if !ok {
			source.unresolvedWalls = append(source.unresolvedWalls, order.EventTimeWall)
			continue
		}
		if instant < from || instant >= to {
			continue
		}
		if order.UnitRevision != source.account.UnitRevision || source.account.Currency == nil || order.NativeCurrency != *source.account.Currency {
			source.input.ScopedReasons = append(source.input.ScopedReasons, analytics.ScopedReason{FromMS: instant, ToMS: instant + 1, Reason: "unit_changed"})
			continue
		}
		amount := order.NetProfit
		if request.Unit == "USD" {
			if source.account.USDScale == nil {
				continue
			}
			amount = amount.Mul(*source.account.USDScale)
		}
		kind, key := "trade", ""
		if order.Command <= 1 && !order.ClosingTrade() {
			kind = "trade_booking"
		}
		if order.Command == 7 {
			kind = "credit"
		}
		if order.Command == 6 {
			kind, key = category, classification
			if kind == "" {
				kind = "unclassified"
			}
			if (kind == "unclassified" || kind == "adjustment") && instant >= source.input.FromMS {
				source.input.Unclassified++
			}
		}
		source.writeEffectiveHash(order.Ticket, instant, kind, key)
		event := analytics.Event{TimeMS: instant, AccountID: source.account.ID,
			Ticket: order.Ticket, Revision: order.Revision, Kind: kind, Amount: amount, Symbol: order.Symbol,
			Classification: key, SourceRunID: order.SourceRunID}
		if request.TradesOnly && event.Trading() {
			event.Order = analyticsTradeDetails(order.HistoryOrder)
		}
		source.input.Events = append(source.input.Events, event)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Slice(source.input.Events, func(i, j int) bool {
		a, b := source.input.Events[i], source.input.Events[j]
		if a.TimeMS != b.TimeMS {
			return a.TimeMS < b.TimeMS
		}
		return a.Ticket < b.Ticket
	})
	return nil
}

func (source *analyticsSource) writeSampleHash(row storage.Snapshot, cadence int) {
	buf := appendSampleHashLine(source.hashBuf[:0], row, cadence)
	source.hash.Write(buf)
	source.hashBuf = buf
}

func (source *analyticsSource) writeSampleDayHash(day int64, rawCount int, digest string) {
	buf := source.hashBuf[:0]
	buf = append(buf, "sample-day:"...)
	buf = strconv.AppendInt(buf, day, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(rawCount), 10)
	buf = append(buf, ':')
	buf = append(buf, digest...)
	buf = append(buf, '|')
	source.hash.Write(buf)
	source.hashBuf = buf
}

func (s *Service) analyticsSamples(ctx context.Context, tx *gorm.DB, source *analyticsSource, from, to int64, unit string, nowMS, maxRowID int64) error {
	input := &source.input
	input.FromMS, input.ToMS = from, to
	input.Unclassified = 0
	for _, event := range input.Events {
		if event.TimeMS >= from && event.TimeMS < to && (event.Kind == "unclassified" || event.Kind == "adjustment") {
			input.Unclassified++
		}
	}
	count := max(0, int((to-from)/analytics.Minute)+1)
	input.Samples, input.Coverage = make([]analytics.Sample, count), make([]bool, max(0, count-1))
	index := 0
	var (
		previous *storage.Snapshot
		prevSnap storage.Snapshot
	)
	prevVal := source.prepareValuation(nil, unit)
	hasEvents := len(input.Events) > 0
	fill := func(until int64) {
		for index < count && from+int64(index)*analytics.Minute < until {
			at := from + int64(index)*analytics.Minute
			prevVal.fillInto(&input.Samples[index], at)
			if index < len(input.Coverage) {
				input.Coverage[index] = source.covered(at, at+analytics.Minute)
			}
			index++
		}
	}
	padding := max((marketrest.Interval+marketrest.Grace).Milliseconds(), 300_000+analytics.MaxAge)
	snapFrom := max(0, from-padding)
	snapTo := min(to+padding+1, nowMS+1)
	closedCutoffMS := nowMS - padding
	err := s.visitAnalyticsSnapshotsCached(ctx, tx, source.account.ID, snapFrom, snapTo, closedCutoffMS, maxRowID,
		func(row *storage.Snapshot) error {
			fill(row.ObservedToMS)
			if previous != nil && restPairPossible(*previous, *row) {
				valid, err := analyticsRestBridge(ctx, tx, source, *previous, *row, unit)
				if err != nil {
					return err
				}
				if valid {
					baseRest := prevVal.sampleAt(previous.ObservedToMS)
					baseRest.RestCarried = true
					start := max(0, int((previous.ObservedToMS-from+analytics.Minute-1)/analytics.Minute))
					for i := start; i < index; i++ {
						if input.Samples[i].Reason != "missing_samples" {
							continue
						}
						p := baseRest
						p.TimeMS = from + int64(i)*analytics.Minute
						input.Samples[i] = p
					}
				}
			}
			// Retain the original earlier valuation whenever it is unambiguous.
			// Otherwise try the first later snapshot whose ledger state belongs
			// to this same boundary, with independently complete bridge evidence.
			if hasEvents {
				first := max(0, int((row.ObservedToMS-analytics.MaxAge-from+analytics.Minute-1)/analytics.Minute))
				for i := first; i < index; i++ {
					if analytics.SampleReason(input.Samples[i], input.Events) != "boundary_event" {
						continue
					}
					candidate := source.valuation(row, input.Samples[i].TimeMS, unit)
					if source.laterValuationUsable(candidate) {
						input.Samples[i] = candidate
					}
				}
			}
			input.RawSamples++
			prevSnap = *row
			previous = &prevSnap
			prevVal = source.prepareValuation(previous, unit)
			return nil
		},
		func(row *storage.Snapshot) {
			cadence := -1
			if row.CollectionIntervalSeconds != nil {
				cadence = *row.CollectionIntervalSeconds
			}
			source.writeSampleHash(*row, cadence)
		},
		func(day int64, rawCount int, digest string) {
			source.writeSampleDayHash(day, rawCount, digest)
		},
	)
	if err != nil {
		return err
	}
	fill(to + 1)
	// SQL padding is not part of the requested trading interval. Include the
	// first valuation's uncertainty window when checking failed inversions.
	input.UnresolvedTimes = 0
	input.UnresolvedTimesByDay = map[string]int{}
	if len(source.unresolvedWalls) > 0 {
		uncertainFrom := from
		if len(input.Samples) > 0 && input.Samples[0].Reason == "" {
			uncertainFrom = min(from, input.Samples[0].ObservedFromMS-999)
		}
		ranges := eventWallRanges(source.entries, uncertainFrom, to+1)
		for _, wall := range source.unresolvedWalls {
			if wallCouldAffect(wall, ranges) {
				input.UnresolvedTimes++
			}
		}
		for _, day := range analytics.CalendarDays(from, to) {
			if err := ctx.Err(); err != nil {
				return err
			}
			start := day.FromMS
			idx := int((start - from) / analytics.Minute)
			if idx < len(input.Samples) && input.Samples[idx].Reason == "" {
				start = min(start, input.Samples[idx].ObservedFromMS-999)
			}
			windows := eventWallRanges(source.entries, start, day.ToMS+1)
			for _, wall := range source.unresolvedWalls {
				if wallCouldAffect(wall, windows) {
					input.UnresolvedTimesByDay[day.Date]++
				}
			}
		}
	} else if err := ctx.Err(); err != nil {
		return err
	}
	input.Fingerprint = hex.EncodeToString(source.hash.Sum(nil))
	return nil
}

func analyticsRevision(tx *gorm.DB) (int64, error) {
	var revision int64
	err := tx.Table("analytics_revision").Where("id=1").Pluck("revision", &revision).Error
	return revision, err
}
