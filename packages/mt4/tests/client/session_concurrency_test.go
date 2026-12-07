package client_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"portexa/mt4"
	"portexa/mt4/internal/protocol"
	"portexa/mt4/tests/support"
)

func TestSessionConcurrentSubscribeSerializedWithWireOrder(t *testing.T) {
	var symbols []byte
	symNames := []string{"SYM0", "SYM1", "SYM2", "SYM3", "SYM4", "SYM5"}
	symIndices := []uint16{21, 32, 43, 54, 65, 76}
	for i, name := range symNames {
		symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
			Name: name, Currency: "EUR", Digits: 5, SymbolIndex: uint32(symIndices[i]), CountOriginal: uint32(i + 1),
			ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.00001,
		})...)
	}

	const workers = 6
	var mu sync.Mutex
	var lastWireIndices []uint16
	receivedAllSubs := make(chan struct{})
	readyToSendTicks := make(chan struct{})

	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		Handler: func(peer *support.StreamPeer) error {
			count := 0
			for count < workers {
				op, indices, err := peer.ReadClientCommand()
				if err != nil {
					return err
				}
				if op == protocol.OpcodeKeepalive {
					continue
				}
				if op != protocol.OpcodeSubscribe {
					return fmt.Errorf("expected 0x96, got 0x%02x", op)
				}
				mu.Lock()
				lastWireIndices = slices.Clone(indices)
				mu.Unlock()
				count++
			}
			close(receivedAllSubs)
			<-readyToSendTicks

			// Push a tick for every symbol; only the final wire subscription should pass.
			var batch []support.TickWire
			for _, idx := range symIndices {
				batch = append(batch, support.TickWire{SymbolIndex: idx, Time: 1700000500, Bid: 1.20000, Ask: 1.20020})
			}
			if err := peer.WritePush(support.EncodeTickBatch(batch)); err != nil {
				return err
			}
			op, _, err := peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeDisconnect {
				return err
			}
			return peer.WriteDisconnect()
		},
	})

	sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	// Fire 6 concurrent Subscribe calls with different symbol subsets.
	subsets := [][]string{
		{"SYM0"},
		{"SYM1", "SYM2"},
		{"SYM2", "SYM3", "SYM4"},
		{"SYM4", "SYM5"},
		{"SYM0", "SYM3"},
		{"SYM1", "SYM4", "SYM5"},
	}
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(sub []string) {
			defer wg.Done()
			if err := sess.Subscribe(context.Background(), sub); err != nil {
				errCh <- err
			}
		}(subsets[i])
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Subscribe failed: %v", err)
	}

	<-receivedAllSubs
	close(readyToSendTicks)

	ev := waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)
	var gotIndices []uint16
	for _, tk := range ev.Ticks {
		gotIndices = append(gotIndices, tk.SymbolIndex)
	}
	slices.Sort(gotIndices)

	mu.Lock()
	wantIndices := slices.Clone(lastWireIndices)
	mu.Unlock()
	if !slices.Equal(gotIndices, wantIndices) {
		t.Fatalf("local subscribed indices %v diverged from final wire 0x96 %v", gotIndices, wantIndices)
	}
	if sess.Health().SubscribedCount != len(wantIndices) {
		t.Fatalf("SubscribedCount = %d, want %d", sess.Health().SubscribedCount, len(wantIndices))
	}

	_ = sess.Close()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestSessionSubscribeWriteFailureClosesSession(t *testing.T) {
	// Create 512 symbols so each 0x96 frame is 1027 bytes and saturates the
	// loopback TCP send buffer quickly when the peer stops reading.
	const numSymbols = 512
	var symbols []byte
	names := make([]string, numSymbols)
	for i := range numSymbols {
		name := fmt.Sprintf("S%04d", i)
		names[i] = name
		symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
			Name: name, Currency: "EUR", Digits: 5, SymbolIndex: uint32(100 + i), CountOriginal: uint32(i + 1),
			ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.00001,
		})...)
	}

	releasePeer := make(chan struct{})
	defer close(releasePeer)
	addr, _ := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		Handler: func(peer *support.StreamPeer) error {
			// Intentionally stop reading after 0x1e so client writes hit TCP backpressure.
			<-releasePeer
			return nil
		},
	})

	sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
		KeepaliveInterval: 10 * time.Second,
		ReadIdleTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	var writeErr error
	for range 2000 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		err := sess.Subscribe(ctx, names)
		cancel()
		if err != nil {
			writeErr = err
			break
		}
	}
	if writeErr == nil {
		t.Fatal("expected Subscribe write failure on stalled peer")
	}
	if got := mt4.NetErrorClass(writeErr); got != mt4.NetErrWriteTimeout {
		t.Fatalf("Subscribe write error class = %q (err=%v), want %q", got, writeErr, mt4.NetErrWriteTimeout)
	}

	// Session must fail closed immediately so desynced s.tx can never be reused.
	ev := waitEvent(t, sess.Events(), mt4.EventDisconnected, 2*time.Second)
	if ev.NetErrClass != mt4.NetErrWriteTimeout {
		t.Fatalf("EventDisconnected NetErrClass = %q (err=%v), want %q", ev.NetErrClass, ev.Err, mt4.NetErrWriteTimeout)
	}
	if h := sess.Health(); h.Connected || h.DisconnectClass != mt4.NetErrWriteTimeout {
		t.Fatalf("unexpected health after Tx write failure: %+v", h)
	}
	if err := sess.Subscribe(context.Background(), names[:1]); err == nil {
		t.Fatal("subsequent Subscribe succeeded after Tx failure")
	}
}

