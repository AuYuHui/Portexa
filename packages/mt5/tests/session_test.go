package mt5_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"portexa/mt5"
	"portexa/mt5/internal/protocol"
)

type mockMT5Server struct {
	ln       net.Listener
	login    uint64
	pass     string
	currency string
	balance  float64
	specs    []mt5.SymbolSpec
	positions []mt5.Position

	mu          sync.Mutex
	conn        net.Conn
	inState     *protocol.RollingPayload
	outState    *protocol.RollingPayload
	spaceBSeq   uint16
	spaceCSeq   uint16
	subReqs     [][]uint32
	keepalives  atomic.Int32
	maintFrames atomic.Int32
	connCount   atomic.Int32
	onHistory   func(s *mockMT5Server, seq uint16, req []byte)
	onSubscribe func(s *mockMT5Server, ids []uint32)
	connClosed  chan struct{}
}

func newMockMT5Server(t *testing.T, login uint64, pass, currency string, balance float64, specs []mt5.SymbolSpec, positions []mt5.Position) *mockMT5Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mockMT5Server{
		ln:         ln,
		login:      login,
		pass:       pass,
		currency:   currency,
		balance:    balance,
		specs:      specs,
		positions:  positions,
		connClosed: make(chan struct{}),
	}
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.mu.Unlock()
	})
	return s
}

func (s *mockMT5Server) cfg() mt5.Config {
	addr := s.ln.Addr().(*net.TCPAddr)
	return mt5.Config{
		IPAddress: addr.IP.String(),
		Port:      addr.Port,
		Login:     s.login,
		Password:  s.pass,
		Server:    "Synthetic-MT5",
	}
}

func (s *mockMT5Server) buildSyncPayload(includeCatalog bool) []byte {
	var out []byte
	if includeCatalog {
		out = append(out, buildSyntheticCatalogSection(s.specs)...)
	}
	acctTag := len(out)
	out = append(out, make([]byte, 1+protocol.AccountRecordSize)...)
	out[acctTag] = protocol.AccountRecordTag
	acct := out[acctTag+1 : acctTag+1+protocol.AccountRecordSize]
	binary.LittleEndian.PutUint64(acct[0:8], s.login)
	binary.LittleEndian.PutUint32(acct[456:460], protocol.InvestorFlag)
	binary.LittleEndian.PutUint64(acct[1836:1844], math.Float64bits(s.balance))
	binary.LittleEndian.PutUint32(acct[2020:2024], 100)
	copy(acct[336:368], protocol.EncodeUTF16LE(s.currency))

	tradesHdr := make([]byte, 18)
	tradesHdr[0] = 0x1f
	tradesHdr[9] = 0x24
	binary.LittleEndian.PutUint32(tradesHdr[14:18], uint32(len(s.positions)))
	out = append(out, tradesHdr...)
	for _, pos := range s.positions {
		out = append(out, buildSyntheticPositionRow672(s.login, pos)...)
	}
	return out
}

func (s *mockMT5Server) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		attempt := s.connCount.Add(1)
		go s.handleConn(c, attempt)
	}
}

func (s *mockMT5Server) handleConn(c net.Conn, attempt int32) {
	closedCh := make(chan struct{})
	defer func() {
		_ = c.Close()
		close(closedCh)
		if attempt == 1 {
			select {
			case <-s.connClosed:
			default:
				close(s.connClosed)
			}
		}
	}()

	inState, outState, err := serveMT5Handshake(c, s.login, s.pass, false)
	if err != nil {
		return
	}
	hdr, err := protocol.ReadHeader(c)
	if err != nil {
		return
	}
	rawSync, err := protocol.ReadFramePayload(c, hdr.Length)
	if err != nil {
		return
	}
	reqPlain := inState.Decode(rawSync, false)
	tag07 := extractTLVField(reqPlain, 0x07)
	// Full catalog marker has zero timestamp prefix (bytes 0..8 all zero).
	includeCatalog := len(tag07) >= 8 && binary.LittleEndian.Uint64(tag07[:8]) == 0

	syncPayload := s.buildSyncPayload(includeCatalog)
	s.mu.Lock()
	s.conn = c
	s.inState = inState
	s.outState = outState
	s.spaceBSeq = 0
	s.spaceCSeq = 0
	encSync := s.outState.Encode(syncPayload)
	err = protocol.WriteFrame(c, protocol.FrameHeader{
		Type: protocol.TypeInitialSync, Length: uint32(len(encSync)), Sequence: hdr.Sequence, Flags: protocol.FlagFinal,
	}, encSync)
	s.mu.Unlock()
	if err != nil {
		return
	}

	for {
		h, err := protocol.ReadHeader(c)
		if err != nil {
			return
		}
		raw, err := protocol.ReadFramePayload(c, h.Length)
		if err != nil {
			return
		}
		var plain []byte
		if len(raw) > 0 {
			plain = inState.Decode(raw, h.Flags&protocol.FlagCompressed != 0)
		}

		switch h.Type {
		case protocol.TypeKeepalive:
			s.keepalives.Add(1)
		case protocol.TypeMaint1F:
			s.maintFrames.Add(1)
		case protocol.TypeSubscribeQuotes:
			if len(plain) < 5 {
				return
			}
			count := int(binary.LittleEndian.Uint32(plain[1:5]))
			ids := make([]uint32, count)
			for i := range count {
				ids[i] = binary.LittleEndian.Uint32(plain[5+i*4 : 9+i*4])
			}
			s.mu.Lock()
			s.subReqs = append(s.subReqs, ids)
			cb := s.onSubscribe
			s.mu.Unlock()
			if cb != nil {
				cb(s, ids)
			} else {
				_ = s.sendSubscribeAckSpaceB(ids, 0)
			}
		case protocol.TypeHistory:
			s.mu.Lock()
			cb := s.onHistory
			s.mu.Unlock()
			if cb != nil {
				cb(s, h.Sequence, plain)
			}
		}
	}
}

