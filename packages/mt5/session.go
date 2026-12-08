package mt5

import (
	"context"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"portexa/mt5/internal/protocol"
)

const (
	defaultKeepaliveInterval   = 10 * time.Second
	defaultReadIdleTimeout     = 60 * time.Second
	defaultMaintenanceInterval = 3 * time.Hour
	defaultEventBuffer         = 64
)

type reqWaitKey struct {
	msgType uint8
	seq     uint16
}

type reqResult struct {
	payload []byte
	err     error
}

type subAckResult struct {
	ack protocol.SubscribeQuotesAck
	err error
}

type subWaiter struct {
	ch       chan subAckResult
	canceled atomic.Bool
}

// Session manages a single read-only long-lived native MT5 TCP connection.
//
// Concurrency invariants:
//   - All outbound frames are serialized via StreamWriter (single write mutex)
//     and validated against the read-only allowlist before OutState.Encode.
//   - All inbound frames are decoded strictly in order by a single readLoop
//     goroutine owning FrameDemuxer / InState.
//   - Three server Sequence spaces are demuxed accurately:
//     Space A (0x0C, 0x65) by (Type, sentSeq);
//     Space B (0x69 FIFO + symbol_id verify, 0x33, 0x32, 0x0A);
//     Space C (0x37 pumping, 0x36/0x35 notifications).
type Session struct {
	login  uint64
	server string

	conn    net.Conn
	writer  *protocol.StreamWriter
	demuxer *protocol.FrameDemuxer
	state   *sessionState

	keepaliveInterval   time.Duration
	readIdleTimeout     time.Duration
	maintenanceInterval time.Duration

	events chan StreamEvent

	waiterMu   sync.Mutex
	reqWaiters map[reqWaitKey]chan reqResult
	subWaiters []*subWaiter

	subOpMu    sync.Mutex
	subMu      sync.RWMutex
	subscribed map[uint32]string

	openedAt        time.Time
	lastRecvNano    atomic.Int64
	lastSendNano    atomic.Int64
	framesReceived  atomic.Uint64
	ticksReceived   atomic.Uint64
	pumpsReceived   atomic.Uint64
	keepalivesRecv  atomic.Uint64
	keepalivesSent  atomic.Uint64
	droppedEvents   atomic.Uint64
	needsResync     atomic.Bool
	closing         atomic.Bool
	disconnected    atomic.Bool

	errMu         sync.RWMutex
	disconnectErr error
	disconnectCls NetErrClass
	closedAt      time.Time

	doneOnce  sync.Once
	doneCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// OpenSession dials, authenticates, performs initial sync, and keeps the
// connection alive for read-only real-time quotes, pumping, and history reuse.
func OpenSession(ctx context.Context, cfg Config, opts SessionOptions) (*Session, error) {
	if !validConfig(cfg) {
		return nil, ErrConfig
	}
	snapOpts := SnapshotOptions{
		Cache:           opts.Cache,
		MarketCache:     opts.MarketCache,
		FullCatalog:     opts.FullCatalog,
		DisableFallback: opts.DisableFallback,
		DialTimeout:     opts.DialTimeout,
		OnPhase:         opts.OnPhase,
	}
	descriptor, fullCatalog, mode, cachedSpecs, cachedSymbols := resolveCatalogPlan(cfg, snapOpts)
	conn, authSess, syncRes, effectiveCache, err := connectAndSync(ctx, cfg, snapOpts, descriptor, fullCatalog, mode, cachedSpecs)
	if err != nil {
		var shouldFallback bool
		if fullCatalog && !opts.DisableFallback && ctx.Err() == nil {
			class := NetErrorClass(err)
			shouldFallback = class == NetErrEOF || class == NetErrUnexpectedEOF || class == NetErrFrameLimit
		}
		if !shouldFallback {
			return nil, err
		}
		mode = CatalogModeFallbackCompact
		conn, authSess, syncRes, effectiveCache, err = connectAndSync(ctx, cfg, snapOpts, protocol.DefaultMarketCache, false, mode, cachedSpecs)
		if err != nil {
			return nil, err
		}
	}

	// Clear setup deadline before handing conn to the long-lived session loops.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, sessionProtocolErrorForPhase(ctx, "stream_setup", err)
	}

	if opts.Cache != nil {
		opts.Cache.update(effectiveCache, mode == CatalogModeFallbackCompact, syncRes.MarginSpecs, syncRes.SymbolSpecs)
	}
	symbolSpecs := mergeSymbolSpecs(cachedSymbols, syncRes.SymbolSpecs)
	initial := buildResultFromSync(cfg.Server, syncRes, mode, effectiveCache, symbolSpecs)

	kaInterval := opts.KeepaliveInterval
	if kaInterval <= 0 {
		kaInterval = defaultKeepaliveInterval
	}
	readTimeout := opts.ReadIdleTimeout
	if readTimeout <= 0 {
		readTimeout = defaultReadIdleTimeout
	}
	maintInterval := opts.MaintenanceInterval
	if maintInterval <= 0 {
		maintInterval = defaultMaintenanceInterval
	}
	evBuf := opts.EventBuffer
	if evBuf <= 0 {
		evBuf = defaultEventBuffer
	}

	now := time.Now()
	s := &Session{
		login:               cfg.Login,
		server:              cfg.Server,
		conn:                conn,
		writer:              protocol.NewStreamWriter(conn, authSess.OutState, 4),
		demuxer:             protocol.NewFrameDemuxer(authSess.InState),
		state:               newSessionState(initial, symbolSpecs),
		keepaliveInterval:   kaInterval,
		readIdleTimeout:     readTimeout,
		maintenanceInterval: maintInterval,
		events:              make(chan StreamEvent, evBuf),
		reqWaiters:          make(map[reqWaitKey]chan reqResult),
		subscribed:          make(map[uint32]string),
		openedAt:            now,
		doneCh:              make(chan struct{}),
	}
	s.lastRecvNano.Store(now.UnixNano())
	s.lastSendNano.Store(now.UnixNano())

	s.wg.Add(2)
	go s.readLoop()
	go s.keepaliveLoop()

	return s, nil
}

