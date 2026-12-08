package mt4

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"portexa/mt4/internal/protocol"
)

const (
	defaultKeepaliveInterval = 20 * time.Second
	defaultReadIdleTimeout   = 40 * time.Second
	defaultCloseTimeout      = 400 * time.Millisecond
	defaultWriteTimeout      = 5 * time.Second
	defaultEventBufferSize   = 64
)

// Session maintains a single authenticated read-only MT4 long-lived connection
// after initial 0x10/0x08/0x0a/0x21/0x1e synchronization.
//
// Write-side commands (strictly limited to 0x96 subscribe, 0x02 keepalive, and
// 0x0d disconnect) are serialized through writeMu over the continuous Tx cipher.
// Read-side frames are decoded sequentially by one dedicated readLoop goroutine
// over the continuous Rx cipher. 0x1e is never re-sent on a streaming Session.
type Session struct {
	socket            net.Conn
	serverBuild       uint16
	tableCache        *TableCache
	keepaliveInterval time.Duration
	readIdleTimeout   time.Duration
	closeTimeout      time.Duration

	subMu       sync.Mutex
	writeMu     sync.Mutex
	tx          protocol.StreamState
	writeClosed bool

	// rx is owned exclusively by readLoop once OpenSession starts it.
	rx protocol.StreamState

	stateMu sync.RWMutex
	state   *sessionState

	healthMu       sync.RWMutex
	connected      bool
	openedAt       time.Time
	closedAt       time.Time
	lastInboundAt  time.Time
	lastOutboundAt time.Time
	ticksReceived  uint64
	tradeUpdates   uint64
	keepalivesRecv uint64
	keepalivesSent uint64
	droppedEvents  uint64
	disconnectErr  error
	disconnectCls  NetErrClass

	events        chan StreamEvent
	closing       atomic.Bool
	stopOnce      sync.Once
	stopCh        chan struct{}
	closeOnce     sync.Once
	closedDone    chan struct{}
	readDone      chan struct{}
	keepaliveDone chan struct{}
}

// OpenSession dials, authenticates, completes read-only initial synchronization
// (0x10/0x08/0x0a/0x21/0x1e with flags=2), and transitions directly into the
// continuous-stream push session without closing the TCP connection.
//
// ctx bounds the connect and initial sync phase only; once OpenSession returns,
// the session remains active until Close() is called or the stream disconnects.
func OpenSession(ctx context.Context, config Config, options SessionOptions) (*Session, error) {
	connectTimeout := options.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = sessionTimeout
	}
	keepaliveInterval := options.KeepaliveInterval
	if keepaliveInterval <= 0 {
		keepaliveInterval = defaultKeepaliveInterval
	}
	readIdleTimeout := options.ReadIdleTimeout
	if readIdleTimeout <= 0 {
		readIdleTimeout = defaultReadIdleTimeout
	}
	closeTimeout := options.CloseTimeout
	if closeTimeout <= 0 {
		closeTimeout = defaultCloseTimeout
	}
	eventBuf := options.EventBufferSize
	if eventBuf <= 0 {
		eventBuf = defaultEventBufferSize
	}

	syncOpts := Options{
		TableCache:  options.TableCache,
		DialTimeout: options.DialTimeout,
		OnPhase:     options.OnPhase,
	}
	conn, initial, rawSession, err := authenticateAndSync(ctx, config, syncOpts, connectTimeout)
	if err != nil {
		if conn != nil {
			conn.close()
		}
		return nil, err
	}
	socket, response, err := conn.detachForStreaming()
	if err != nil {
		return nil, err
	}
	state, err := newSessionState(initial, rawSession)
	if err != nil {
		_ = socket.Close()
		return nil, classifyError("stream", response.ServerBuild, err)
	}

	now := time.Now()
	s := &Session{
		socket:            socket,
		serverBuild:       response.ServerBuild,
		tableCache:        options.TableCache,
		keepaliveInterval: keepaliveInterval,
		readIdleTimeout:   readIdleTimeout,
		closeTimeout:      closeTimeout,
		tx:                response.Tx,
		rx:                response.Rx,
		state:             state,
		connected:         true,
		openedAt:          now,
		lastInboundAt:     now,
		lastOutboundAt:    now,
		events:            make(chan StreamEvent, eventBuf),
		stopCh:            make(chan struct{}),
		closedDone:        make(chan struct{}),
		readDone:          make(chan struct{}),
		keepaliveDone:     make(chan struct{}),
	}

	go s.readLoop()
	go s.keepaliveLoop()
	return s, nil
}

