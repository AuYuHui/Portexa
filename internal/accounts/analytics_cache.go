package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/marketrest"
	"portexa/internal/storage"
)

const (
	analyticsCacheMaxEntries   = 64
	analyticsDayMS             = int64(24 * 60 * 60 * 1000)
	analyticsDayCacheMaxBlocks = 1024
	analyticsDayCacheMaxBytes  = 128 << 20 // 128 MiB strict ceiling (fits multi-account 90D without thrashing)
	analyticsSmallRowSpanCount = int64(20_000)
)

// AnalyticsCacheSnapshotStats exposes read-only counters for observability and testing.
type AnalyticsCacheSnapshotStats struct {
	ResultHits     int64
	ResultMisses   int64
	FlightCoalesce int64
	Computes       int64
	DayBlockHits   int64
	DayBlockMisses int64
}

var (
	statResultHits     atomic.Int64
	statResultMisses   atomic.Int64
	statFlightCoalesce atomic.Int64
	statComputes       atomic.Int64
	statDayBlockHits   atomic.Int64
	statDayBlockMisses atomic.Int64
)

// AnalyticsCacheStats returns cumulative process-level analytics cache counters.
func AnalyticsCacheStats() AnalyticsCacheSnapshotStats {
	return AnalyticsCacheSnapshotStats{
		ResultHits:     statResultHits.Load(),
		ResultMisses:   statResultMisses.Load(),
		FlightCoalesce: statFlightCoalesce.Load(),
		Computes:       statComputes.Load(),
		DayBlockHits:   statDayBlockHits.Load(),
		DayBlockMisses: statDayBlockMisses.Load(),
	}
}

// ResetAnalyticsCaches clears in-memory analytics result and day-snapshot caches.
func ResetAnalyticsCaches() {
	analyticsResultCache.reset()
	analyticsDayCache.reset()
}

type analyticsCacheKey struct {
	store         *storage.Store
	revision      int64
	fromMS        int64
	toMS          int64
	accountID     string
	unit          string
	tradesOnly    bool
	nearNowBucket int64
}

type analyticsCacheEntry struct {
	key            analyticsCacheKey
	snapshotTag    string
	globalMaxRowID atomic.Int64
	report         AnalyticsReport
	cutoff         int64
	freshnessMS    int64
	checkedMinute  int64
	restAccounts   []storage.Account
	lastUsed       int64
}

type analyticsLRUCache struct {
	mu      sync.Mutex
	entries map[analyticsCacheKey]*analyticsCacheEntry
	clock   atomic.Int64
}

var analyticsResultCache = &analyticsLRUCache{
	entries: make(map[analyticsCacheKey]*analyticsCacheEntry, analyticsCacheMaxEntries),
}

func (c *analyticsLRUCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *analyticsLRUCache) get(key analyticsCacheKey) (*analyticsCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok {
		entry.lastUsed = c.clock.Add(1)
	}
	return entry, ok
}