// Snapshot returns a deep-copied consistent snapshot reflecting the initial
// sync plus all applied 0x32/0x33 quote recalculations and 0x37 pumping updates.
func (s *Session) Snapshot() Result {
	return s.state.snapshot()
}

// Events returns the read-only stream of real-time events. The channel is closed
// after a terminal EventDisconnected when the session shuts down.
func (s *Session) Events() <-chan StreamEvent {
	return s.events
}

// SymbolSpecs returns a cloned map of catalog SymbolSpecs available to this session.
func (s *Session) SymbolSpecs() map[string]SymbolSpec {
	return s.state.symbolSpecsClone()
}

// SubscribedSymbols returns the sorted list of currently subscribed symbol names.
func (s *Session) SubscribedSymbols() []string {
	s.subMu.RLock()
	out := make([]string, 0, len(s.subscribed))
	for _, name := range s.subscribed {
		out = append(out, name)
	}
	s.subMu.RUnlock()
	slices.Sort(out)
	return out
}

// Err returns the terminal disconnect error if the session has disconnected,
// or nil while connected or after a clean Close().
func (s *Session) Err() error {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	return s.disconnectErr
}

// Health returns redacted runtime counters and connection status.
func (s *Session) Health() SessionHealth {
	connected := !s.disconnected.Load()
	s.errMu.RLock()
	discErr := s.disconnectErr
	discCls := s.disconnectCls
	closedAt := s.closedAt
	s.errMu.RUnlock()

	s.subMu.RLock()
	subCount := len(s.subscribed)
	s.subMu.RUnlock()

	uptime := time.Since(s.openedAt)
	if !connected && !closedAt.IsZero() {
		uptime = closedAt.Sub(s.openedAt)
	}
	return SessionHealth{
		Connected:       connected,
		OpenedAt:        s.openedAt,
		Uptime:          uptime,
		LastRecvAt:      time.Unix(0, s.lastRecvNano.Load()),
		LastSendAt:      time.Unix(0, s.lastSendNano.Load()),
		FramesReceived:  s.framesReceived.Load(),
		TicksReceived:   s.ticksReceived.Load(),
		PumpsReceived:   s.pumpsReceived.Load(),
		KeepalivesRecv:  s.keepalivesRecv.Load(),
		KeepalivesSent:  s.keepalivesSent.Load(),
		SubscribedCount: subCount,
		DroppedEvents:   s.droppedEvents.Load(),
		NeedsResync:     s.needsResync.Load(),
		DisconnectClass: discCls,
		DisconnectErr:   discErr,
	}
}