// Subscribe replaces the active server-side quote subscription list via 0x96,
// mapping symbol names to their verified ConSymbol +0x74 quote indices.
// Concurrent calls are serialized so local subscription state matches wire order.
func (s *Session) Subscribe(ctx context.Context, symbols []string) error {
	if s == nil {
		return &Error{Code: InvalidConfig, Operation: "subscribe", NetClass: NetErrOther}
	}
	s.subMu.Lock()
	defer s.subMu.Unlock()

	if err := ctx.Err(); err != nil {
		return classifyErrorWithRaw("subscribe", s.serverBuild, err, err, err)
	}

	s.stateMu.RLock()
	indices, err := s.state.resolveSymbolIndices(symbols)
	s.stateMu.RUnlock()
	if err != nil {
		code := InvalidConfig
		netCls := NetErrOther
		if errors.Is(err, protocol.ErrResourceLimit) {
			code = ResourceLimit
			netCls = NetErrProtocolParse
		}
		return &Error{Code: code, Operation: "subscribe", ServerBuild: s.serverBuild, NetClass: netCls, cause: err}
	}

	cmd, err := protocol.SubscribeQuotesCommand(indices)
	if err != nil {
		return classifyError("subscribe", s.serverBuild, err)
	}

	var prev map[uint16]bool
	var updated bool
	beforeWrite := func() {
		// Update local subscribed set under writeMu right before transmitting so
		// wire order and local state stay aligned and first-RTT ticks are kept.
		s.stateMu.Lock()
		prev = s.state.subscribedIndices
		s.state.setSubscribed(indices)
		s.stateMu.Unlock()
		updated = true
	}

	if err := s.sendCommandWithContext(ctx, "subscribe", cmd, beforeWrite); err != nil {
		if updated {
			s.stateMu.Lock()
			s.state.subscribedIndices = prev
			s.stateMu.Unlock()
		}
		return err
	}
	return nil
}

// ConversionSymbols returns a deduplicated list containing symbols plus any
// available broker FX conversion pairs needed to value cross-currency positions.
func (s *Session) ConversionSymbols(symbols []string) []string {
	if s == nil {
		return nil
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.state.conversionSymbols(symbols)
}

// Snapshot returns a consistent, deep-copied Result reflecting the initial sync,
// real-time 0x97 quote P/L recalculations, and incremental 0x9b trade updates.
func (s *Session) Snapshot() Result {
	if s == nil {
		return Result{}
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.state.snapshot()
}

// Quote returns the latest cached Quote (including Bid/Ask and DailyHigh/DailyLow)
// for a subscribed symbol.
func (s *Session) Quote(symbol string) (Quote, bool) {
	if s == nil {
		return Quote{}, false
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if q, ok := s.state.quotes[symbol]; ok {
		return q, true
	}
	if spec, ok := s.state.lookupSymbol(symbol); ok {
		q, exists := s.state.quotes[spec.Symbol]
		return q, exists
	}
	return Quote{}, false
}

// Events returns the read-only event stream channel. It is closed after the
// session disconnects or Close completes.
func (s *Session) Events() <-chan StreamEvent {
	if s == nil {
		return nil
	}
	return s.events
}

// Err returns the disconnect error if the session terminated unexpectedly, or
// nil while active or after a clean client-initiated Close().
func (s *Session) Err() error {
	if s == nil {
		return nil
	}
	s.healthMu.RLock()
	defer s.healthMu.RUnlock()
	return s.disconnectErr
}

// Health returns a thread-safe snapshot of session liveness and counters.
func (s *Session) Health() SessionHealth {
	if s == nil {
		return SessionHealth{}
	}
	s.stateMu.RLock()
	subCount := s.state.subscribedCount()
	s.stateMu.RUnlock()

	s.healthMu.RLock()
	defer s.healthMu.RUnlock()
	uptime := time.Since(s.openedAt)
	if !s.connected && !s.closedAt.IsZero() {
		uptime = s.closedAt.Sub(s.openedAt)
	}
	return SessionHealth{
		Connected:       s.connected,
		OpenedAt:        s.openedAt,
		Uptime:          uptime,
		LastInboundAt:   s.lastInboundAt,
		LastOutboundAt:  s.lastOutboundAt,
		TicksReceived:   s.ticksReceived,
		TradeUpdates:    s.tradeUpdates,
		KeepalivesRecv:  s.keepalivesRecv,
		KeepalivesSent:  s.keepalivesSent,
		SubscribedCount: subCount,
		DroppedEvents:   s.droppedEvents,
		DisconnectClass: s.disconnectCls,
		DisconnectErr:   s.disconnectErr,
	}
}

// Close sends a 0x0d graceful disconnect command, waits briefly (up to
// CloseTimeout, default 400ms) for the server's 0x0d echo without waiting
// indefinitely for TCP FIN, closes the socket, and joins all background goroutines.
// Close is safe for concurrent and repeated calls.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		defer close(s.closedDone)
		s.closing.Store(true)
		s.stopKeepalive()

		writeBudget := min(s.closeTimeout, 200*time.Millisecond)
		if writeBudget <= 0 {
			writeBudget = 200 * time.Millisecond
		}
		_ = s.sendDisconnect(writeBudget)

		timer := time.NewTimer(s.closeTimeout)
		select {
		case <-s.readDone:
		case <-timer.C:
		}
		timer.Stop()

		_ = s.socket.Close()
		<-s.readDone
		<-s.keepaliveDone
	})
	<-s.closedDone
	return nil
}

