package syncer

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

// StorageErrorClassifier decouples syncer from storage error internals and
// allows one-line wiring to storage.ClassifyError / storage.IsTransientError.
type StorageErrorClassifier struct {
	Classify    func(error) string
	IsTransient func(error) bool
}

// PhaseEvent is a protocol-agnostic, sanitized phase timing observation.
// It bridges proto-accel's OnPhase callbacks (mt4.PhaseEvent,
// mt5.SnapshotPhaseEvent, mt5.HistoryPhaseEvent).
type PhaseEvent struct {
	Protocol       string
	AccountID      string
	EndpointSlot   string
	Phase          string
	Duration       time.Duration
	CacheHit       bool
	CatalogMode    string
	PayloadBytes   int
	PositionsCount int
	NetErrClass    string
	Detail         string
}

// PhaseObserver receives sanitized protocol phase telemetry.
type PhaseObserver func(PhaseEvent)

// MT4FetchContext carries per-attempt metadata for optional TableCache/OnPhase adapters.
type MT4FetchContext struct {
	AccountID    string
	ServerID     string
	EndpointID   string
	EndpointSlot string
	TableCache   *mt4.TableCache
	OnPhase      PhaseObserver
}

// MT5FetchContext carries per-attempt metadata for optional MarketCache/OnPhase adapters.
type MT5FetchContext struct {
	AccountID    string
	ServerID     string
	EndpointID   string
	EndpointSlot string
	MarketCache  *mt5.MarketCache
	OnPhase      PhaseObserver
}

// MT4FetchAdapter allows injecting enhanced MT4 fetching (e.g. TableCache + OnPhase)
// without changing syncer core orchestration.
type MT4FetchAdapter func(ctx context.Context, cfg mt4.Config, opts mt4.Options, meta MT4FetchContext) (mt4.Result, error)

// MT5FetchAdapter allows injecting enhanced MT5 snapshot fetching (e.g. MarketCache + OnPhase)
// without changing syncer core orchestration.
type MT5FetchAdapter func(ctx context.Context, cfg mt5.Config, meta MT5FetchContext) (mt5.Result, error)

// DefaultClassifyStorageError delegates to storage.ClassifyError so syncer uses
// the canonical sanitized SQLite error taxonomy by default.
func DefaultClassifyStorageError(err error) string {
	return storage.ClassifyError(err)
}

// DefaultIsTransientStorageError delegates to storage.IsTransientError so transient
// SQLite lock contention and write deadlines trigger backoff instead of stopping the engine.
func DefaultIsTransientStorageError(err error) bool {
	return storage.IsTransientError(err)
}

// ClassifyNetError maps underlying network and protocol errors to a fixed,
// sanitized enum string safe for structured logs.
func ClassifyNetError(err error) string {
	return ClassifyProtocolNetError("", err)
}

// ClassifyProtocolNetError delegates to mt4.NetErrorClass / mt5.NetErrorClass
// according to protocol (or error type when protocol is omitted) and falls back
// to raw socket classification.
func ClassifyProtocolNetError(protocol string, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var mt4Err *mt4.Error
	if protocol == "mt4" || errors.As(err, &mt4Err) {
		if c := mt4.NetErrorClass(err); c != mt4.NetErrNone {
			if c != mt4.NetErrOther {
				return string(c)
			}
			if raw := classifyRawNetError(err); raw != "other" {
				return raw
			}
			return string(c)
		}
	}
	var mt5Hist *mt5.HistoryError
	if protocol == "mt5" || errors.As(err, &mt5Hist) ||
		errors.Is(err, mt5.ErrRejected) || errors.Is(err, mt5.ErrReadOnly) ||
		errors.Is(err, mt5.ErrResourceLimit) || errors.Is(err, mt5.ErrProtocol) ||
		errors.Is(err, mt5.ErrConnection) {
		if c := mt5.NetErrorClass(err); c != mt5.NetErrNone {
			if c != mt5.NetErrOther {
				return string(c)
			}
			if raw := classifyRawNetError(err); raw != "other" {
				return raw
			}
			return string(c)
		}
	}
	if c := mt5.NetErrorClass(err); c != mt5.NetErrNone && c != mt5.NetErrOther {
		return string(c)
	}
	if c := mt4.NetErrorClass(err); c != mt4.NetErrNone && c != mt4.NetErrOther {
		return string(c)
	}
	return classifyRawNetError(err)
}

func classifyRawNetError(err error) string {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected_eof"
	}
	if errors.Is(err, io.EOF) {
		return "eof"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "conn_refused"
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return "conn_reset"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			switch opErr.Op {
			case "dial":
				return "dial_timeout"
			case "write":
				return "write_timeout"
			default:
				return "read_timeout"
			}
		}
		if errors.Is(opErr.Err, syscall.ECONNREFUSED) {
			return "conn_refused"
		}
		if errors.Is(opErr.Err, syscall.ECONNRESET) || errors.Is(opErr.Err, syscall.EPIPE) {
			return "conn_reset"
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "read_timeout"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "read_timeout"
	}
	return "other"
}

// protocolCacheKey identifies a per-(server_id, endpoint_id) protocol cache slot.
type protocolCacheKey struct {
	serverID   string
	endpointID string
}

// protocolCacheStore maintains thread-safe MT4 TableCache and MT5 MarketCache
// instances partitioned by (server_id, endpoint_id).
type protocolCacheStore struct {
	mu  sync.RWMutex
	mt4 map[protocolCacheKey]*mt4.TableCache
	mt5 map[protocolCacheKey]*mt5.MarketCache
}

func newProtocolCacheStore() *protocolCacheStore {
	return &protocolCacheStore{
		mt4: make(map[protocolCacheKey]*mt4.TableCache),
		mt5: make(map[protocolCacheKey]*mt5.MarketCache),
	}
}