// Subscribe incrementally and idempotently subscribes to real-time quotes via Type 0x69.
// When cross-currency conversion symbols are present in the catalog, they are also
// subscribed automatically to keep rateProfit live.
func (s *Session) Subscribe(ctx context.Context, symbols []string) error {
	if len(symbols) == 0 {
		return nil
	}
	if s.disconnected.Load() {
		return s.closedErr()
	}

	reqIDs, reqNames, err := s.state.resolveSubscriptions(symbols)
	if err != nil {
		return err
	}
	if len(reqIDs) == 0 {
		return nil
	}

	s.subOpMu.Lock()
	defer s.subOpMu.Unlock()

	// Idempotent check: skip wire round-trip if every resolved symbol is already subscribed.
	s.subMu.RLock()
	allPresent := true
	for _, id := range reqIDs {
		if _, ok := s.subscribed[id]; !ok {
			allPresent = false
			break
		}
	}
	if allPresent {
		s.subMu.RUnlock()
		return nil
	}

	merged := make(map[uint32]string, len(s.subscribed)+len(reqIDs))
	for id, name := range s.subscribed {
		merged[id] = name
	}
	s.subMu.RUnlock()
	for i, id := range reqIDs {
		merged[id] = reqNames[i]
	}
	sendIDs := make([]uint32, 0, len(merged))
	for id := range merged {
		sendIDs = append(sendIDs, id)
	}
	slices.Sort(sendIDs)

	waiter := &subWaiter{ch: make(chan subAckResult, 1)}
	payload := protocol.BuildSubscribeQuotesPayload(sendIDs)
	_, err = s.writer.SendFrame(protocol.TypeSubscribeQuotes, payload, func(_ uint16) {
		s.waiterMu.Lock()
		s.subWaiters = append(s.subWaiters, waiter)
		s.waiterMu.Unlock()
	})
	if err != nil {
		s.removeSubWaiter(waiter)
		classified := sessionProtocolErrorForPhase(ctx, "subscribe_write", err)
		s.fail(classified)
		return classified
	}
	s.lastSendNano.Store(time.Now().UnixNano())

	select {
	case res := <-waiter.ch:
		if res.err != nil {
			return res.err
		}
		if res.ack.Status != 0 {
			return &classifiedError{sentinel: ErrRejected, netClass: NetErrProtocolMismatch, detail: "subscribe_rejected"}
		}
		acked := make(map[uint32]struct{}, len(res.ack.Entries))
		for _, entry := range res.ack.Entries {
			acked[entry.SymbolID] = struct{}{}
		}
		for _, id := range reqIDs {
			if _, ok := acked[id]; !ok {
				return &classifiedError{sentinel: ErrProtocol, netClass: NetErrProtocolMismatch, detail: "subscribe_symbol_missing"}
			}
		}
		s.subMu.Lock()
		for id, name := range merged {
			if _, ok := acked[id]; ok {
				s.subscribed[id] = name
			}
		}
		s.subMu.Unlock()
		return nil
	case <-ctx.Done():
		// Leave waiter in FIFO marked canceled so the late server 0x69 ack
		// consumes this slot instead of mis-matching a subsequent Subscribe.
		waiter.canceled.Store(true)
		return ctx.Err()
	case <-s.doneCh:
		return s.closedErr()
	}
}

