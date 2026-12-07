package syncer

import (
	"context"
	"sync"
	"time"

	"portexa/mt4"
	"portexa/mt5"
)

const (
	defaultStreamReconcileInterval = 5 * time.Minute
	defaultStreamGracePeriod       = 20 * time.Second
	defaultStreamTickThrottle      = 300 * time.Millisecond
	defaultStreamWatchCheckPeriod  = 5 * time.Second
)

var defaultStreamCooldowns = []time.Duration{
	30 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
}

// MT4StreamSession abstracts *mt4.Session for read-only persistent streaming and testing.
type MT4StreamSession interface {
	Subscribe(ctx context.Context, symbols []string) error
	ConversionSymbols(symbols []string) []string
	Snapshot() mt4.Result
	Events() <-chan mt4.StreamEvent
	Err() error
	Health() mt4.SessionHealth
	Close() error
}

// MT5StreamSession abstracts *mt5.Session for read-only persistent streaming and testing.
type MT5StreamSession interface {
	Subscribe(ctx context.Context, symbols []string) error
	Snapshot() mt5.Result
	Events() <-chan mt5.StreamEvent
	FetchHistory(ctx context.Context, window mt5.HistoryRange) (mt5.HistoryResult, error)
	Err() error
	Health() mt5.SessionHealth
	Close() error
}

var (
	_ MT4StreamSession = (*mt4.Session)(nil)
	_ MT5StreamSession = (*mt5.Session)(nil)
)

// MT4SessionOpener opens a read-only persistent MT4 session.
type MT4SessionOpener func(ctx context.Context, cfg mt4.Config, opts mt4.SessionOptions) (MT4StreamSession, error)

// MT5SessionOpener opens a read-only persistent MT5 session.
type MT5SessionOpener func(ctx context.Context, cfg mt5.Config, opts mt5.SessionOptions) (MT5StreamSession, error)

type streamManagerConfig struct {
	openMT4           MT4SessionOpener
	openMT5           MT5SessionOpener
	reconcileInterval time.Duration
	gracePeriod       time.Duration
	tickThrottle      time.Duration
	watchCheckPeriod  time.Duration
	cooldowns         []time.Duration
	now               func() time.Time
}

type managedStream struct {
	accountID string
	cancel    context.CancelFunc

	mu             sync.Mutex
	connected      bool
	protocol       string
	endpointID     string
	mt5Session     MT5StreamSession
	stopReason     string
	wakeOnExit     bool
	fallbackOnExit bool
}

func (m *managedStream) setExitAction(fallback, wake bool) {
	m.mu.Lock()
	if fallback {
		m.fallbackOnExit = true
	}
	if wake {
		m.wakeOnExit = true
	}
	m.mu.Unlock()
}

func (m *managedStream) takeExitAction() (fallback, wake bool) {
	m.mu.Lock()
	fallback, wake = m.fallbackOnExit, m.wakeOnExit
	m.mu.Unlock()
	return fallback, wake
}

func (m *managedStream) setStopReason(reason string) {
	m.mu.Lock()
	if m.stopReason == "" {
		m.stopReason = reason
	}
	m.mu.Unlock()
}

func (m *managedStream) getStopReason() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopReason
}

func (m *managedStream) markConnected(protocol, endpointID string, mt5Sess MT5StreamSession) {
	m.mu.Lock()
	m.connected = true
	m.protocol = protocol
	m.endpointID = endpointID
	m.mt5Session = mt5Sess
	m.mu.Unlock()
}

func (m *managedStream) clearConnected() {
	m.mu.Lock()
	m.connected = false
	m.mt5Session = nil
	m.mu.Unlock()
}

func (m *managedStream) isConnected() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connected
}

func (m *managedStream) activeMT5() (MT5StreamSession, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.connected || m.protocol != "mt5" || m.mt5Session == nil {
		return nil, "", false
	}
	return m.mt5Session, m.endpointID, true
}

type streamCooldown struct {
	level             int
	until             time.Time
	permanentConfigV  int64
	hasPermanentBlock bool
}

type graceEntry struct {
	token uint64
	timer *time.Timer
}

type streamManager struct {
	engine            *Engine
	openMT4           MT4SessionOpener
	openMT5           MT5SessionOpener
	reconcileInterval time.Duration
	gracePeriod       time.Duration
	tickThrottle      time.Duration
	watchCheckPeriod  time.Duration
	cooldowns         []time.Duration
	nowFn             func() time.Time

	mu             sync.Mutex
	nextGraceToken uint64
	sessions       map[string]*managedStream
	cooldownsBy    map[string]*streamCooldown
	graceTimers    map[string]graceEntry
	unsupported    map[string]bool
	stopped        bool
}