func (s *protocolCacheStore) MT4(serverID, endpointID string) *mt4.TableCache {
	key := protocolCacheKey{serverID: serverID, endpointID: endpointID}
	s.mu.RLock()
	cache := s.mt4[key]
	s.mu.RUnlock()
	if cache != nil {
		return cache
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cache = s.mt4[key]; cache != nil {
		return cache
	}
	cache = mt4.NewTableCache()
	s.mt4[key] = cache
	return cache
}

func (s *protocolCacheStore) MT5(serverID, endpointID string) *mt5.MarketCache {
	key := protocolCacheKey{serverID: serverID, endpointID: endpointID}
	s.mu.RLock()
	cache := s.mt5[key]
	s.mu.RUnlock()
	if cache != nil {
		return cache
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cache = s.mt5[key]; cache != nil {
		return cache
	}
	cache = mt5.NewMarketCache()
	s.mt5[key] = cache
	return cache
}

// telemetrySnapshot is an immutable redacted summary of one protocol attempt's phases.
type telemetrySnapshot struct {
	PhasesMS     map[string]int64
	CacheHit     *bool
	CatalogMode  string
	PayloadBytes int
	NetErrClass  string
	Detail       string
}

type attemptTelemetry struct {
	mu           sync.Mutex
	phasesMS     map[string]int64
	cacheHit     *bool
	catalogMode  string
	payloadBytes int
	netErrClass  string
	detail       string
}

func newAttemptTelemetry() *attemptTelemetry {
	return &attemptTelemetry{}
}

func (t *attemptTelemetry) recordPhaseDurationLocked(phase string, duration time.Duration) {
	if phase == "" {
		return
	}
	if t.phasesMS == nil {
		t.phasesMS = make(map[string]int64, 6)
	}
	ms := duration.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	t.phasesMS[phase] += ms
}

func (t *attemptTelemetry) recordMT4Phase(ev mt4.PhaseEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordPhaseDurationLocked(string(ev.Phase), ev.Duration)
	if ev.PayloadBytes > 0 {
		t.payloadBytes += ev.PayloadBytes
	}
	if ev.Phase == mt4.PhaseTables || ev.CacheHit {
		hit := ev.CacheHit
		t.cacheHit = &hit
	}
	if ev.NetErrClass != mt4.NetErrNone {
		t.netErrClass = string(ev.NetErrClass)
	}
}

func (t *attemptTelemetry) recordMT5SnapshotPhase(ev mt5.SnapshotPhaseEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordPhaseDurationLocked(string(ev.Phase), ev.Duration)
	if ev.PayloadBytes > 0 {
		t.payloadBytes += ev.PayloadBytes
	}
	if ev.CatalogMode != "" {
		t.catalogMode = string(ev.CatalogMode)
		hit := ev.CatalogMode == mt5.CatalogModeCached
		t.cacheHit = &hit
	}
	if ev.NetErrClass != mt5.NetErrNone {
		t.netErrClass = string(ev.NetErrClass)
	}
	if ev.Detail != "" {
		t.detail = ev.Detail
	}
}

func (t *attemptTelemetry) recordMT5HistoryPhase(ev mt5.HistoryPhaseEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordPhaseDurationLocked(string(ev.Phase), ev.Duration)
	if ev.PayloadBytes > 0 {
		t.payloadBytes += ev.PayloadBytes
	}
	if ev.NetErrClass != mt5.NetErrNone {
		t.netErrClass = string(ev.NetErrClass)
	}
	if ev.Detail != "" {
		t.detail = ev.Detail
	}
}

func (t *attemptTelemetry) recordMT4Outcome(res mt4.Result, err error, netClass string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil && t.cacheHit == nil && (res.Symbols.CacheHit || res.Groups.CacheHit) {
		hit := res.Symbols.CacheHit && res.Groups.CacheHit
		t.cacheHit = &hit
	}
	if err != nil && t.netErrClass == "" && netClass != "" {
		t.netErrClass = netClass
	}
}

func (t *attemptTelemetry) recordMT5Outcome(res mt5.Result, err error, netClass, detail string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil {
		if t.catalogMode == "" && res.CatalogMode != "" {
			t.catalogMode = string(res.CatalogMode)
			hit := res.CatalogMode == mt5.CatalogModeCached
			t.cacheHit = &hit
		}
		if t.payloadBytes == 0 && res.PayloadBytes > 0 {
			t.payloadBytes = res.PayloadBytes
		}
	}
	if err != nil {
		if t.netErrClass == "" && netClass != "" {
			t.netErrClass = netClass
		}
		if t.detail == "" && detail != "" {
			t.detail = detail
		}
	}
}

func (t *attemptTelemetry) recordError(netClass, detail string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.netErrClass == "" && netClass != "" {
		t.netErrClass = netClass
	}
	if t.detail == "" && detail != "" {
		t.detail = detail
	}
}

func (t *attemptTelemetry) snapshot() telemetrySnapshot {
	if t == nil {
		return telemetrySnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var phases map[string]int64
	if len(t.phasesMS) > 0 {
		phases = make(map[string]int64, len(t.phasesMS))
		for k, v := range t.phasesMS {
			phases[k] = v
		}
	}
	var cacheHit *bool
	if t.cacheHit != nil {
		v := *t.cacheHit
		cacheHit = &v
	}
	return telemetrySnapshot{
		PhasesMS:     phases,
		CacheHit:     cacheHit,
		CatalogMode:  t.catalogMode,
		PayloadBytes: t.payloadBytes,
		NetErrClass:  t.netErrClass,
		Detail:       t.detail,
	}
}