// FetchHistory executes a Type 0x65 deal history query multiplexed on the same
// live connection without interrupting real-time quotes or pumping streams.
func (s *Session) FetchHistory(ctx context.Context, window HistoryRange) (HistoryResult, error) {
	if window.Start >= window.End || window.End > 1<<31-1 {
		return HistoryResult{}, ErrConfig
	}
	if s.disconnected.Load() {
		return HistoryResult{}, s.closedErr()
	}

	reqBody := protocol.BuildHistoryRequest(window.Start, window.End)
	ch := make(chan reqResult, 1)
	var registeredKey reqWaitKey

	seq, err := s.writer.SendFrame(protocol.TypeHistory, reqBody, func(allocated uint16) {
		registeredKey = reqWaitKey{msgType: protocol.TypeHistory, seq: allocated}
		s.waiterMu.Lock()
		s.reqWaiters[registeredKey] = ch
		s.waiterMu.Unlock()
	})
	if err != nil {
		s.removeReqWaiter(reqWaitKey{msgType: protocol.TypeHistory, seq: seq})
		classified := sessionProtocolErrorForPhase(ctx, string(HistoryDeals), err)
		s.fail(classified)
		return HistoryResult{}, classified
	}
	s.lastSendNano.Store(time.Now().UnixNano())

	select {
	case res := <-ch:
		if res.err != nil {
			return HistoryResult{}, res.err
		}
		deals, err := protocol.ParseHistoryReplyPayload(res.payload, s.login, window.Start, window.End)
		if err != nil {
			return HistoryResult{}, sessionProtocolErrorForPhase(ctx, string(HistoryDeals), err)
		}
		snap := s.state.snapshot()
		out := HistoryResult{
			Account: snap.Account,
			Deals:   make([]Deal, 0, len(deals)),
		}
		for _, d := range deals {
			out.Deals = append(out.Deals, dealFromProtocol(d))
		}
		return out, nil
	case <-ctx.Done():
		s.removeReqWaiter(registeredKey)
		return HistoryResult{}, ctx.Err()
	case <-s.doneCh:
		return HistoryResult{}, s.closedErr()
	}
}

// Close shuts down the session idempotently, closes the underlying socket,
// and waits for all internal goroutines to exit without leaks.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		s.stopDone()
		_ = s.conn.Close()
	})
	s.wg.Wait()
	return nil
}

func (s *Session) readLoop() {
	defer s.wg.Done()
	defer s.shutdown()

	for {
		if err := s.conn.SetReadDeadline(time.Now().Add(s.readIdleTimeout)); err != nil {
			if !s.closing.Load() {
				s.recordDisconnect(sessionProtocolErrorForPhase(context.Background(), "stream_read", err))
			}
			return
		}
		msg, err := s.demuxer.NextMessage(s.conn)
		s.framesReceived.Store(s.demuxer.FramesRead())
		if err != nil {
			if !s.closing.Load() {
				s.recordDisconnect(sessionProtocolErrorForPhase(context.Background(), "stream_read", err))
			}
			return
		}
		now := time.Now()
		s.lastRecvNano.Store(now.UnixNano())
		s.dispatchMessage(msg, now)
	}
}

