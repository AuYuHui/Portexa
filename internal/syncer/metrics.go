package syncer

import (
	"context"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"
)

const (
	metricsSummaryInterval = 60 * time.Second
	maxLatencySamples      = 2048
)

// collectorMetrics aggregates sanitized counters and latency percentiles for
// periodic collector_metrics_summary emission without per-tick log storms.
type collectorMetrics struct {
	mu                 sync.Mutex
	successCount       int64
	failureCount       int64
	liveTicks          int64
	livePersisted      int64
	liveCoalesced      int64
	hedgedWins         int64
	cacheHits          int64
	cacheMisses        int64
	streamTicks        int64
	streamTradeUpdates int64
	streamDisconnects  int64
	netErrClasses      map[string]int64
	latenciesMS        []int64
	lastSaturatedLogAt map[string]time.Time
	lastDeferredLogAt  map[string]time.Time
}

func newCollectorMetrics() *collectorMetrics {
	return &collectorMetrics{
		netErrClasses:      make(map[string]int64),
		latenciesMS:        make([]int64, 0, 128),
		lastSaturatedLogAt: make(map[string]time.Time),
		lastDeferredLogAt:  make(map[string]time.Time),
	}
}

func (m *collectorMetrics) recordOutcome(success bool, duration time.Duration, live bool, persisted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if success {
		m.successCount++
	} else {
		m.failureCount++
	}
	if live {
		m.liveTicks++
		if success {
			if persisted {
				m.livePersisted++
			} else {
				m.liveCoalesced++
			}
		}
	}
	ms := duration.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	if len(m.latenciesMS) < maxLatencySamples {
		m.latenciesMS = append(m.latenciesMS, ms)
	}
}

func (m *collectorMetrics) recordHedgedWin() {
	m.mu.Lock()
	m.hedgedWins++
	m.mu.Unlock()
}

func (m *collectorMetrics) recordCacheHit(hit bool) {
	m.mu.Lock()
	if hit {
		m.cacheHits++
	} else {
		m.cacheMisses++
	}
	m.mu.Unlock()
}

func (m *collectorMetrics) recordNetErr(class string) {
	if class == "" {
		return
	}
	m.mu.Lock()
	m.netErrClasses[class]++
	m.mu.Unlock()
}

func (m *collectorMetrics) recordStreamTicks(n int64) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	m.streamTicks += n
	m.mu.Unlock()
}

func (m *collectorMetrics) recordStreamTradeUpdates(n int64) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	m.streamTradeUpdates += n
	m.mu.Unlock()
}

func (m *collectorMetrics) recordStreamDisconnect() {
	m.mu.Lock()
	m.streamDisconnects++
	m.mu.Unlock()
}

func (m *collectorMetrics) allowRateLimited(store map[string]time.Time, key string, now time.Time, minGap time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := store[key]; ok && now.Sub(last) < minGap {
		return false
	}
	store[key] = now
	return true
}

func (m *collectorMetrics) allowSaturatedLog(channel string, now time.Time) bool {
	return m.allowRateLimited(m.lastSaturatedLogAt, channel, now, 10*time.Second)
}

func (m *collectorMetrics) allowDeferredLog(accountID string, now time.Time) bool {
	return m.allowRateLimited(m.lastDeferredLogAt, accountID, now, 15*time.Second)
}

type metricsSnapshot struct {
	SuccessCount  int64
	FailureCount  int64
	LiveTicks     int64
	LivePersisted int64
	LiveCoalesced int64
	HedgedWins    int64
	CacheHits          int64
	CacheMisses        int64
	StreamTicks        int64
	StreamTradeUpdates int64
	StreamDisconnects  int64
	NetErrClasses      map[string]int64
	P50MS         int64
	P95MS         int64
}