func (s *mockMT5Server) sendFrame(msgType uint8, seq uint16, flags uint16, plain []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return errors.New("no connection")
	}
	var payload []byte
	if len(plain) > 0 {
		payload = s.outState.Encode(plain)
	}
	return protocol.WriteFrame(s.conn, protocol.FrameHeader{
		Type: msgType, Length: uint32(len(payload)), Sequence: seq, Flags: flags,
	}, payload)
}

func (s *mockMT5Server) nextSpaceB() uint16 {
	s.mu.Lock()
	s.spaceBSeq++
	seq := s.spaceBSeq
	s.mu.Unlock()
	return seq
}

func (s *mockMT5Server) nextSpaceC() uint16 {
	s.mu.Lock()
	s.spaceCSeq++
	seq := s.spaceCSeq
	s.mu.Unlock()
	return seq
}

// Sends 0x69 ack in Space B (seq=1, NOT client's sentSeq!).
func (s *mockMT5Server) sendSubscribeAckSpaceB(ids []uint32, status uint32) error {
	ack := make([]byte, 9+len(ids)*8)
	binary.LittleEndian.PutUint32(ack[0:4], status)
	ack[4] = protocol.SubscribeQuotesSubtag
	binary.LittleEndian.PutUint32(ack[5:9], uint32(len(ids)))
	for i, id := range ids {
		binary.LittleEndian.PutUint32(ack[9+i*8:13+i*8], id)
		binary.LittleEndian.PutUint32(ack[13+i*8:17+i*8], 0x000a0200)
	}
	return s.sendFrame(protocol.TypeSubscribeQuotes, s.nextSpaceB(), protocol.FlagFinal, ack)
}

func (s *mockMT5Server) sendKeepaliveSpaceB() error {
	return s.sendFrame(protocol.TypeKeepalive, s.nextSpaceB(), protocol.FlagFinal, nil)
}

func (s *mockMT5Server) sendQuoteSnapshotSpaceB(recs []protocol.QuoteSnapshotRecord) error {
	p, err := protocol.EncodeQuoteSnapshot0x33(recs)
	if err != nil {
		return err
	}
	return s.sendFrame(protocol.TypeQuoteSnapshot, s.nextSpaceB(), protocol.FlagFinal, p)
}

func (s *mockMT5Server) sendTicksSpaceB(ticks []protocol.TickRecord) error {
	p, err := protocol.EncodeTickStream0x32(ticks)
	if err != nil {
		return err
	}
	return s.sendFrame(protocol.TypeTickStream, s.nextSpaceB(), protocol.FlagFinal, p)
}

func (s *mockMT5Server) sendPumpSpaceC(payload []byte) error {
	return s.sendFrame(protocol.TypeTradePump, s.nextSpaceC(), protocol.FlagFinal, payload)
}

func (s *mockMT5Server) sendMailSpaceC(payload []byte) error {
	return s.sendFrame(protocol.TypeMailPump, s.nextSpaceC(), protocol.FlagFinal, payload)
}

func waitEvent(t *testing.T, ch <-chan mt5.StreamEvent, want mt5.EventType) mt5.StreamEvent {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("events channel closed while waiting for %q", want)
			}
			if ev.Type == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q", want)
		}
	}
}