func TestSessionSlowConsumerPreservesTradeAndAccountEvents(t *testing.T) {
	symbols := support.BuildSymbolRecord(support.SymbolFixture{
		Name: "EURUSD", Currency: "EUR", Digits: 5, SymbolIndex: 43, CountOriginal: 1,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.00001,
	})
	tradeOpen := support.BuildTradeRecord(support.TradeFixture{
		Ticket: 701, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 100,
		OpenTime: 1700000000, OpenPrice: 1.10000, ClosePrice: 1.10000, ConvRate: 1.0, MarginRate: 1.0,
	})

	allSent := make(chan struct{})
	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		InitialTrades:  tradeOpen,
		Handler: func(peer *support.StreamPeer) error {
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			// Flood 12 ticks into a 2-slot event buffer while consumer is idle.
			for i := range 12 {
				bid := float32(1.10000) + float32(i)*0.00010
				if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
					{SymbolIndex: 43, Time: uint32(1700000100 + i), Bid: bid, Ask: bid + 0.00020},
				})); err != nil {
					return err
				}
			}
			// Now push a real trade close (EventTrade + EventAccount) + trailing keepalive.
			tradeClosed := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 701, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 100,
				OpenTime: 1700000000, CloseTime: 1700000200, OpenPrice: 1.10000, ClosePrice: 1.10200,
				ConvRate: 1.0, Profit: 200.0, MarginRate: 1.0,
			})
			if err := peer.WritePush(support.EncodeTradeUpdates([]support.TradeUpdateWire{
				{HeaderID: 1, Action: 1, Balance: 1200.0, Credit: 0, Trade: tradeClosed},
			})); err != nil {
				return err
			}
			if err := peer.WriteKeepalive(); err != nil {
				return err
			}
			close(allSent)
			op, _, err := peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeDisconnect {
				return err
			}
			return peer.WriteDisconnect()
		},
	})

	sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
		EventBufferSize: 2,
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	if err := sess.Subscribe(context.Background(), []string{"EURUSD"}); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	<-allSent

	// Wait for trailing keepalive so we know ticks + 0x9b have all been processed.
	deadline := time.Now().Add(2 * time.Second)
	for sess.Health().KeepalivesRecv == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// Drain the 2 buffered events BEFORE closing; both EventTrade and EventAccount must be preserved!
	ev1 := <-sess.Events()
	ev2 := <-sess.Events()
	if ev1.Type != mt4.EventTrade || ev2.Type != mt4.EventAccount {
		t.Fatalf("expected [EventTrade, EventAccount] preserved under slow consumer, got [%s, %s]", ev1.Type, ev2.Type)
	}
	if ev2.Account == nil || ev2.Account.Balance != 1200.0 {
		t.Fatalf("unexpected preserved EventAccount: %+v", ev2)
	}
	if sess.Health().DroppedEvents == 0 {
		t.Fatal("expected dropped tick events counter > 0")
	}

	_ = sess.Close()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}