func (m *collectorMetrics) drain() metricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	var netClasses map[string]int64
	if len(m.netErrClasses) > 0 {
		netClasses = make(map[string]int64, len(m.netErrClasses))
		for k, v := range m.netErrClasses {
			netClasses[k] = v
		}
		clear(m.netErrClasses)
	}
	snap := metricsSnapshot{
		SuccessCount:  m.successCount,
		FailureCount:  m.failureCount,
		LiveTicks:     m.liveTicks,
		LivePersisted: m.livePersisted,
		LiveCoalesced: m.liveCoalesced,
		HedgedWins:    m.hedgedWins,
		CacheHits:          m.cacheHits,
		CacheMisses:        m.cacheMisses,
		StreamTicks:        m.streamTicks,
		StreamTradeUpdates: m.streamTradeUpdates,
		StreamDisconnects:  m.streamDisconnects,
		NetErrClasses:      netClasses,
	}
	if len(m.latenciesMS) > 0 {
		sorted := append([]int64(nil), m.latenciesMS...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		snap.P50MS = percentileInt64(sorted, 50)
		snap.P95MS = percentileInt64(sorted, 95)
	}
	m.successCount = 0
	m.failureCount = 0
	m.liveTicks = 0
	m.livePersisted = 0
	m.liveCoalesced = 0
	m.hedgedWins = 0
	m.cacheHits = 0
	m.cacheMisses = 0
	m.streamTicks = 0
	m.streamTradeUpdates = 0
	m.streamDisconnects = 0
	m.latenciesMS = m.latenciesMS[:0]
	return snap
}

func percentileInt64(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	idx := (len(sorted)*p + 99) / 100
	if idx > 0 {
		idx--
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func (e *Engine) emitMetricsSummary(now time.Time) {
	snap := e.metrics.drain()
	activeSubs := 0
	watchedAccounts := 0
	var maxLagMS int64
	if e.accounts != nil {
		hub := e.accounts.LiveHub()
		activeSubs = hub.TotalSubscribers()
		watchedAccounts = len(hub.WatchedAccountIDs())
		maxLagMS = hub.MaxFreshnessLagMS(now)
	}
	activeStreams := e.ActiveStreamCount()
	// Avoid noisy summary logs when the collector is completely idle.
	if snap.SuccessCount == 0 && snap.FailureCount == 0 && activeSubs == 0 &&
		activeStreams == 0 && snap.StreamTicks == 0 && snap.StreamTradeUpdates == 0 && snap.StreamDisconnects == 0 {
		return
	}
	var walBytes int64
	if e.walBytesFn != nil {
		walBytes = e.walBytesFn()
	}
	attrs := []any{
		"window_sec", int(e.metricsInterval / time.Second),
		"success_count", snap.SuccessCount,
		"failure_count", snap.FailureCount,
		"live_ticks", snap.LiveTicks,
		"live_persisted", snap.LivePersisted,
		"live_coalesced", snap.LiveCoalesced,
		"hedged_wins", snap.HedgedWins,
		"cache_hits", snap.CacheHits,
		"cache_misses", snap.CacheMisses,
		"latency_p50_ms", snap.P50MS,
		"latency_p95_ms", snap.P95MS,
		"max_freshness_lag_ms", maxLagMS,
		"active_subscribers", activeSubs,
		"watched_accounts", watchedAccounts,
		"active_stream_sessions", activeStreams,
		"stream_ticks", snap.StreamTicks,
		"stream_trade_updates", snap.StreamTradeUpdates,
		"stream_disconnects", snap.StreamDisconnects,
		"open_circuits", e.health.OpenCount(),
		"wal_bytes", walBytes,
	}
	if len(snap.NetErrClasses) > 0 {
		attrs = append(attrs, "net_err_classes", snap.NetErrClasses)
	}
	e.logger.Log(context.Background(), slog.LevelInfo, "collector_metrics_summary", attrs...)
}

// FileWALBytes returns a provider that inspects the SQLite WAL file size on disk.
func FileWALBytes(dbPath string) func() int64 {
	if dbPath == "" {
		return nil
	}
	walPath := dbPath + "-wal"
	return func() int64 {
		info, err := os.Stat(walPath)
		if err != nil {
			return 0
		}
		return info.Size()
	}
}