func (c *analyticsLRUCache) put(entry *analyticsCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Evict obsolete revisions for the same store immediately to prevent memory bloat.
	for k := range c.entries {
		if k.store == entry.key.store && k.revision < entry.key.revision {
			delete(c.entries, k)
		}
	}
	entry.lastUsed = c.clock.Add(1)
	if _, exists := c.entries[entry.key]; !exists && len(c.entries) >= analyticsCacheMaxEntries {
		var oldestKey analyticsCacheKey
		var oldestTick int64
		first := true
		for k, v := range c.entries {
			if first || v.lastUsed < oldestTick {
				first = false
				oldestKey = k
				oldestTick = v.lastUsed
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[entry.key] = entry
}

type analyticsFlightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	entry   *analyticsCacheEntry
	err     error
}

type analyticsFlightGroup struct {
	mu    sync.Mutex
	calls map[analyticsCacheKey]*analyticsFlightCall
}

var analyticsFlight = &analyticsFlightGroup{
	calls: make(map[analyticsCacheKey]*analyticsFlightCall),
}

func (g *analyticsFlightGroup) do(ctx context.Context, key analyticsCacheKey, fn func(context.Context) (*analyticsCacheEntry, error)) (*analyticsCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if call, ok := g.calls[key]; ok {
		call.waiters++
		statFlightCoalesce.Add(1)
		g.mu.Unlock()
		return g.await(ctx, call)
	}
	workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &analyticsFlightCall{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.calls[key] = call
	g.mu.Unlock()

	go func() {
		defer cancel()
		entry, err := fn(workCtx)
		call.entry, call.err = entry, err
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(call.done)
	}()

	return g.await(ctx, call)
}

func (g *analyticsFlightGroup) await(ctx context.Context, call *analyticsFlightCall) (*analyticsCacheEntry, error) {
	select {
	case <-call.done:
		return call.entry, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters <= 0 {
			call.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

func analyticsMaxSnapshotRowID(ctx context.Context, tx *gorm.DB) (int64, error) {
	var maxRowID int64
	if err := tx.WithContext(ctx).Raw(`SELECT COALESCE(MAX(rowid), 0) FROM account_snapshots`).Scan(&maxRowID).Error; err != nil {
		return 0, err
	}
	return maxRowID, nil
}

func analyticsHasNewSnapshotInRange(ctx context.Context, tx *gorm.DB, afterRowID, snapFrom, snapLimit int64, accountID string) (bool, error) {
	var found int
	var err error
	if accountID != "" {
		err = tx.WithContext(ctx).Raw(
			`SELECT 1 FROM account_snapshots WHERE rowid>? AND account_id=? AND observed_to_ms>=? AND observed_to_ms<=? LIMIT 1`,
			afterRowID, accountID, snapFrom, snapLimit,
		).Scan(&found).Error
	} else {
		err = tx.WithContext(ctx).Raw(
			`SELECT 1 FROM account_snapshots WHERE rowid>? AND observed_to_ms>=? AND observed_to_ms<=? LIMIT 1`,
			afterRowID, snapFrom, snapLimit,
		).Scan(&found).Error
	}
	if err != nil {
		return false, err
	}
	return found == 1, nil
}

// analyticsSnapshotTagForAccounts builds an O(log N) per-account snapshot boundary
// fingerprint (first/last observed_to_ms, id, rowid, plus exact count for small ranges)
// together with the table's global MAX(rowid) for O(1) incremental insert detection.
func analyticsSnapshotTagForAccounts(ctx context.Context, tx *gorm.DB, list []storage.Account, input AnalyticsRequest, nowMS int64) (string, int64, error) {
	maxRowID, err := analyticsMaxSnapshotRowID(ctx, tx)
	if err != nil {
		return "", 0, err
	}
	if len(list) == 0 {
		return "", maxRowID, nil
	}
	padding := (marketrest.Interval + marketrest.Grace).Milliseconds()
	snapFrom := max(0, input.FromMS-padding)
	snapLimit := min(input.ToMS+padding, nowMS)
	var b strings.Builder
	b.Grow(len(list) * 96)
	for _, acc := range list {
		var lastRow struct {
			MS    int64
			ID    string
			RowID int64
		}
		if err := tx.WithContext(ctx).Raw(`
			SELECT observed_to_ms AS ms, id, rowid AS row_id
			FROM account_snapshots
			WHERE account_id=? AND observed_to_ms>=? AND observed_to_ms<=?
			ORDER BY observed_to_ms DESC, id ASC LIMIT 1`,
			acc.ID, snapFrom, snapLimit).Scan(&lastRow).Error; err != nil {
			return "", 0, err
		}
		var firstRow struct {
			MS    int64
			ID    string
			RowID int64
		}
		var smallCount int64 = -1
		if lastRow.ID != "" {
			if err := tx.WithContext(ctx).Raw(`
				SELECT observed_to_ms AS ms, id, rowid AS row_id
				FROM account_snapshots
				WHERE account_id=? AND observed_to_ms>=? AND observed_to_ms<=?
				ORDER BY observed_to_ms ASC, id DESC LIMIT 1`,
				acc.ID, snapFrom, snapLimit).Scan(&firstRow).Error; err != nil {
				return "", 0, err
			}
			span := lastRow.RowID - firstRow.RowID
			if span < 0 {
				span = -span
			}
			if span <= analyticsSmallRowSpanCount {
				if err := tx.WithContext(ctx).Raw(`
					SELECT COUNT(*) FROM account_snapshots
					WHERE account_id=? AND observed_to_ms>=? AND observed_to_ms<=?`,
					acc.ID, snapFrom, snapLimit).Scan(&smallCount).Error; err != nil {
					return "", 0, err
				}
			}
		}
		b.WriteString(acc.ID)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(acc.RestBlockedUntilMS, 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(firstRow.MS, 10))
		b.WriteByte(':')
		b.WriteString(firstRow.ID)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(lastRow.MS, 10))
		b.WriteByte(':')
		b.WriteString(lastRow.ID)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(smallCount, 10))
		b.WriteByte('|')
	}
	return b.String(), maxRowID, nil
}

// --- Immutable Historical Day-Snapshot Block Cache ---

type analyticsDayKey struct {
	store     *storage.Store
	accountID string
	day       int64 // UTC day index: floor(observed_to_ms / 86_400_000)
}

type analyticsDayBlock struct {
	key              analyticsDayKey
	snaps            []storage.Snapshot
	dayDigest        string // hex SHA256 of all raw snapshot hash lines in this UTC day
	rawCount         int
	firstMS, lastMS  int64
	firstID, lastID  string
	verifiedMaxRowID atomic.Int64
	approxBytes      int64
	lastUsed         int64
}

type analyticsDaySnapshotCache struct {
	mu         sync.Mutex
	blocks     map[analyticsDayKey]*analyticsDayBlock
	totalBytes int64
	clock      atomic.Int64
}

var analyticsDayCache = &analyticsDaySnapshotCache{
	blocks: make(map[analyticsDayKey]*analyticsDayBlock, 256),
}

func (c *analyticsDaySnapshotCache) reset() {
	c.mu.Lock()
	clear(c.blocks)
	c.totalBytes = 0
	c.mu.Unlock()
}

func (c *analyticsDaySnapshotCache) get(key analyticsDayKey) (*analyticsDayBlock, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	blk, ok := c.blocks[key]
	if ok {
		blk.lastUsed = c.clock.Add(1)
	}
	return blk, ok
}

func (c *analyticsDaySnapshotCache) put(blk *analyticsDayBlock) {
	if blk.approxBytes > analyticsDayCacheMaxBytes/2 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, exists := c.blocks[blk.key]; exists {
		c.totalBytes -= old.approxBytes
		delete(c.blocks, blk.key)
	}
	blk.lastUsed = c.clock.Add(1)
	for len(c.blocks) >= analyticsDayCacheMaxBlocks || c.totalBytes+blk.approxBytes > analyticsDayCacheMaxBytes {
		if len(c.blocks) == 0 {
			break
		}
		var oldestKey analyticsDayKey
		var oldestTick int64
		first := true
		for k, v := range c.blocks {
			if first || v.lastUsed < oldestTick {
				first = false
				oldestKey = k
				oldestTick = v.lastUsed
			}
		}
		c.totalBytes -= c.blocks[oldestKey].approxBytes
		delete(c.blocks, oldestKey)
	}
	c.blocks[blk.key] = blk
	c.totalBytes += blk.approxBytes
}

func (c *analyticsDaySnapshotCache) invalidate(key analyticsDayKey) {
	c.mu.Lock()
	if old, ok := c.blocks[key]; ok {
		c.totalBytes -= old.approxBytes
		delete(c.blocks, key)
	}
	c.mu.Unlock()
}

// Fast decimal parsing and zero-allocation normalized formatting for snapshot hot loops.

var (
	analyticsDecimalOne     = decimal.NewFromInt(1)
	analyticsDecimalCent    = decimal.New(1, -2)
	analyticsCommonCadences = map[int]*int{}
)

func init() {
	for _, sec := range []int{1, 5, 10, 15, 30, 60, 120, 180, 300, 600, 900, 1800, 3600} {
		v := sec
		analyticsCommonCadences[sec] = &v
	}
}

func parseFastDecimal(s string) (decimal.Decimal, error) {
	n := len(s)
	if n == 0 {
		return decimal.NewFromString(s)
	}
	if n == 1 && s[0] == '0' {
		return decimal.Zero, nil
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
	} else if s[0] == '+' {
		i = 1
	}
	if i >= n {
		return decimal.NewFromString(s)
	}
	var mantissa int64
	digits := 0
	frac := int32(0)
	seenDot := false
	for ; i < n; i++ {
		ch := s[i]
		if ch >= '0' && ch <= '9' {
			if digits >= 18 {
				return decimal.NewFromString(s)
			}
			d := int64(ch - '0')
			if mantissa != 0 || d != 0 {
				mantissa = mantissa*10 + d
				digits++
			}
			if seenDot {
				frac++
			}
		} else if ch == '.' && !seenDot {
			seenDot = true
		} else {
			return decimal.NewFromString(s)
		}
	}
	if mantissa == 0 {
		return decimal.Zero, nil
	}
	if neg {
		mantissa = -mantissa
	}
	return decimal.New(mantissa, -frac), nil
}

// appendNormalizedDecimal appends the exact same representation as decimal.Decimal.String()
// into dst with zero heap allocations for standard int64-range decimals.
func appendNormalizedDecimal(dst []byte, d decimal.Decimal) []byte {
	if d.IsZero() {
		return append(dst, '0')
	}
	coeff := d.Coefficient()
	if !coeff.IsInt64() {
		return append(dst, d.String()...)
	}
	exp := d.Exponent()
	v := coeff.Int64()
	if exp == 0 {
		return strconv.AppendInt(dst, v, 10)
	}
	if v == -1<<63 {
		return append(dst, d.String()...)
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var tmp [32]byte
	digits := strconv.AppendInt(tmp[:0], v, 10)
	if exp > 0 {
		if neg {
			dst = append(dst, '-')
		}
		dst = append(dst, digits...)
		for k := int32(0); k < exp; k++ {
			dst = append(dst, '0')
		}
		return dst
	}
	// exp < 0: strip trailing zeros after decimal point to match shopspring/decimal String().
	scale := int(-exp)
	trim := len(digits)
	for trim > 0 && scale > 0 && digits[trim-1] == '0' {
		trim--
		scale--
	}
	digits = digits[:trim]
	if neg {
		dst = append(dst, '-')
	}
	if scale == 0 {
		return append(dst, digits...)
	}
	if len(digits) <= scale {
		dst = append(dst, '0', '.')
		for k := 0; k < scale-len(digits); k++ {
			dst = append(dst, '0')
		}
		return append(dst, digits...)
	}
	split := len(digits) - scale
	dst = append(dst, digits[:split]...)
	dst = append(dst, '.')
	return append(dst, digits[split:]...)
}

func appendSampleHashLine(buf []byte, row storage.Snapshot, cadence int) []byte {
	buf = append(buf, "sample:"...)
	buf = append(buf, row.ID...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, row.ObservedFromMS, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, row.ObservedToMS, 10)
	buf = append(buf, ':')
	buf = appendNormalizedDecimal(buf, row.Balance)
	buf = append(buf, ':')
	buf = appendNormalizedDecimal(buf, row.Credit)
	buf = append(buf, ':')
	buf = appendNormalizedDecimal(buf, row.Equity)
	buf = append(buf, ':')
	buf = appendNormalizedDecimal(buf, row.FloatingNetProfit)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, row.UnitRevision, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, row.RestPolicyRevision, 10)
	buf = append(buf, ':')
	buf = strconv.AppendBool(buf, row.RestVerified)
	buf = append(buf, ':')
	buf = append(buf, row.StateFingerprint...)
	buf = append(buf, ':')
	buf = append(buf, row.RestWindowID...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(cadence), 10)
	buf = append(buf, '|')
	return buf
}

// scanAnalyticsSnapshotRange streams snapshots in [fromMS, toMS) using the exact reverse
// order of snapshots_account_time(account_id, observed_to_ms DESC, id ASC) so SQLite performs
// a pure index scan with zero temp B-tree sorting. Rare equal-millisecond ties are reversed
// locally in memory to preserve canonical (observed_to_ms ASC, id ASC) order.
func scanAnalyticsSnapshotRange(
	ctx context.Context,
	tx *gorm.DB,
	accountID string,
	fromMS, toMS int64,
	scaleCache map[string]*decimal.Decimal,
	currencyCache map[string]string,
	visit func(storage.Snapshot) error,
) error {
	rows, err := tx.WithContext(ctx).Model(&storage.Snapshot{}).Select(trendColumns).
		Where("account_id=? AND observed_to_ms>=? AND observed_to_ms<?", accountID, fromMS, toMS).
		Order("observed_to_ms ASC, id DESC").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	var (
		hasPending bool
		pending    storage.Snapshot
		ties       []storage.Snapshot
		rowCount   int
	)
	flushPending := func() error {
		if !hasPending {
			return nil
		}
		if len(ties) == 0 {
			hasPending = false
			return visit(pending)
		}
		// ties holds rows with the same observed_to_ms in id DESC order (oldest first = pending, then ties...).
		for k := len(ties) - 1; k >= 0; k-- {
			if err := visit(ties[k]); err != nil {
				return err
			}
		}
		ties = ties[:0]
		hasPending = false
		return visit(pending)
	}

	for rows.Next() {
		rowCount++
		if rowCount&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var sample storage.Snapshot
		var scale sql.NullString
		var cadence sql.NullInt64
		var balStr, credStr, eqStr, fltStr string
		sample.AccountID = accountID
		if err := rows.Scan(
			&sample.ID, &sample.ObservedFromMS, &sample.ObservedToMS, &sample.NativeCurrency, &scale,
			&sample.UnitRevision, &balStr, &credStr, &eqStr, &fltStr,
			&cadence, &sample.RestPolicyRevision, &sample.RestVerified, &sample.StateFingerprint, &sample.RestWindowID,
		); err != nil {
			return err
		}
		if interned, ok := currencyCache[sample.NativeCurrency]; ok {
			sample.NativeCurrency = interned
		} else {
			currencyCache[sample.NativeCurrency] = sample.NativeCurrency
		}
		if sample.Balance, err = parseFastDecimal(balStr); err != nil {
			return err
		}
		if sample.Credit, err = parseFastDecimal(credStr); err != nil {
			return err
		}
		if sample.Equity, err = parseFastDecimal(eqStr); err != nil {
			return err
		}
		if sample.FloatingNetProfit, err = parseFastDecimal(fltStr); err != nil {
			return err
		}
		if scale.Valid {
			if ptr, ok := scaleCache[scale.String]; ok {
				sample.USDScale = ptr
			} else {
				var ptr *decimal.Decimal
				switch scale.String {
				case "1":
					v := analyticsDecimalOne
					ptr = &v
				case "0.01":
					v := analyticsDecimalCent
					ptr = &v
				default:
					v, err := parseFastDecimal(scale.String)
					if err != nil {
						return err
					}
					ptr = &v
				}
				scaleCache[scale.String] = ptr
				sample.USDScale = ptr
			}
		}
		if cadence.Valid {
			sec := int(cadence.Int64)
			if ptr, ok := analyticsCommonCadences[sec]; ok {
				sample.CollectionIntervalSeconds = ptr
			} else {
				sample.CollectionIntervalSeconds = &sec
			}
		}

		if !hasPending {
			pending = sample
			hasPending = true
			continue
		}
		if sample.ObservedToMS == pending.ObservedToMS {
			ties = append(ties, sample)
			continue
		}
		if err := flushPending(); err != nil {
			return err
		}
		pending = sample
		hasPending = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flushPending()
}

func analyticsSnapshotExists(ctx context.Context, tx *gorm.DB, accountID string, observedToMS int64, id string) (bool, error) {
	var found int
	if err := tx.WithContext(ctx).Raw(
		`SELECT 1 FROM account_snapshots WHERE account_id=? AND observed_to_ms=? AND id=? LIMIT 1`,
		accountID, observedToMS, id,
	).Scan(&found).Error; err != nil {
		return false, err
	}
	return found == 1, nil
}

// visitAnalyticsSnapshotsCached streams snapshots in [snapFrom, snapTo) in ascending
// (observed_to_ms, id) order, reusing immutable closed UTC day blocks from LRU cache
// and coalescing uncached contiguous days into minimal range scans.
// For every UTC day fully contained within [snapFrom, snapTo), onFullDayDigest is invoked
// deterministically regardless of cache hit/miss or nowMS; partial edge days invoke onPartialHash.
func (s *Service) visitAnalyticsSnapshotsCached(
	ctx context.Context,
	tx *gorm.DB,
	accountID string,
	snapFrom, snapTo, closedCutoffMS, maxRowID int64,
	onRow func(*storage.Snapshot) error,
	onPartialHash func(*storage.Snapshot),
	onFullDayDigest func(day int64, rawCount int, digest string),
) error {
	if snapTo <= snapFrom {
		return nil
	}
	firstDay := snapFrom / analyticsDayMS
	lastDay := (snapTo - 1) / analyticsDayMS
	numDays := int(lastDay - firstDay + 1)

	type dayPlan struct {
		day       int64
		startMS   int64
		endMS     int64
		fullDay   bool
		closedDay bool
		cached    *analyticsDayBlock
	}
	plans := make([]dayPlan, numDays)
	minVerified := maxRowID
	minHitStart, maxHitEnd := int64(0), int64(0)
	firstNonEmptyIdx := -1
	hasHits := false

	for i := 0; i < numDays; i++ {
		d := firstDay + int64(i)
		ds := d * analyticsDayMS
		de := ds + analyticsDayMS
		full := ds >= snapFrom && de <= snapTo
		closed := de <= closedCutoffMS
		p := dayPlan{day: d, startMS: ds, endMS: de, fullDay: full, closedDay: closed}
		if closed {
			if blk, ok := analyticsDayCache.get(analyticsDayKey{store: s.Store, accountID: accountID, day: d}); ok {
				p.cached = blk
				hasHits = true
				v := blk.verifiedMaxRowID.Load()
				if v < minVerified {
					minVerified = v
				}
				if minHitStart == 0 || ds < minHitStart {
					minHitStart = ds
				}
				if de > maxHitEnd {
					maxHitEnd = de
				}
				if firstNonEmptyIdx < 0 && blk.rawCount > 0 {
					firstNonEmptyIdx = i
				}
			}
		}
		plans[i] = p
	}

	// Validate cached day blocks with O(1) incremental rowid check and O(log N) retention check.
	if hasHits {
		invalidateStale := false
		if maxRowID > minVerified {
			hasNew, err := analyticsHasNewSnapshotInRange(ctx, tx, minVerified, minHitStart, maxHitEnd-1, accountID)
			if err != nil {
				return err
			}
			if hasNew {
				invalidateStale = true
			}
		}
		if !invalidateStale && firstNonEmptyIdx >= 0 {
			blk := plans[firstNonEmptyIdx].cached
			exists, err := analyticsSnapshotExists(ctx, tx, accountID, blk.firstMS, blk.firstID)
			if err != nil {
				return err
			}
			if !exists {
				invalidateStale = true
			}
		}
		if invalidateStale {
			for i := range plans {
				if plans[i].cached != nil {
					analyticsDayCache.invalidate(plans[i].cached.key)
					plans[i].cached = nil
				}
			}
		} else {
			for i := range plans {
				if plans[i].cached != nil {
					plans[i].cached.verifiedMaxRowID.Store(maxRowID)
				}
			}
		}
	}

	scaleCache := make(map[string]*decimal.Decimal, 4)
	currencyCache := make(map[string]string, 4)

	for i := 0; i < numDays; {
		if plans[i].cached != nil {
			blk := plans[i].cached
			statDayBlockHits.Add(1)
			if plans[i].fullDay {
				for idx := range blk.snaps {
					if err := onRow(&blk.snaps[idx]); err != nil {
						return err
					}
				}
				onFullDayDigest(plans[i].day, blk.rawCount, blk.dayDigest)
			} else {
				for idx := range blk.snaps {
					snap := &blk.snaps[idx]
					if snap.ObservedToMS < snapFrom || snap.ObservedToMS >= snapTo {
						continue
					}
					if err := onRow(snap); err != nil {
						return err
					}
					onPartialHash(snap)
				}
			}
			i++
			continue
		}

		// Coalesce contiguous uncached days into a single ordered SQL scan.
		j := i
		for j < numDays && plans[j].cached == nil {
			j++
		}
		// If the first or last uncached day is closed & partial, widen scan only for closed full days.
		// To keep SQL bounded and exact, scan [rangeFrom, rangeTo).
		rangeFrom := max(snapFrom, plans[i].startMS)
		rangeTo := min(snapTo, plans[j-1].endMS)

		curDayIdx := i
		var daySnaps []storage.Snapshot
		dayHasher := sha256.New()
		hashBuf := make([]byte, 0, 256)
		dayRawCount := 0

		flushDay := func(idx int) {
			p := plans[idx]
			if p.fullDay {
				digest := hex.EncodeToString(dayHasher.Sum(nil))
				onFullDayDigest(p.day, dayRawCount, digest)
				if p.closedDay {
					statDayBlockMisses.Add(1)
					var bytesEst int64 = 256
					for k := range daySnaps {
						bytesEst += 224 + int64(len(daySnaps[k].ID)+len(daySnaps[k].StateFingerprint)+len(daySnaps[k].RestWindowID))
					}
					blk := &analyticsDayBlock{
						key:         analyticsDayKey{store: s.Store, accountID: accountID, day: p.day},
						snaps:       daySnaps,
						dayDigest:   digest,
						rawCount:    dayRawCount,
						approxBytes: bytesEst,
					}
					if len(daySnaps) > 0 {
						blk.firstMS, blk.firstID = daySnaps[0].ObservedToMS, daySnaps[0].ID
						last := daySnaps[len(daySnaps)-1]
						blk.lastMS, blk.lastID = last.ObservedToMS, last.ID
					}
					blk.verifiedMaxRowID.Store(maxRowID)
					analyticsDayCache.put(blk)
				}
			}
			daySnaps = nil
			dayHasher.Reset()
			dayRawCount = 0
		}

		err := scanAnalyticsSnapshotRange(ctx, tx, accountID, rangeFrom, rangeTo, scaleCache, currencyCache, func(snap storage.Snapshot) error {
			snapDay := snap.ObservedToMS / analyticsDayMS
			for curDayIdx < j && plans[curDayIdx].day < snapDay {
				flushDay(curDayIdx)
				curDayIdx++
			}
			if curDayIdx >= j {
				return nil
			}
			if err := onRow(&snap); err != nil {
				return err
			}
			p := plans[curDayIdx]
			if p.fullDay {
				cadence := -1
				if snap.CollectionIntervalSeconds != nil {
					cadence = *snap.CollectionIntervalSeconds
				}
				hashBuf = appendSampleHashLine(hashBuf[:0], snap, cadence)
				dayHasher.Write(hashBuf)
				dayRawCount++
				if p.closedDay {
					daySnaps = append(daySnaps, snap)
				}
			} else {
				onPartialHash(&snap)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for curDayIdx < j {
			flushDay(curDayIdx)
			curDayIdx++
		}
		i = j
	}
	return nil
}