func TestSessionThreeSequenceSpacesInterleavedAndCacheReuse(t *testing.T) {
	protocol.SetChallengeOverride(func(_ []byte) (uint64, error) { return 0x1234567890ABCDEF, nil })
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(30001001)
	const pass = "Synthetic123!"
	specs := []mt5.SymbolSpec{
		{Symbol: "XAUUSD", SymbolID: 101, Digits: 2, Point: 0.01, Multiply: 100, ContractSize: 100, CalcMode: 4, CurrencyBase: "XAU", CurrencyProfit: "USD", CurrencyMargin: "XAU"},
		{Symbol: "EURUSD", SymbolID: 202, Digits: 5, Point: 0.00001, Multiply: 100000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "EUR", CurrencyProfit: "USD", CurrencyMargin: "EUR"},
	}
	initPositions := []mt5.Position{
		{
			ID: 5001, Identifier: 5001, NativeTicket: 5001, Symbol: "XAUUSD", Side: 0, Digits: 2,
			VolumeUnits: 10_000_000, OpenPrice: 2650.00, CurrentPrice: 2650.00, Profit: 0,
			RateProfit: 1.0, ContractSize: 100.0, CurrencyDigits: 2,
		},
	}

	srv := newMockMT5Server(t, login, pass, "USD", 10000.0, specs, initPositions)
	srv.onSubscribe = func(s *mockMT5Server, ids []uint32) {
		// 0x69 ack in Space B gets seq=1 (NOT client sentSeq=4!).
		_ = s.sendSubscribeAckSpaceB(ids, 0)
		// Immediately follow with 0x33 initial snapshot in Space B (seq=2).
		_ = s.sendQuoteSnapshotSpaceB([]protocol.QuoteSnapshotRecord{
			{SymbolID: 101, Mask: 0x0430003F, TimeSec: 1765000000, HasBid: true, HasAsk: true, BidRaw: 265100, AskRaw: 265120},
		})
	}

	var historyCalls atomic.Int32
	srv.onHistory = func(s *mockMT5Server, seq uint16, _ []byte) {
		call := historyCalls.Add(1)
		if call == 1 {
			// Split 0x65 reply across 3 fragments echoing client seq, interleaved with 0x32 ticks & 0x0A keepalive!
			row := historyTrade(login, 1_795_139_400_150)
			reply := historyReply(row)
			_ = s.sendFrame(protocol.TypeHistory, seq, 0, reply[:15])
			_ = s.sendKeepaliveSpaceB()
			_ = s.sendTicksSpaceB([]protocol.TickRecord{
				{SymbolID: 101, TimeSec: 1765000010, TimeMS: 1765000010100, Mask: 0xC1, HasBid: true, BidRaw: 265250},
			})
			_ = s.sendFrame(protocol.TypeHistory, seq, 0, reply[15:100])
			_ = s.sendFrame(protocol.TypeHistory, seq, protocol.FlagFinal, reply[100:])
		} else {
			// Second call: empty month group_mode=1 (21B verified live on Sample A).
			empty := historyReply(nil)[:21]
			binary.LittleEndian.PutUint32(empty[17:21], 1)
			_ = s.sendFrame(protocol.TypeHistory, seq, protocol.FlagFinal, empty)
		}
	}

	cache := mt5.NewMarketCache()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{
		Cache:             cache,
		KeepaliveInterval: 5 * time.Second,
		ReadIdleTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	if snap := sess.Snapshot(); snap.CatalogMode != mt5.CatalogModeFull || snap.Account.Balance != 10000.0 || len(snap.Positions) != 1 {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}
	if !cache.HasSymbolSpecs() {
		t.Fatal("MarketCache should be populated with SymbolSpecs after cold OpenSession")
	}

	// Subscribe XAUUSD (client seq=4, server acks seq=1 in Space B!).
	if err := sess.Subscribe(ctx, []string{"XAUUSD"}); err != nil {
		t.Fatalf("Subscribe XAUUSD failed: %v", err)
	}
	evSnap := waitEvent(t, sess.Events(), mt5.EventTick)
	if len(evSnap.Ticks) != 1 || evSnap.Ticks[0].Bid != 2651.00 || evSnap.Ticks[0].Ask != 2651.20 {
		t.Fatalf("unexpected 0x33 tick: %+v", evSnap.Ticks)
	}
	if evSnap.Snapshot.Positions[0].Profit != 10.00 {
		t.Fatalf("expected recalculated Profit=10.00 from 0x33, got %v", evSnap.Snapshot.Positions[0].Profit)
	}

	// Idempotent re-subscribe must NOT send another 0x69 frame.
	if err := sess.Subscribe(ctx, []string{"XAUUSD"}); err != nil {
		t.Fatalf("idempotent Subscribe failed: %v", err)
	}
	srv.mu.Lock()
	subCountBefore := len(srv.subReqs)
	srv.mu.Unlock()
	if subCountBefore != 1 {
		t.Fatalf("expected 1 wire 0x69 request, got %d", subCountBefore)
	}

	// Incremental subscribe adds EURUSD -> sends merged sorted [101, 202].
	if err := sess.Subscribe(ctx, []string{"EURUSD"}); err != nil {
		t.Fatalf("incremental Subscribe EURUSD failed: %v", err)
	}
	// Drain the 0x33 quote snapshot emitted by srv.onSubscribe for the second subscribe.
	_ = waitEvent(t, sess.Events(), mt5.EventTick)
	srv.mu.Lock()
	lastSub := srv.subReqs[len(srv.subReqs)-1]
	srv.mu.Unlock()
	if len(lastSub) != 2 || lastSub[0] != 101 || lastSub[1] != 202 {
		t.Fatalf("expected merged sorted [101 202], got %v", lastSub)
	}

	// Multi-tick 0x32 partial merge: 0xc1 (Bid only), 0xc2 (Ask only), 0xc0 (metadata only).
	_ = srv.sendTicksSpaceB([]protocol.TickRecord{
		{SymbolID: 101, TimeSec: 1765000001, TimeMS: 1765000001100, Mask: 0xC1, HasBid: true, BidRaw: 265200},
		{SymbolID: 101, TimeSec: 1765000001, TimeMS: 1765000001200, Mask: 0xC2, HasAsk: true, AskRaw: 265235},
		{SymbolID: 101, TimeSec: 1765000001, TimeMS: 1765000001300, Mask: 0xC0, Field44: 55},
	})
	evTicks := waitEvent(t, sess.Events(), mt5.EventTick)
	if len(evTicks.Ticks) != 3 {
		t.Fatalf("expected 3 packed ticks, got %d", len(evTicks.Ticks))
	}
	// Tick 0 (0xc1): updated Bid=2652.00, preserved Ask=2651.20!
	if evTicks.Ticks[0].Bid != 2652.00 || evTicks.Ticks[0].Ask != 2651.20 || !evTicks.Ticks[0].HasBid || evTicks.Ticks[0].HasAsk {
		t.Fatalf("0xc1 partial merge broken: %+v", evTicks.Ticks[0])
	}
	// Tick 1 (0xc2): preserved Bid=2652.00, updated Ask=2652.35!
	if evTicks.Ticks[1].Bid != 2652.00 || evTicks.Ticks[1].Ask != 2652.35 || evTicks.Ticks[1].HasBid || !evTicks.Ticks[1].HasAsk {
		t.Fatalf("0xc2 partial merge broken: %+v", evTicks.Ticks[1])
	}
	// Tick 2 (0xc0): preserved BOTH Bid=2652.00 and Ask=2652.35!
	if evTicks.Ticks[2].Bid != 2652.00 || evTicks.Ticks[2].Ask != 2652.35 || evTicks.Ticks[2].HasBid || evTicks.Ticks[2].HasAsk {
		t.Fatalf("0xc0 partial merge broken: %+v", evTicks.Ticks[2])
	}

	// Space C Pumping: 0x13 account, 0x1F order add, 0x20 order remove, 0x21 deal+position, 0x36 mail.
	_ = srv.sendMailSpaceC([]byte("synthetic-mail-notice"))
	_ = srv.sendPumpSpaceC(buildPump0x13Payload(login, 10500.25, 250.0, 200, "USD"))
	evAcct := waitEvent(t, sess.Events(), mt5.EventAccount)
	if evAcct.Snapshot.Account.Balance != 10500.25 || evAcct.Snapshot.Account.Credit != 250.0 || evAcct.Snapshot.Account.Leverage != 200 {
		t.Fatalf("0x13 account update mismatch: %+v", evAcct.Snapshot.Account)
	}

	ord := mt5.PendingOrder{Ticket: 8801, Symbol: "EURUSD", Type: 2, Digits: 5, SetupTime: 1765000005, RemainingVolumeUnits: 5_000_000, Price: 1.07500}
	_ = srv.sendPumpSpaceC(buildPumpOrderPayload(protocol.PumpSubtagOrders, login, ord))
	evOrdAdd := waitEvent(t, sess.Events(), mt5.EventOrder)
	if len(evOrdAdd.Snapshot.Orders) != 1 || evOrdAdd.Snapshot.Orders[0].Ticket != 8801 {
		t.Fatalf("0x1F order add mismatch: %+v", evOrdAdd.Snapshot.Orders)
	}
	_ = srv.sendPumpSpaceC(buildPumpOrderPayload(protocol.PumpSubtagOrderHistory, login, ord))
	evOrdDel := waitEvent(t, sess.Events(), mt5.EventOrder)
	if len(evOrdDel.Snapshot.Orders) != 0 {
		t.Fatalf("0x20 order removal failed: %+v", evOrdDel.Snapshot.Orders)
	}

	// 0x21 deal+position (1765B) adding second position #5002.
	newPos := mt5.Position{
		ID: 5002, Identifier: 5002, NativeTicket: 5002, Symbol: "XAUUSD", Side: 1, Digits: 2,
		VolumeUnits: 5_000_000, OpenPrice: 2655.00, CurrentPrice: 2652.35, Profit: 13.25,
		RateProfit: 1.0, ContractSize: 100.0, CurrencyDigits: 2,
	}
	_ = srv.sendPumpSpaceC(buildPump0x21Payload(login, historyTrade(login, 1765000020123), buildSyntheticPositionRow672(login, newPos)))
	evPos := waitEvent(t, sess.Events(), mt5.EventPosition)
	if evPos.Deal == nil || evPos.Deal.Ticket != 2001 || len(evPos.Snapshot.Positions) != 2 {
		t.Fatalf("0x21 deal+position mismatch: deal=%+v positions=%d", evPos.Deal, len(evPos.Snapshot.Positions))
	}

	// 0x21 closing position #5002 (zeroed position block + EntryOut deal pointing to Position=5002).
	closeDeal := historyTrade(login, 1765000025000)
	binary.LittleEndian.PutUint64(closeDeal[0:8], 2099)     // distinct deal ticket
	binary.LittleEndian.PutUint32(closeDeal[188:192], 1)    // EntryOut
	binary.LittleEndian.PutUint64(closeDeal[288:296], 5002) // closed position ID
	_ = srv.sendPumpSpaceC(buildPump0x21Payload(login, closeDeal, nil))
	evClose := waitEvent(t, sess.Events(), mt5.EventPosition)
	if len(evClose.Snapshot.Positions) != 1 || evClose.Snapshot.Positions[0].Identifier != 5001 {
		t.Fatalf("0x21 close position failed: positions=%+v", evClose.Snapshot.Positions)
	}

	// Multiplexed 0x65 FetchHistory (3 fragments interleaved with 0x32 tick & 0x0A keepalive).
	hRes, err := sess.FetchHistory(ctx, mt5.HistoryRange{Start: 1_795_132_800, End: 1_795_219_200})
	if err != nil || len(hRes.Deals) != 1 || hRes.Deals[0].Ticket != 2001 {
		t.Fatalf("multiplexed FetchHistory failed: deals=%+v err=%v", hRes.Deals, err)
	}
	// Empty window group_mode=1 must also succeed cleanly.
	hEmpty, err := sess.FetchHistory(ctx, mt5.HistoryRange{Start: 1_795_219_200, End: 1_795_305_600})
	if err != nil || len(hEmpty.Deals) != 0 {
		t.Fatalf("empty group_mode=1 FetchHistory failed: deals=%+v err=%v", hEmpty.Deals, err)
	}

	health := sess.Health()
	if !health.Connected || health.KeepalivesRecv < 1 || health.PumpsReceived < 5 || health.TicksReceived < 5 || health.SubscribedCount != 2 {
		t.Fatalf("unexpected SessionHealth: %+v", health)
	}
	_ = sess.Close()

	// Reconnect using warm MarketCache: must run in CatalogModeCached without downloading full catalog,
	// yet still resolve XAUUSD symbol_id from cached SymbolSpecs!
	sess2, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{Cache: cache})
	if err != nil {
		t.Fatalf("warm OpenSession failed: %v", err)
	}
	defer sess2.Close()
	if sess2.Snapshot().CatalogMode != mt5.CatalogModeCached {
		t.Fatalf("expected CatalogModeCached on warm reconnect, got %q", sess2.Snapshot().CatalogMode)
	}
	if err := sess2.Subscribe(ctx, []string{"XAUUSD"}); err != nil {
		t.Fatalf("warm Subscribe using cached SymbolSpecs failed: %v", err)
	}
}