func (s *Session) dispatchMessage(msg protocol.DemuxedMessage, receivedAt time.Time) {
	switch msg.Type {
	// Space B: server keepalive (0x0A)
	case protocol.TypeKeepalive:
		s.keepalivesRecv.Add(1)

	// Space A: client-request echoed Sequence (0x65, 0x0C)
	case protocol.TypeHistory, protocol.TypeInitialSync:
		key := reqWaitKey{msgType: msg.Type, seq: msg.Sequence}
		s.waiterMu.Lock()
		ch, ok := s.reqWaiters[key]
		if ok {
			delete(s.reqWaiters, key)
		}
		s.waiterMu.Unlock()
		if ok {
			ch <- reqResult{payload: msg.Payload}
		}

	// Space B: 0x69 subscription ack matched strictly by FIFO (NEVER sentSeq!)
	case protocol.TypeSubscribeQuotes:
		ack, err := protocol.ParseSubscribeQuotesAck(msg.Payload)
		var res subAckResult
		if err != nil {
			res.err = sessionProtocolErrorForPhase(context.Background(), "subscribe_ack", err)
		} else {
			res.ack = ack
		}
		s.waiterMu.Lock()
		var waiter *subWaiter
		if len(s.subWaiters) > 0 {
			waiter = s.subWaiters[0]
			s.subWaiters = s.subWaiters[1:]
		}
		s.waiterMu.Unlock()
		if waiter != nil && !waiter.canceled.Load() {
			waiter.ch <- res
		}

	// Space B: 0x33 initial quote snapshot
	case protocol.TypeQuoteSnapshot:
		records, err := protocol.DecodeQuoteSnapshot0x33(msg.Payload)
		if err != nil && len(records) == 0 {
			return
		}
		ticks, snap := s.state.applyQuoteSnapshots(records)
		if len(ticks) > 0 {
			s.ticksReceived.Add(uint64(len(ticks)))
			s.emitEvent(StreamEvent{
				Type:        EventTick,
				ReceivedAt:  receivedAt,
				Ticks:       ticks,
				Snapshot:    &snap,
				NeedsResync: s.needsResync.Load(),
			})
		}

	// Space B: 0x32 BitStream tick stream
	case protocol.TypeTickStream:
		records, err := protocol.DecodeTickStream0x32(msg.Payload)
		if err != nil {
			s.needsResync.Store(true)
			return
		}
		ticks, snap := s.state.applyTicks(records)
		if len(ticks) > 0 {
			s.ticksReceived.Add(uint64(len(ticks)))
			s.emitEvent(StreamEvent{
				Type:        EventTick,
				ReceivedAt:  receivedAt,
				Ticks:       ticks,
				Snapshot:    &snap,
				NeedsResync: s.needsResync.Load(),
			})
		}

	// Space C: 0x37 trade/order/position/account pumping
	case protocol.TypeTradePump:
		s.pumpsReceived.Add(1)
		pump, err := protocol.ParsePump0x37(msg.Payload, s.login)
		if err != nil {
			s.needsResync.Store(true)
			return
		}
		if pump.NeedsResync {
			s.needsResync.Store(true)
		}
		s.handlePumpMessage(pump, receivedAt)

	// Space C: mail/news notifications (safely consumed; InState already advanced)
	case protocol.TypeMailPump, protocol.TypeNewsPump:
		s.pumpsReceived.Add(1)
	}
}

func (s *Session) handlePumpMessage(pump *protocol.PumpMessage, receivedAt time.Time) {
	switch pump.Subtag {
	case protocol.PumpSubtagUsers:
		snap := s.state.applyAccountPump(pump.Account)
		s.emitEvent(StreamEvent{
			Type:        EventAccount,
			ReceivedAt:  receivedAt,
			Snapshot:    &snap,
			Subtag:      pump.Subtag,
			NeedsResync: s.needsResync.Load(),
		})
	case protocol.PumpSubtagOrders, protocol.PumpSubtagOrderHistory:
		snap := s.state.applyOrderPump(pump.Orders)
		s.emitEvent(StreamEvent{
			Type:        EventOrder,
			ReceivedAt:  receivedAt,
			Snapshot:    &snap,
			Subtag:      pump.Subtag,
			NeedsResync: s.needsResync.Load(),
		})
	case protocol.PumpSubtagDealsAndPositions:
		deal, snap := s.state.applyDealPositionPump(pump.DealPositions)
		s.emitEvent(StreamEvent{
			Type:        EventPosition,
			ReceivedAt:  receivedAt,
			Snapshot:    &snap,
			Deal:        deal,
			Subtag:      pump.Subtag,
			NeedsResync: s.needsResync.Load(),
		})
	default:
		if pump.ConfigInvalid {
			snap := s.state.snapshot()
			s.emitEvent(StreamEvent{
				Type:        EventConfigInvalid,
				ReceivedAt:  receivedAt,
				Snapshot:    &snap,
				Subtag:      pump.Subtag,
				NeedsResync: true,
			})
		}
	}
}