func newStreamManager(engine *Engine, cfg streamManagerConfig) *streamManager {
	if cfg.reconcileInterval <= 0 {
		cfg.reconcileInterval = defaultStreamReconcileInterval
	}
	if cfg.gracePeriod <= 0 {
		cfg.gracePeriod = defaultStreamGracePeriod
	}
	if cfg.tickThrottle <= 0 {
		cfg.tickThrottle = defaultStreamTickThrottle
	}
	if cfg.watchCheckPeriod <= 0 {
		cfg.watchCheckPeriod = defaultStreamWatchCheckPeriod
	}
	if len(cfg.cooldowns) == 0 {
		cfg.cooldowns = defaultStreamCooldowns
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &streamManager{
		engine:            engine,
		openMT4:           cfg.openMT4,
		openMT5:           cfg.openMT5,
		reconcileInterval: cfg.reconcileInterval,
		gracePeriod:       cfg.gracePeriod,
		tickThrottle:      cfg.tickThrottle,
		watchCheckPeriod:  cfg.watchCheckPeriod,
		cooldowns:         cfg.cooldowns,
		nowFn:             cfg.now,
		sessions:          make(map[string]*managedStream),
		cooldownsBy:       make(map[string]*streamCooldown),
		graceTimers:       make(map[string]graceEntry),
		unsupported:       make(map[string]bool),
	}
}

func (m *streamManager) now() time.Time {
	return m.nowFn()
}

func (m *streamManager) hasAnyOpener() bool {
	return m.openMT4 != nil || m.openMT5 != nil
}

func (m *streamManager) openerFor(protocol string) bool {
	if protocol == "mt5" {
		return m.openMT5 != nil
	}
	return m.openMT4 != nil
}

// ActiveCount returns the number of currently connected persistent sessions.
func (m *streamManager) ActiveCount() int {
	m.mu.Lock()
	list := make([]*managedStream, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	count := 0
	for _, s := range list {
		if s.isConnected() {
			count++
		}
	}
	return count
}

// IsRunning reports whether accountID currently has a connecting or active persistent stream.
func (m *streamManager) IsRunning(accountID string) bool {
	m.mu.Lock()
	_, ok := m.sessions[accountID]
	m.mu.Unlock()
	return ok
}

// CanStart reports whether a persistent stream should be attempted for accountID right now.
func (m *streamManager) CanStart(accountID string, now time.Time) bool {
	if !m.hasAnyOpener() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.unsupported[accountID] {
		return false
	}
	if _, running := m.sessions[accountID]; running {
		return false
	}
	if cd := m.cooldownsBy[accountID]; cd != nil {
		if cd.hasPermanentBlock {
			return false
		}
		if !cd.until.IsZero() && now.Before(cd.until) {
			return false
		}
	}
	return true
}

// OnSubscriberActive cancels any pending zero-subscriber grace shutdown timer.
func (m *streamManager) OnSubscriberActive(accountID string) {
	m.mu.Lock()
	if entry, ok := m.graceTimers[accountID]; ok {
		entry.timer.Stop()
		delete(m.graceTimers, accountID)
	}
	m.mu.Unlock()
}

// OnSubscribersZero schedules graceful session closure after gracePeriod unless
// a new subscriber arrives before the grace window expires.
func (m *streamManager) OnSubscribersZero(accountID string) {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if _, running := m.sessions[accountID]; !running {
		if entry, ok := m.graceTimers[accountID]; ok {
			entry.timer.Stop()
			delete(m.graceTimers, accountID)
		}
		m.mu.Unlock()
		return
	}
	if existing, ok := m.graceTimers[accountID]; ok {
		existing.timer.Stop()
	}
	m.nextGraceToken++
	token := m.nextGraceToken
	grace := m.gracePeriod
	timer := time.AfterFunc(grace, func() {
		m.onGraceExpired(accountID, token)
	})
	m.graceTimers[accountID] = graceEntry{token: token, timer: timer}
	m.mu.Unlock()
}

func (m *streamManager) onGraceExpired(accountID string, token uint64) {
	m.mu.Lock()
	entry, ok := m.graceTimers[accountID]
	if !ok || entry.token != token {
		m.mu.Unlock()
		return
	}
	delete(m.graceTimers, accountID)
	m.mu.Unlock()

	if m.engine.accounts != nil && m.engine.accounts.LiveHub().SubscriberCount(accountID) > 0 {
		return
	}
	m.Stop(accountID, "grace_expired")
}

// TryStart spawns the persistent stream lifecycle goroutine for accountID if eligible.
func (m *streamManager) TryStart(ctx context.Context, accountID string) bool {
	if !m.hasAnyOpener() {
		return false
	}
	m.mu.Lock()
	if m.stopped || m.unsupported[accountID] {
		m.mu.Unlock()
		return false
	}
	if _, running := m.sessions[accountID]; running {
		m.mu.Unlock()
		return false
	}
	now := m.now()
	if cd := m.cooldownsBy[accountID]; cd != nil {
		if cd.hasPermanentBlock || (!cd.until.IsZero() && now.Before(cd.until)) {
			m.mu.Unlock()
			return false
		}
	}
	streamCtx, cancel := context.WithCancel(ctx)
	ms := &managedStream{
		accountID: accountID,
		cancel:    cancel,
	}
	m.sessions[accountID] = ms
	if entry, ok := m.graceTimers[accountID]; ok {
		entry.timer.Stop()
		delete(m.graceTimers, accountID)
	}
	m.engine.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.engine.wg.Done()
		defer m.finishStream(accountID, ms)
		m.engine.runStream(streamCtx, accountID, ms)
	}()
	return true
}

func (m *streamManager) finishStream(accountID string, ms *managedStream) {
	ms.clearConnected()
	ms.cancel()
	m.mu.Lock()
	if m.sessions[accountID] == ms {
		delete(m.sessions, accountID)
	}
	if entry, ok := m.graceTimers[accountID]; ok {
		entry.timer.Stop()
		delete(m.graceTimers, accountID)
	}
	m.mu.Unlock()
	fallback, wake := ms.takeExitAction()
	if fallback {
		m.engine.fallbackToPolling(accountID)
	} else if wake {
		m.engine.Wake()
	}
}

// Stop immediately cancels any active persistent stream for accountID with the given reason.
func (m *streamManager) Stop(accountID, reason string) {
	m.mu.Lock()
	if entry, ok := m.graceTimers[accountID]; ok {
		entry.timer.Stop()
		delete(m.graceTimers, accountID)
	}
	ms := m.sessions[accountID]
	if reason == "canceled" {
		delete(m.cooldownsBy, accountID)
		delete(m.unsupported, accountID)
	}
	m.mu.Unlock()
	if ms != nil {
		ms.setStopReason(reason)
		ms.cancel()
	}
}

// StopAll stops all grace timers and marks active streams as shutting down.
func (m *streamManager) StopAll() {
	m.mu.Lock()
	m.stopped = true
	for id, entry := range m.graceTimers {
		entry.timer.Stop()
		delete(m.graceTimers, id)
	}
	list := make([]*managedStream, 0, len(m.sessions))
	for _, ms := range m.sessions {
		list = append(list, ms)
	}
	m.mu.Unlock()
	for _, ms := range list {
		ms.setStopReason("shutdown")
		ms.cancel()
	}
}

func (m *streamManager) markUnsupported(accountID string) {
	m.mu.Lock()
	m.unsupported[accountID] = true
	m.mu.Unlock()
}

func (m *streamManager) resetCooldown(accountID string) {
	m.mu.Lock()
	delete(m.cooldownsBy, accountID)
	m.mu.Unlock()
}

func (m *streamManager) scheduleCooldown(accountID string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	cd := m.cooldownsBy[accountID]
	if cd == nil {
		cd = &streamCooldown{}
		m.cooldownsBy[accountID] = cd
	}
	idx := cd.level
	if idx >= len(m.cooldowns) {
		idx = len(m.cooldowns) - 1
	}
	delay := m.cooldowns[idx]
	if cd.level < len(m.cooldowns)-1 {
		cd.level++
	}
	cd.until = m.now().Add(delay)
	cd.hasPermanentBlock = false
	return delay
}

func (m *streamManager) scheduleDeferCooldown(accountID string, delay time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cd := m.cooldownsBy[accountID]
	if cd == nil {
		cd = &streamCooldown{}
		m.cooldownsBy[accountID] = cd
	}
	cd.until = m.now().Add(delay)
}

func (m *streamManager) blockPermanent(accountID string, configVersion int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cooldownsBy[accountID] = &streamCooldown{
		permanentConfigV:  configVersion,
		hasPermanentBlock: true,
	}
}

func (m *streamManager) clearPermanentIfChanged(accountID string, configVersion int64) {
	m.mu.Lock()
	if cd := m.cooldownsBy[accountID]; cd != nil && cd.hasPermanentBlock && cd.permanentConfigV != configVersion {
		delete(m.cooldownsBy, accountID)
	}
	m.mu.Unlock()
}

// TryFetchMT5History attempts to reuse a healthy persistent MT5 session for
// an in-band 0x65 history query. Callers must seamlessly fall back to the
// short-lived failover path when used is false.
func (m *streamManager) TryFetchMT5History(ctx context.Context, accountID, endpointID string, window mt5.HistoryRange) (mt5.HistoryResult, bool, error) {
	m.mu.Lock()
	ms := m.sessions[accountID]
	m.mu.Unlock()
	if ms == nil {
		return mt5.HistoryResult{}, false, nil
	}
	sess, activeEndpointID, ok := ms.activeMT5()
	if !ok {
		return mt5.HistoryResult{}, false, nil
	}
	if endpointID != "" && activeEndpointID != "" && endpointID != activeEndpointID {
		return mt5.HistoryResult{}, false, nil
	}
	if !sess.Health().Connected {
		return mt5.HistoryResult{}, false, nil
	}
	res, err := sess.FetchHistory(ctx, window)
	if err != nil {
		return mt5.HistoryResult{}, true, err
	}
	return res, true, nil
}