func TestSessionFloatingPnLUSDUSCCrossCurrency(t *testing.T) {
	protocol.SetChallengeOverride(func(_ []byte) (uint64, error) { return 0x1234567890ABCDEF, nil })
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(30002002)
	const pass = "Synthetic123!"

	// Subtest 1: USC Cent account (100x rateProfit) with Buy (Bid) and Sell (Ask).
	t.Run("USC_100x_BuyAndSell", func(t *testing.T) {
		specs := []mt5.SymbolSpec{
			{Symbol: "XAUUSDc", SymbolID: 301, Digits: 2, Point: 0.01, Multiply: 100, ContractSize: 100, CalcMode: 4, CurrencyBase: "XAU", CurrencyProfit: "USD", CurrencyMargin: "XAU"},
		}
		positions := []mt5.Position{
			// Buy 0.01 lot @ 2650.00 -> at Bid=2651.23: (1.23)*0.01*100*100 = 123.00 USC
			{ID: 1, Identifier: 1, NativeTicket: 1, Symbol: "XAUUSDc", Side: 0, Digits: 2, VolumeUnits: 1_000_000, OpenPrice: 2650.00, CurrentPrice: 2650.00, RateProfit: 100.0, ContractSize: 100.0, CurrencyDigits: 2},
			// Sell 0.02 lot @ 2650.00 -> at Ask=2649.50: (+0.50)*0.02*100*100 = 100.00 USC
			{ID: 2, Identifier: 2, NativeTicket: 2, Symbol: "XAUUSDc", Side: 1, Digits: 2, VolumeUnits: 2_000_000, OpenPrice: 2650.00, CurrentPrice: 2650.00, RateProfit: 100.0, ContractSize: 100.0, CurrencyDigits: 2},
		}
		srv := newMockMT5Server(t, login, pass, "USC", 50000.0, specs, positions)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Subscribe(ctx, []string{"XAUUSDc"}); err != nil {
			t.Fatal(err)
		}
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 301, TimeSec: 1765000100, TimeMS: 1765000100000, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: 265123, AskRaw: 264950},
		})
		ev := waitEvent(t, sess.Events(), mt5.EventTick)
		if ev.Snapshot.Positions[0].CurrentPrice != 2651.23 || ev.Snapshot.Positions[0].Profit != 123.00 {
			t.Fatalf("Buy USC PnL mismatch: %+v", ev.Snapshot.Positions[0])
		}
		if ev.Snapshot.Positions[1].CurrentPrice != 2649.50 || ev.Snapshot.Positions[1].Profit != 100.00 {
			t.Fatalf("Sell USC PnL mismatch: %+v", ev.Snapshot.Positions[1])
		}
	})

	// Subtest 2: Cross-currency EURJPY on USD account auto-subscribing USDJPY to refresh rateProfit.
	t.Run("CrossCurrency_AutoSubscribeAndRefreshRate", func(t *testing.T) {
		specs := []mt5.SymbolSpec{
			{Symbol: "EURJPY", SymbolID: 401, Digits: 3, Point: 0.001, Multiply: 1000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "EUR", CurrencyProfit: "JPY", CurrencyMargin: "EUR"},
			{Symbol: "USDJPY", SymbolID: 402, Digits: 3, Point: 0.001, Multiply: 1000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "USD", CurrencyProfit: "JPY", CurrencyMargin: "USD"},
		}
		positions := []mt5.Position{
			// Buy 0.10 lot EURJPY @ 160.000, initial rateProfit=1/150.0
			{ID: 10, Identifier: 10, NativeTicket: 10, Symbol: "EURJPY", Side: 0, Digits: 3, VolumeUnits: 10_000_000, OpenPrice: 160.000, CurrentPrice: 160.000, RateProfit: 1.0 / 150.0, ContractSize: 100000.0, CurrencyDigits: 2},
		}
		srv := newMockMT5Server(t, login, pass, "USD", 10000.0, specs, positions)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		// Subscribe EURJPY -> must auto-subscribe USDJPY (402) too!
		if err := sess.Subscribe(ctx, []string{"EURJPY"}); err != nil {
			t.Fatal(err)
		}
		if got := sess.SubscribedSymbols(); len(got) != 2 || got[0] != "EURJPY" || got[1] != "USDJPY" {
			t.Fatalf("expected auto-subscribed [EURJPY USDJPY], got %v", got)
		}

		// 1. Tick EURJPY Bid=161.500 (profit=+15,000 JPY) before USDJPY tick: uses initial rateProfit=1/150 -> $100.00.
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 401, TimeSec: 1765000200, TimeMS: 1765000200000, Mask: 0xC1, HasBid: true, BidRaw: 161500},
		})
		ev1 := waitEvent(t, sess.Events(), mt5.EventTick)
		if ev1.Snapshot.Positions[0].Profit != 100.00 {
			t.Fatalf("initial cross-currency PnL = %v, want 100.00", ev1.Snapshot.Positions[0].Profit)
		}

		// 2. Tick USDJPY Ask=160.000: positive profit converts at 1/Ask = 1/160 -> 15,000 / 160 = $93.75!
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 402, TimeSec: 1765000201, TimeMS: 1765000201000, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: 159980, AskRaw: 160000},
		})
		ev2 := waitEvent(t, sess.Events(), mt5.EventTick)
		if ev2.Snapshot.Positions[0].Profit != 93.75 {
			t.Fatalf("refreshed cross-currency PnL = %v, want 93.75", ev2.Snapshot.Positions[0].Profit)
		}
	})

	// Subtest 3: Cent broker reporting empty/USD AccountRecord.Currency preserves 100x scale on cross-currency ticks,
	// and ticks on one symbol never overwrite server-authoritative Profit on an unquoted position.
	t.Run("CentAccountReportedAsUSD_AndUnquotedPreserved", func(t *testing.T) {
		specs := []mt5.SymbolSpec{
			{Symbol: "EURJPY.c", SymbolID: 411, Digits: 3, Point: 0.001, Multiply: 1000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "EUR", CurrencyProfit: "JPY", CurrencyMargin: "EUR"},
			{Symbol: "USDJPY.c", SymbolID: 412, Digits: 3, Point: 0.001, Multiply: 1000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "USD", CurrencyProfit: "JPY", CurrencyMargin: "USD"},
			{Symbol: "UNQUOTED.c", SymbolID: 413, Digits: 2, Point: 0.01, Multiply: 100, ContractSize: 10, CalcMode: 4, CurrencyBase: "XAG", CurrencyProfit: "USD", CurrencyMargin: "XAG"},
		}
		positions := []mt5.Position{
			// Buy 0.01 lot EURJPY.c @ 160.000, server RateProfit = 100/150 (cent-scaled despite Currency=="")
			{ID: 21, Identifier: 21, NativeTicket: 21, Symbol: "EURJPY.c", Side: 0, Digits: 3, VolumeUnits: 1_000_000, OpenPrice: 160.000, CurrentPrice: 160.000, RateProfit: 100.0 / 150.0, ContractSize: 100000.0, CurrencyDigits: 2},
			// Unquoted position with server-authoritative Profit = -42.50
			{ID: 22, Identifier: 22, NativeTicket: 22, Symbol: "UNQUOTED.c", Side: 1, Digits: 2, VolumeUnits: 1_000_000, OpenPrice: 30.00, CurrentPrice: 30.00, Profit: -42.50, Swap: -1.25, RateProfit: 100.0, ContractSize: 10.0, CurrencyDigits: 2},
		}
		srv := newMockMT5Server(t, login, pass, "", 50000.0, specs, positions)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Subscribe(ctx, []string{"EURJPY.c"}); err != nil {
			t.Fatal(err)
		}

		// Tick EURJPY.c Bid=161.500 (+1,500 JPY) and USDJPY.c Ask=160.000 -> 1500 * (100/160) = 937.50 USC.
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 411, TimeSec: 1765000300, TimeMS: 1765000300000, Mask: 0xC1, HasBid: true, BidRaw: 161500},
			{SymbolID: 412, TimeSec: 1765000300, TimeMS: 1765000300000, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: 159980, AskRaw: 160000},
		})
		ev := waitEvent(t, sess.Events(), mt5.EventTick)
		if ev.Snapshot.Positions[0].Profit != 937.50 {
			t.Fatalf("cent cross-currency PnL = %v, want 937.50", ev.Snapshot.Positions[0].Profit)
		}
		if ev.Snapshot.Positions[1].Profit != -42.50 || ev.Snapshot.Positions[1].Swap != -1.25 {
			t.Fatalf("unquoted position overwritten: %+v", ev.Snapshot.Positions[1])
		}
	})

	// Subtest 4: 0x37(0x21) full close with partially cleared position block (login intact, symbol/vol zeroed)
	// must still remove the position using Deal.Position without leaving a ghost position.
	t.Run("Pump0x21_PartiallyClearedPositionBlockClosesCleanly", func(t *testing.T) {
		specs := []mt5.SymbolSpec{
			{Symbol: "XAUUSD.c", SymbolID: 421, Digits: 2, Point: 0.01, Multiply: 100, ContractSize: 1, CalcMode: 4, CurrencyBase: "XAU", CurrencyProfit: "USD", CurrencyMargin: "XAU"},
		}
		positions := []mt5.Position{
			{ID: 7001, Identifier: 7001, NativeTicket: 7001, Symbol: "XAUUSD.c", Side: 0, Digits: 2, VolumeUnits: 1_000_000, OpenPrice: 3750.00, CurrentPrice: 3751.00, Profit: 1.00, RateProfit: 100.0, ContractSize: 1.0, CurrencyDigits: 2},
		}
		srv := newMockMT5Server(t, login, pass, "USC", 50000.0, specs, positions)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		closeDeal := historyTrade(login, 1765000400500)
		binary.LittleEndian.PutUint64(closeDeal[0:8], 990001)
		binary.LittleEndian.PutUint32(closeDeal[184:188], 1) // DealSell
		binary.LittleEndian.PutUint32(closeDeal[188:192], 1) // EntryOut
		binary.LittleEndian.PutUint64(closeDeal[288:296], 7001)
		// Position block keeps login at +72, but symbol and volume are zeroed out.
		partialPos := make([]byte, 672)
		binary.LittleEndian.PutUint64(partialPos[72:80], login)
		_ = srv.sendPumpSpaceC(buildPump0x21Payload(login, closeDeal, partialPos))

		ev := waitEvent(t, sess.Events(), mt5.EventPosition)
		if len(ev.Snapshot.Positions) != 0 {
			t.Fatalf("expected closed position removed (no ghost), got %+v", ev.Snapshot.Positions)
		}
	})

	// Subtest 5: Standard USD account with USDJPY and unpopulated RateProfit=1.0
	// must NOT falsely trigger 100x cent scaling (1.0 / (1/160.672) = 160.672).
	t.Run("USD_USDJPY_IdentityRateProfitDoesNotFalseScale100x", func(t *testing.T) {
		specs := []mt5.SymbolSpec{
			{Symbol: "USDJPY", SymbolID: 431, Digits: 3, Point: 0.001, Multiply: 1000, ContractSize: 100000, CalcMode: 0, CurrencyBase: "USD", CurrencyProfit: "JPY", CurrencyMargin: "USD"},
		}
		positions := []mt5.Position{
			{ID: 8001, Identifier: 8001, NativeTicket: 8001, Symbol: "USDJPY", Side: 1, Digits: 3, VolumeUnits: 3_000_000, OpenPrice: 160.737, CurrentPrice: 160.737, RateProfit: 1.0, ContractSize: 100000.0, CurrencyDigits: 2},
		}
		srv := newMockMT5Server(t, login, pass, "USD", 514.32, specs, positions)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Subscribe(ctx, []string{"USDJPY"}); err != nil {
			t.Fatal(err)
		}
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 431, TimeSec: 1765000500, TimeMS: 1765000500000, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: 160661, AskRaw: 160672},
		})
		ev := waitEvent(t, sess.Events(), mt5.EventTick)
		if math.Abs(ev.Snapshot.Positions[0].Profit-1.21) > 1e-6 {
			t.Fatalf("USDJPY profit = %v, want 1.21 (rateProfit=%v)", ev.Snapshot.Positions[0].Profit, ev.Snapshot.Positions[0].RateProfit)
		}
	})
}