func (s *Session) stopKeepalive() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

func (s *Session) sendDisconnect(timeout time.Duration) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeClosed {
		return nil
	}
	s.writeClosed = true
	_ = s.socket.SetWriteDeadline(time.Now().Add(timeout))
	err := protocol.WriteCommand(s.socket, &s.tx, protocol.DisconnectCommand())
	_ = s.socket.SetWriteDeadline(time.Time{})
	if err == nil {
		s.healthMu.Lock()
		s.lastOutboundAt = time.Now()
		s.healthMu.Unlock()
	}
	return err
}

func (s *Session) sendCommandWithContext(ctx context.Context, operation string, cmd []byte, beforeWrite func()) error {
	if err := ctx.Err(); err != nil {
		return classifyErrorWithRaw(operation, s.serverBuild, err, err, err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeClosed || s.closing.Load() {
		return classifyError(operation, s.serverBuild, net.ErrClosed)
	}
	deadline := time.Now().Add(defaultWriteTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := s.socket.SetWriteDeadline(deadline); err != nil {
		classified := classifyError(operation, s.serverBuild, err)
		s.failTxLocked(classified)
		return classified
	}
	if beforeWrite != nil {
		beforeWrite()
	}
	err := protocol.WriteCommand(s.socket, &s.tx, cmd)
	_ = s.socket.SetWriteDeadline(time.Time{})
	if err != nil {
		ctxErr := ctx.Err()
		rawErr := err
		if ctxErr != nil {
			err = ctxErr
		}
		classified := classifyErrorWithRaw(operation, s.serverBuild, err, rawErr, ctxErr)
		// WriteCommand advances s.tx before writing to the socket; any non-guard
		// write error leaves the continuous Tx cipher stream potentially desynced,
		// so fail-closed immediately and tear down the session.
		if !errors.Is(rawErr, protocol.ErrReadOnlyCommand) {
			s.failTxLocked(classified)
		}
		return classified
	}
	now := time.Now()
	s.healthMu.Lock()
	s.lastOutboundAt = now
	if len(cmd) == 1 && cmd[0] == protocol.OpcodeKeepalive {
		s.keepalivesSent++
	}
	s.healthMu.Unlock()
	return nil
}

func (s *Session) failTxLocked(err error) {
	s.writeClosed = true
	if !s.closing.Load() {
		s.recordDisconnect(err)
		_ = s.socket.Close()
	}
}

func (s *Session) keepaliveLoop() {
	defer close(s.keepaliveDone)
	ticker := time.NewTicker(s.keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			if s.closing.Load() {
				return
			}
			if err := s.sendCommandWithContext(context.Background(), "keepalive", protocol.PingCommand(), nil); err != nil {
				return
			}
		}
	}
}

func (s *Session) readLoop() {
	defer func() {
		s.stopKeepalive()
		_ = s.socket.Close()
		s.finalizeDisconnect()
		close(s.events)
		close(s.readDone)
	}()

	lastInbound := time.Now()
	pingPending := false
	halfIdle := s.readIdleTimeout / 2
	if halfIdle <= 0 {
		halfIdle = s.readIdleTimeout
	}
	bodyTimeout := max(s.readIdleTimeout, time.Second)

	for {
		var deadline time.Time
		if !pingPending {
			deadline = lastInbound.Add(halfIdle)
		} else {
			deadline = lastInbound.Add(s.readIdleTimeout)
		}
		if err := s.socket.SetReadDeadline(deadline); err != nil {
			if !s.closing.Load() {
				s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			}
			return
		}

		// Read the leading opcode byte first so an idle timeout before any byte
		// arrives leaves Rx completely untouched and safe to probe with 0x02.
		opBuf, err := s.rx.Read(s.socket, 1)
		if err != nil {
			if s.closing.Load() {
				return
			}
			if isTimeoutError(err) {
				if !pingPending && time.Since(lastInbound) < s.readIdleTimeout {
					if sendErr := s.sendCommandWithContext(context.Background(), "keepalive", protocol.PingCommand(), nil); sendErr != nil {
						s.recordDisconnect(sendErr)
						return
					}
					pingPending = true
					continue
				}
				s.recordDisconnect(classifyError("stream", s.serverBuild, err))
				return
			}
			s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			return
		}

		// At least 1 byte has been consumed into Rx; any subsequent timeout is a
		// fatal mid-frame stall that cannot be recovered on this stream.
		if err := s.socket.SetReadDeadline(time.Now().Add(bodyTimeout)); err != nil {
			if !s.closing.Load() {
				s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			}
			return
		}
		frame, err := protocol.ReadPushFrameAfterOpcode(s.socket, &s.rx, opBuf[0])
		if err != nil {
			if !s.closing.Load() {
				s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			}
			return
		}

		now := time.Now()
		lastInbound = now
		pingPending = false
		s.healthMu.Lock()
		s.lastInboundAt = now
		s.healthMu.Unlock()

		if !s.handleFrame(frame, now) {
			return
		}
	}
}

func (s *Session) handleFrame(frame protocol.PushFrame, now time.Time) bool {
	switch frame.Opcode {
	case protocol.OpcodeKeepalive:
		s.healthMu.Lock()
		s.keepalivesRecv++
		s.healthMu.Unlock()
		return true

	case protocol.OpcodeDisconnect:
		if !s.closing.Load() {
			s.recordDisconnect(&Error{
				Code:        ConnectionFailed,
				Operation:   "stream",
				ServerBuild: s.serverBuild,
				NetClass:    NetErrEOF,
				cause:       io.EOF,
			})
		}
		return false

	case protocol.OpcodeTicks:
		s.stateMu.Lock()
		updated, acct, count := s.state.applyTicks(frame.Ticks)
		s.stateMu.Unlock()
		if count > 0 {
			s.healthMu.Lock()
			s.ticksReceived += count
			s.healthMu.Unlock()
		}
		if len(updated) > 0 {
			s.emitEvent(StreamEvent{
				Type:       EventTick,
				ReceivedAt: now,
				Ticks:      updated,
				Account:    acct,
			}, false)
		}
		return true

	case protocol.OpcodeTradeUpdates:
		s.stateMu.Lock()
		updates, acct, balanceChanged := s.state.applyTradeUpdates(frame.TradeUpdates)
		s.stateMu.Unlock()
		if len(updates) > 0 {
			s.healthMu.Lock()
			s.tradeUpdates += uint64(len(updates))
			s.healthMu.Unlock()
			s.emitEvent(StreamEvent{
				Type:         EventTrade,
				ReceivedAt:   now,
				TradeUpdates: updates,
				Account:      acct,
			}, true)
			if balanceChanged {
				acctCopy := *acct
				s.emitEvent(StreamEvent{
					Type:       EventAccount,
					ReceivedAt: now,
					Account:    &acctCopy,
				}, true)
			}
		}
		return true

	case protocol.OpcodeSymbolsUpdate:
		s.stateMu.Lock()
		err := s.state.applySymbolsUpdate(frame.SymbolsData)
		s.stateMu.Unlock()
		if err != nil {
			s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			return false
		}
		if s.tableCache != nil {
			s.tableCache.clearSymbols()
		}
		return true

	case protocol.OpcodeGroupsUpdate:
		s.stateMu.Lock()
		err := s.state.applyGroupsUpdate(frame.GroupsData)
		s.stateMu.Unlock()
		if err != nil {
			s.recordDisconnect(classifyError("stream", s.serverBuild, err))
			return false
		}
		return true

	case protocol.OpcodeRatesUpdate, protocol.OpcodeMail, protocol.OpcodeNews, protocol.OpcodeNewsBody:
		// Fully consumed from Rx to preserve stream alignment; no public state change.
		return true

	default:
		s.recordDisconnect(classifyError("stream", s.serverBuild, protocol.ErrUnsupportedProtocol))
		return false
	}
}

func (s *Session) recordDisconnect(err error) {
	if err == nil {
		return
	}
	s.healthMu.Lock()
	if s.disconnectErr == nil {
		s.disconnectErr = err
		s.disconnectCls = NetErrorClass(err)
	}
	s.healthMu.Unlock()
}

func (s *Session) finalizeDisconnect() {
	now := time.Now()
	s.healthMu.Lock()
	s.connected = false
	if s.closedAt.IsZero() {
		s.closedAt = now
	}
	err := s.disconnectErr
	cls := s.disconnectCls
	s.healthMu.Unlock()

	s.emitEvent(StreamEvent{
		Type:        EventDisconnected,
		ReceivedAt:  now,
		NetErrClass: cls,
		Err:         err,
	}, true)
}

func (s *Session) emitEvent(ev StreamEvent, prioritize bool) {
	select {
	case s.events <- ev:
		return
	default:
	}
	if prioritize {
		// Make room for terminal EventDisconnected without blocking readLoop.
		select {
		case <-s.events:
			s.healthMu.Lock()
			s.droppedEvents++
			s.healthMu.Unlock()
		default:
		}
		select {
		case s.events <- ev:
			return
		default:
		}
	}
	s.healthMu.Lock()
	s.droppedEvents++
	s.healthMu.Unlock()
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