func (s *Session) keepaliveLoop() {
	defer s.wg.Done()

	kaTicker := time.NewTicker(s.keepaliveInterval)
	defer kaTicker.Stop()

	maintTicker := time.NewTicker(s.maintenanceInterval)
	defer maintTicker.Stop()

	for {
		select {
		case <-s.doneCh:
			return
		case <-kaTicker.C:
			if _, err := s.writer.SendKeepalive(); err != nil {
				if !s.closing.Load() {
					s.fail(sessionProtocolErrorForPhase(context.Background(), "keepalive_write", err))
				}
				return
			}
			s.lastSendNano.Store(time.Now().UnixNano())
			s.keepalivesSent.Add(1)
		case <-maintTicker.C:
			if _, err := s.writer.SendMaintenance(); err != nil {
				if !s.closing.Load() {
					s.fail(sessionProtocolErrorForPhase(context.Background(), "maint_write", err))
				}
				return
			}
			s.lastSendNano.Store(time.Now().UnixNano())
		}
	}
}

func (s *Session) emitEvent(ev StreamEvent) {
	select {
	case s.events <- ev:
		return
	default:
	}

	s.droppedEvents.Add(1)
	if ev.Type == EventTick {
		// Slow consumer: drop stale tick without blocking readLoop.
		// Session.Snapshot() always retains the latest merged quotes & PnL.
		return
	}

	// Never silently lose business pumping events or disconnect signals:
	// mark resync required, drop one buffered event to make room, and retry non-blocking.
	if ev.Type != EventDisconnected {
		s.needsResync.Store(true)
		ev.NeedsResync = true
	}
	select {
	case <-s.events:
	default:
	}
	select {
	case s.events <- ev:
	default:
	}
}

func (s *Session) recordDisconnect(err error) {
	if s.closing.Load() {
		return
	}
	s.errMu.Lock()
	if s.disconnectErr == nil && err != nil {
		s.disconnectErr = err
		s.disconnectCls = NetErrorClass(err)
	}
	if s.closedAt.IsZero() {
		s.closedAt = time.Now()
	}
	s.errMu.Unlock()
}

func (s *Session) fail(err error) {
	s.recordDisconnect(err)
	s.stopDone()
	_ = s.conn.Close()
}

func (s *Session) stopDone() {
	s.doneOnce.Do(func() {
		close(s.doneCh)
	})
}

func (s *Session) shutdown() {
	s.disconnected.Store(true)
	s.errMu.Lock()
	if s.closedAt.IsZero() {
		s.closedAt = time.Now()
	}
	discErr := s.disconnectErr
	discCls := s.disconnectCls
	s.errMu.Unlock()

	s.stopDone()
	_ = s.conn.Close()

	waitErr := discErr
	if waitErr == nil {
		waitErr = ErrConnection
	}
	s.waiterMu.Lock()
	for k, ch := range s.reqWaiters {
		ch <- reqResult{err: waitErr}
		delete(s.reqWaiters, k)
	}
	for _, w := range s.subWaiters {
		if !w.canceled.Load() {
			w.ch <- subAckResult{err: waitErr}
		}
	}
	s.subWaiters = nil
	s.waiterMu.Unlock()

	snap := s.state.snapshot()
	s.emitEvent(StreamEvent{
		Type:        EventDisconnected,
		ReceivedAt:  time.Now(),
		Snapshot:    &snap,
		NeedsResync: s.needsResync.Load(),
		NetErrClass: discCls,
		Detail:      ErrorDetail(discErr),
		Err:         discErr,
	})
	close(s.events)
}

func (s *Session) closedErr() error {
	if err := s.Err(); err != nil {
		return err
	}
	return ErrConnection
}

func (s *Session) removeReqWaiter(key reqWaitKey) {
	s.waiterMu.Lock()
	delete(s.reqWaiters, key)
	s.waiterMu.Unlock()
}

func (s *Session) removeSubWaiter(target *subWaiter) {
	s.waiterMu.Lock()
	for i, w := range s.subWaiters {
		if w == target {
			s.subWaiters = append(s.subWaiters[:i], s.subWaiters[i+1:]...)
			break
		}
	}
	s.waiterMu.Unlock()
}