func TestSessionKeepaliveMaintenanceAndReadTimeout(t *testing.T) {
	protocol.SetChallengeOverride(func(_ []byte) (uint64, error) { return 0x1234567890ABCDEF, nil })
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(30003003)
	const pass = "Synthetic123!"
	srv := newMockMT5Server(t, login, pass, "USD", 5000.0, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{
		KeepaliveInterval:   35 * time.Millisecond,
		MaintenanceInterval: 80 * time.Millisecond,
		ReadIdleTimeout:     160 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Keep session alive for ~150ms by sending server 0x0A heartbeats every 50ms.
	for range 3 {
		time.Sleep(50 * time.Millisecond)
		if err := srv.sendKeepaliveSpaceB(); err != nil {
			t.Fatalf("sendKeepaliveSpaceB failed: %v", err)
		}
	}
	h := sess.Health()
	if !h.Connected || h.KeepalivesSent < 2 || h.KeepalivesRecv < 2 || srv.keepalives.Load() < 2 || srv.maintFrames.Load() < 1 {
		t.Fatalf("keepalive/maintenance check failed: health=%+v srvKA=%d srvMaint=%d", h, srv.keepalives.Load(), srv.maintFrames.Load())
	}

	// Now go silent on server -> session must detect ReadIdleTimeout and emit EventDisconnected.
	ev := waitEvent(t, sess.Events(), mt5.EventDisconnected)
	if ev.NetErrClass != mt5.NetErrReadTimeout || ev.Err == nil {
		t.Fatalf("expected NetErrReadTimeout disconnect, got class=%q err=%v", ev.NetErrClass, ev.Err)
	}
	// Events channel must close promptly after EventDisconnected.
	if _, ok := <-sess.Events(); ok {
		t.Fatal("expected Events() channel to be closed after EventDisconnected")
	}
	hAfter := sess.Health()
	if hAfter.Connected || hAfter.DisconnectClass != mt5.NetErrReadTimeout || sess.Err() == nil {
		t.Fatalf("unexpected disconnected health: %+v err=%v", hAfter, sess.Err())
	}
}

func TestSessionSlowConsumerConcurrentCloseAndZeroLeaks(t *testing.T) {
	protocol.SetChallengeOverride(func(_ []byte) (uint64, error) { return 0x1234567890ABCDEF, nil })
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(30004004)
	const pass = "Synthetic123!"
	specs := []mt5.SymbolSpec{
		{Symbol: "XAUUSD", SymbolID: 501, Digits: 2, Point: 0.01, Multiply: 100, ContractSize: 100, CalcMode: 4, CurrencyBase: "XAU", CurrencyProfit: "USD", CurrencyMargin: "XAU"},
	}
	srv := newMockMT5Server(t, login, pass, "USD", 1000.0, specs, nil)

	// Record goroutine baseline before opening session.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := mt5.OpenSession(ctx, srv.cfg(), mt5.SessionOptions{
		EventBuffer:       4,
		KeepaliveInterval: 5 * time.Second,
		ReadIdleTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Subscribe(ctx, []string{"XAUUSD"}); err != nil {
		t.Fatal(err)
	}

	// Flood 40 ticks + 1 account pump WITHOUT draining Events() (buffer=4).
	for i := range 40 {
		_ = srv.sendTicksSpaceB([]protocol.TickRecord{
			{SymbolID: 501, TimeSec: uint64(1765001000 + i), TimeMS: int64(1765001000+i) * 1000, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: uint64(265000 + i), AskRaw: uint64(265020 + i)},
		})
	}
	_ = srv.sendPumpSpaceC(buildPump0x13Payload(login, 9876.54, 0, 100, "USD"))

	// Wait until readLoop processes the final account pump (proving slow consumer did NOT block readLoop!).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sess.Snapshot().Account.Balance == 9876.54 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := sess.Snapshot().Account.Balance; got != 9876.54 {
		t.Fatalf("readLoop appears blocked by slow consumer: balance=%v want=9876.54", got)
	}
	h := sess.Health()
	if h.TicksReceived != 40 || h.DroppedEvents == 0 || !h.NeedsResync {
		t.Fatalf("expected backpressure telemetry (ticks=40, dropped>0, needsResync=true), got %+v", h)
	}

	// Concurrent Snapshot / Health / SubscribedSymbols / Close under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_ = sess.Snapshot()
				_ = sess.Health()
				_ = sess.SubscribedSymbols()
			}
			_ = sess.Close()
		}()
	}
	wg.Wait()

	// Server must observe socket close promptly (zero socket leak).
	select {
	case <-srv.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("server connection did not close after Session.Close()")
	}

	// Idempotent Close after close must succeed immediately.
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close returned error: %v", err)
	}

	// Verify no goroutines leaked from Session.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+2 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseGoroutines, after)
	}
}
