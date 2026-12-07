package syncer

import (
	"sort"
	"sync"
	"time"
)

const (
	healthWindowSize        = 20
	healthEWMAAlpha         = 0.3
	defaultCircuitThreshold = 3
	defaultInitialEWMA      = 1000.0
	circuitStateClosed      = "closed"
	circuitStateHalfOpen    = "half_open"
	circuitStateOpen        = "open"
)

var defaultCircuitCooldowns = []time.Duration{
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

type endpointKey struct {
	accountID  string
	endpointID string
}

type endpointHealth struct {
	samples             [healthWindowSize]bool
	sampleCount         int
	samplePos           int
	ewmaMS              float64
	hasLatency          bool
	consecutiveFailures int
	openLevel           int
	openUntil           time.Time
	halfOpenInFlight    bool
	lastNetErrClass     string
	netErrCounts        map[string]int
}

func (h *endpointHealth) state(now time.Time) string {
	if h.openUntil.IsZero() {
		return circuitStateClosed
	}
	if now.Before(h.openUntil) {
		return circuitStateOpen
	}
	return circuitStateHalfOpen
}

func (h *endpointHealth) successRate() float64 {
	if h.sampleCount == 0 {
		return 1.0
	}
	ok := 0
	for i := 0; i < h.sampleCount; i++ {
		if h.samples[i] {
			ok++
		}
	}
	return float64(ok) / float64(h.sampleCount)
}

func (h *endpointHealth) latencyMS() float64 {
	if !h.hasLatency {
		return defaultInitialEWMA
	}
	return h.ewmaMS
}

// score combines sliding-window success rate and EWMA latency. Higher is healthier.
func (h *endpointHealth) score() float64 {
	latencyPenalty := h.latencyMS() / 100.0
	if latencyPenalty > 50 {
		latencyPenalty = 50
	}
	return h.successRate()*100.0 - latencyPenalty
}

// CircuitTransition reports circuit-breaker state transitions caused by a recording.
type CircuitTransition struct {
	Opened              bool
	Closed              bool
	ConsecutiveFailures int
	Cooldown            time.Duration
	PreviousOpenLevel   int
}

// RankedEndpoint is one candidate endpoint sorted by health and circuit state.
type RankedEndpoint struct {
	EndpointID          string
	State               string
	Score               float64
	SuccessRate         float64
	EWMAMS              float64
	ConsecutiveFailures int
	OpenUntil           time.Time
	FallbackOpen        bool
	LastNetErrClass     string
}

// EndpointHealthOptions configures the health tracker and circuit breaker.
type EndpointHealthOptions struct {
	FailureThreshold int
	Cooldowns        []time.Duration
	Now              func() time.Time
}

// EndpointHealthTracker tracks per-(account_id, endpoint_id) sliding-window
// success rate, EWMA latency, and escalated short-term circuit breaking with
// half-open probing.
type EndpointHealthTracker struct {
	mu        sync.Mutex
	threshold int
	cooldowns []time.Duration
	nowFn     func() time.Time
	entries   map[endpointKey]*endpointHealth
}

func NewEndpointHealthTracker(opts EndpointHealthOptions) *EndpointHealthTracker {
	threshold := opts.FailureThreshold
	if threshold <= 0 {
		threshold = defaultCircuitThreshold
	}
	cooldowns := opts.Cooldowns
	if len(cooldowns) == 0 {
		cooldowns = defaultCircuitCooldowns
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &EndpointHealthTracker{
		threshold: threshold,
		cooldowns: cooldowns,
		nowFn:     nowFn,
		entries:   make(map[endpointKey]*endpointHealth),
	}
}

func (t *EndpointHealthTracker) now() time.Time {
	return t.nowFn()
}

func (t *EndpointHealthTracker) getLocked(accountID, endpointID string) *endpointHealth {
	key := endpointKey{accountID: accountID, endpointID: endpointID}
	entry := t.entries[key]
	if entry == nil {
		entry = &endpointHealth{}
		t.entries[key] = entry
	}
	return entry
}

// RankCandidates orders candidate endpoints by circuit state and health score.
// Open circuits are skipped unless every candidate is currently open, in which
// case the earliest-expiring circuit is returned as a fallback.
func (t *EndpointHealthTracker) RankCandidates(accountID string, endpointIDs []string) []RankedEndpoint {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	type item struct {
		ranked RankedEndpoint
		order  int
		hasObs bool
	}
	eligible := make([]item, 0, len(endpointIDs))
	opened := make([]item, 0, len(endpointIDs))

	for idx, id := range endpointIDs {
		entry := t.entries[endpointKey{accountID: accountID, endpointID: id}]
		if entry == nil {
			eligible = append(eligible, item{
				ranked: RankedEndpoint{
					EndpointID:  id,
					State:       circuitStateClosed,
					Score:       100.0 - defaultInitialEWMA/100.0,
					SuccessRate: 1.0,
					EWMAMS:      defaultInitialEWMA,
				},
				order:  idx,
				hasObs: false,
			})
			continue
		}
		state := entry.state(now)
		r := RankedEndpoint{
			EndpointID:          id,
			State:               state,
			Score:               entry.score(),
			SuccessRate:         entry.successRate(),
			EWMAMS:              entry.latencyMS(),
			ConsecutiveFailures: entry.consecutiveFailures,
			OpenUntil:           entry.openUntil,
			LastNetErrClass:     entry.lastNetErrClass,
		}
		if state == circuitStateOpen {
			opened = append(opened, item{ranked: r, order: idx, hasObs: entry.sampleCount > 0})
			continue
		}
		if state == circuitStateHalfOpen && entry.halfOpenInFlight {
			opened = append(opened, item{ranked: r, order: idx, hasObs: entry.sampleCount > 0})
			continue
		}
		eligible = append(eligible, item{ranked: r, order: idx, hasObs: entry.sampleCount > 0})
	}

	// If no candidate has any observations yet, preserve the original preferred order.
	anyObserved := false
	for _, it := range eligible {
		if it.hasObs {
			anyObserved = true
			break
		}
	}
	if len(eligible) > 0 {
		if anyObserved {
			sort.SliceStable(eligible, func(i, j int) bool {
				a, b := eligible[i], eligible[j]
				// Prefer closed over half_open.
				if a.ranked.State != b.ranked.State {
					return a.ranked.State == circuitStateClosed
				}
				// Prefer candidates with fewer consecutive failures when scores are close.
				if a.ranked.Score != b.ranked.Score {
					return a.ranked.Score > b.ranked.Score
				}
				return a.order < b.order
			})
		}
		result := make([]RankedEndpoint, 0, len(eligible))
		for _, it := range eligible {
			result = append(result, it.ranked)
		}
		return result
	}

	// All endpoints are open (or probing): fall back to earliest-expiring circuit
	// so collection is never permanently deadlocked.
	sort.SliceStable(opened, func(i, j int) bool {
		if !opened[i].ranked.OpenUntil.Equal(opened[j].ranked.OpenUntil) {
			return opened[i].ranked.OpenUntil.Before(opened[j].ranked.OpenUntil)
		}
		return opened[i].order < opened[j].order
	})
	result := make([]RankedEndpoint, 0, len(opened))
	for _, it := range opened {
		r := it.ranked
		r.FallbackOpen = true
		result = append(result, r)
	}
	return result
}

// AcquireHalfOpen marks a half-open probe as in-flight so concurrent calls do not
// flood a recovering endpoint. Returns true if the probe is allowed to proceed.
func (t *EndpointHealthTracker) AcquireHalfOpen(accountID, endpointID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[endpointKey{accountID: accountID, endpointID: endpointID}]
	if entry == nil {
		return true
	}
	if entry.state(t.now()) != circuitStateHalfOpen {
		return true
	}
	if entry.halfOpenInFlight {
		return false
	}
	entry.halfOpenInFlight = true
	return true
}

// ReleaseHalfOpen releases an in-flight half-open probe when canceled without outcome.
func (t *EndpointHealthTracker) ReleaseHalfOpen(accountID, endpointID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.entries[endpointKey{accountID: accountID, endpointID: endpointID}]; entry != nil {
		entry.halfOpenInFlight = false
	}
}

// RecordSuccess records a successful attempt and closes any half-open/open circuit.
func (t *EndpointHealthTracker) RecordSuccess(accountID, endpointID string, duration time.Duration) CircuitTransition {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.getLocked(accountID, endpointID)
	entry.recordSample(true, duration)
	wasOpen := !entry.openUntil.IsZero()
	prevLevel := entry.openLevel
	entry.consecutiveFailures = 0
	entry.openLevel = 0
	entry.openUntil = time.Time{}
	entry.halfOpenInFlight = false
	if wasOpen {
		return CircuitTransition{Closed: true, PreviousOpenLevel: prevLevel}
	}
	return CircuitTransition{}
}

// RecordFailure records a connection/timeout failure and opens or escalates the
// circuit breaker once consecutive failures reach the threshold (or a half-open probe fails).
func (t *EndpointHealthTracker) RecordFailure(accountID, endpointID string, duration time.Duration) CircuitTransition {
	return t.RecordFailureWithClass(accountID, endpointID, duration, "")
}

// RecordFailureWithClass records a connection/timeout failure together with its
// sanitized transport/protocol error class (mt4.NetErrorClass / mt5.NetErrorClass).
func (t *EndpointHealthTracker) RecordFailureWithClass(accountID, endpointID string, duration time.Duration, netErrClass string) CircuitTransition {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	entry := t.getLocked(accountID, endpointID)
	wasHalfOpen := entry.state(now) == circuitStateHalfOpen
	entry.recordSample(false, duration)
	entry.consecutiveFailures++
	entry.halfOpenInFlight = false
	if netErrClass != "" {
		entry.lastNetErrClass = netErrClass
		if entry.netErrCounts == nil {
			entry.netErrCounts = make(map[string]int)
		}
		entry.netErrCounts[netErrClass]++
	}

	if wasHalfOpen || entry.consecutiveFailures >= t.threshold {
		level := entry.openLevel
		if level >= len(t.cooldowns) {
			level = len(t.cooldowns) - 1
		}
		cooldown := t.cooldowns[level]
		if entry.openLevel < len(t.cooldowns)-1 {
			entry.openLevel++
		}
		entry.openUntil = now.Add(cooldown)
		return CircuitTransition{
			Opened:              true,
			ConsecutiveFailures: entry.consecutiveFailures,
			Cooldown:            cooldown,
		}
	}
	return CircuitTransition{}
}

// NetErrorCounts returns a copy of sanitized network error class counts observed
// for (accountID, endpointID).
func (t *EndpointHealthTracker) NetErrorCounts(accountID, endpointID string) map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[endpointKey{accountID: accountID, endpointID: endpointID}]
	if entry == nil || len(entry.netErrCounts) == 0 {
		return nil
	}
	out := make(map[string]int, len(entry.netErrCounts))
	for k, v := range entry.netErrCounts {
		out[k] = v
	}
	return out
}

// IsDegraded reports whether an endpoint already has recent consecutive failures
// or an open circuit (used to decide whether MT5 deals timeout should try a backup).
func (t *EndpointHealthTracker) IsDegraded(accountID, endpointID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[endpointKey{accountID: accountID, endpointID: endpointID}]
	if entry == nil {
		return false
	}
	if entry.consecutiveFailures > 0 {
		return true
	}
	return entry.state(t.now()) != circuitStateClosed
}

// OpenCount returns how many (account, endpoint) pairs currently have an open circuit.
func (t *EndpointHealthTracker) OpenCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	count := 0
	for _, entry := range t.entries {
		if entry.state(now) == circuitStateOpen {
			count++
		}
	}
	return count
}

func (h *endpointHealth) recordSample(ok bool, duration time.Duration) {
	h.samples[h.samplePos] = ok
	h.samplePos = (h.samplePos + 1) % healthWindowSize
	if h.sampleCount < healthWindowSize {
		h.sampleCount++
	}
	ms := float64(duration.Milliseconds())
	if ms < 1 {
		ms = 1
	}
	if ok {
		if !h.hasLatency {
			h.ewmaMS = ms
			h.hasLatency = true
		} else {
			h.ewmaMS = healthEWMAAlpha*ms + (1-healthEWMAAlpha)*h.ewmaMS
		}
	}
}
