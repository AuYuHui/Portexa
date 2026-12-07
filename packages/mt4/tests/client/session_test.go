package client_test

import (
	"context"
	"crypto/md5"
	"errors"
	"math"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"portexa/mt4"
	"portexa/mt4/internal/protocol"
	"portexa/mt4/tests/support"
)

func waitEvent(t *testing.T, ch <-chan mt4.StreamEvent, want mt4.EventType, timeout time.Duration) mt4.StreamEvent {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("events channel closed before receiving %q", want)
			}
			if ev.Type == want {
				return ev
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for event %q", want)
		}
	}
}

func TestSessionIndexMappingReplacementAndInflightTolerance(t *testing.T) {
	// Deliberately make array index (0,1,2), +0x78 count_original (10,20,30),
	// and +0x74 symbol_index (43,65,99) completely distinct.
	var symbols []byte
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "EURUSD", Currency: "EUR", Digits: 5, SymbolIndex: 43, CountOriginal: 10,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.00001,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "XAUUSD", Currency: "XAU", Digits: 2, SymbolIndex: 65, CountOriginal: 20,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100, Point: 0.01,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "USDJPY", Currency: "USD", Digits: 3, SymbolIndex: 99, CountOriginal: 30,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.001,
	})...)

	cache := mt4.NewTableCache()
	if err := cache.SetSymbols(symbols); err != nil {
		t.Fatal(err)
	}
	symDigest := md5.Sum(symbols)

	var subHistory [][]uint16
	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		ExpectedSymbolsDigest: &symDigest,
		SymbolsUnchanged:      true,
		Handler: func(peer *support.StreamPeer) error {
			// Push an early in-flight tick for unsubscribed USDJPY (99) BEFORE 0x96 arrives.
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 99, Time: 1700000001, Bid: 160.500, Ask: 160.520},
			})); err != nil {
				return err
			}
			// Expect first 0x96 for EURUSD(43) + XAUUSD(65).
			op, idx1, err := peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			subHistory = append(subHistory, idx1)
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 43, Time: 1700000010, Bid: 1.08190, Ask: 1.08200},
				{SymbolIndex: 65, Time: 1700000010, Bid: 3770.10, Ask: 3770.40},
			})); err != nil {
				return err
			}
			// Expect replacement 0x96 for XAUUSD(65) only.
			op, idx2, err := peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			subHistory = append(subHistory, idx2)
			// Send stale in-flight EURUSD(43) + active XAUUSD(65).
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 43, Time: 1700000020, Bid: 1.09999, Ask: 1.10009},
				{SymbolIndex: 65, Time: 1700000020, Bid: 3772.50, Ask: 3772.80},
			})); err != nil {
				return err
			}
			// Wait for graceful 0x0d and echo it back without closing TCP.
			op, _, err = peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeDisconnect {
				return err
			}
			return peer.WriteDisconnect()
		},
	})

	// Cancel openCtx right after OpenSession returns to verify live session stays open!
	openCtx, cancelOpen := context.WithTimeout(context.Background(), 2*time.Second)
	var phases []mt4.Phase
	sess, err := mt4.OpenSession(openCtx, fixtureConfig(addr), mt4.SessionOptions{
		TableCache: cache,
		OnPhase:    func(ev mt4.PhaseEvent) { phases = append(phases, ev.Phase) },
	})
	cancelOpen()
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	initSnap := sess.Snapshot()
	if !initSnap.Symbols.CacheHit || initSnap.Symbols.Count != 3 || !initSnap.AccountRead {
		t.Fatalf("unexpected initial snapshot: %+v", initSnap)
	}
	if len(phases) == 0 {
		t.Fatal("OnPhase callback was not invoked")
	}

	if err := sess.Subscribe(context.Background(), []string{"XAUUSD", "EURUSD", "XAUUSD"}); err != nil {
		t.Fatalf("first Subscribe failed: %v", err)
	}
	ev1 := waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)
	if len(ev1.Ticks) != 2 {
		t.Fatalf("expected 2 subscribed ticks, got %+v", ev1.Ticks)
	}
	if _, ok := sess.Quote("USDJPY"); ok {
		t.Fatal("unsubscribed in-flight USDJPY tick polluted quote cache")
	}

	// Replace subscription with XAUUSD only.
	if err := sess.Subscribe(context.Background(), []string{"XAUUSD"}); err != nil {
		t.Fatalf("second Subscribe failed: %v", err)
	}
	ev2 := waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)
	if len(ev2.Ticks) != 1 || ev2.Ticks[0].Symbol != "XAUUSD" || ev2.Ticks[0].Bid != 3772.50 {
		t.Fatalf("replacement subscription did not filter stale EURUSD tick: %+v", ev2.Ticks)
	}
	if q, ok := sess.Quote("EURUSD"); !ok || q.Bid != 1.08190 {
		t.Fatalf("unsubscribed EURUSD quote was mutated: %+v ok=%v", q, ok)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
	if len(subHistory) != 2 || !slices.Equal(subHistory[0], []uint16{43, 65}) || !slices.Equal(subHistory[1], []uint16{65}) {
		t.Fatalf("0x96 indices = %v, want [[43 65] [65]] (+0x74 mapping)", subHistory)
	}
}

func TestSessionDailyHighLowDoesNotPolluteBidAsk(t *testing.T) {
	symbols := support.BuildSymbolRecord(support.SymbolFixture{
		Name: "XAUUSD", Currency: "XAU", Digits: 2, SymbolIndex: 65, CountOriginal: 29,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100, Point: 0.01,
	})
	trade := support.BuildTradeRecord(support.TradeFixture{
		Ticket: 101, Symbol: "XAUUSD", Digits: 2, Command: 0, VolumeHundredths: 10,
		OpenTime: 1700000000, OpenPrice: 3770.00, ClosePrice: 3775.20, ConvRate: 1.0, Profit: 52.00,
	})

	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		InitialTrades:  trade,
		Handler: func(peer *support.StreamPeer) error {
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			// Send normal tick first.
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 65, Time: 1700000100, Bid: 3775.20, Ask: 3775.40},
			})); err != nil {
				return err
			}
			// Send time==0 daily high/low (382297 / 375449 -> 3822.97 / 3754.49),
			// followed by a normal tick with time!=0 so the test knows both were processed.
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 65, Time: 0, DailyHighRaw: 382297, DailyLowRaw: 375449},
			})); err != nil {
				return err
			}
			if err := peer.WriteKeepalive(); err != nil {
				return err
			}
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

	if err := sess.Subscribe(context.Background(), []string{"XAUUSD"}); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

	// Wait until the keepalive sent after time==0 has been processed.
	deadline := time.Now().Add(2 * time.Second)
	for sess.Health().KeepalivesRecv == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	q, ok := sess.Quote("XAUUSD")
	if !ok {
		t.Fatal("missing XAUUSD quote")
	}
	if q.Bid != 3775.20 || q.Ask != 3775.40 {
		t.Fatalf("time==0 polluted Bid/Ask: got (%v, %v), want (3775.20, 3775.40)", q.Bid, q.Ask)
	}
	if q.DailyHigh != 3822.97 || q.DailyLow != 3754.49 {
		t.Fatalf("DailyHigh/DailyLow = (%v, %v), want (3822.97, 3754.49)", q.DailyHigh, q.DailyLow)
	}
	snap := sess.Snapshot()
	if len(snap.Trades) != 1 || snap.Trades[0].ClosePrice != 3775.20 || snap.Trades[0].Profit != 52.00 {
		t.Fatalf("time==0 polluted open trade profit/price: %+v", snap.Trades)
	}
	_ = sess.Close()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestSessionFloatingProfitRecalcSpreadDiffUSCAndModes(t *testing.T) {
	var symbols []byte
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "XAUUSD", Currency: "XAU", GroupType: 2, Digits: 2, SymbolIndex: 65, CountOriginal: 1,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100, Point: 0.01,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "US500", Currency: "USD", GroupType: 0, Digits: 2, SymbolIndex: 70, CountOriginal: 2,
		ProfitMode: protocol.ProfitModeCFD, ContractSize: 10, Point: 0.01,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "ESFUT", Currency: "USD", GroupType: 0, Digits: 2, SymbolIndex: 71, CountOriginal: 3,
		ProfitMode: protocol.ProfitModeFutures, ContractSize: 1, TickSize: 0.25, TickValue: 12.5, Point: 0.01,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "EURJPY", Currency: "EUR", GroupType: 0, Digits: 3, SymbolIndex: 72, CountOriginal: 4,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.001,
	})...)
	symbols = append(symbols, support.BuildSymbolRecord(support.SymbolFixture{
		Name: "USDJPY", Currency: "USD", GroupType: 0, Digits: 3, SymbolIndex: 73, CountOriginal: 5,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.001,
	})...)

	// USC cent account with ConGroupSec[2].spread_diff = 10 points (-5pt Bid / +5pt Ask).
	acctBase := support.BuildAccountBase(support.AccountFixture{
		Leverage: 100, Balance: 50000.0, Credit: 1000.0, Currency: "USC", GroupName: "CENT-STD",
		SpreadDiffs: map[uint32]int32{2: 10},
	})
	var trades []byte
	// 1. XAUUSD Buy 0.01 lot @ 3770.00, conv_rate=100 (USC)
	trades = append(trades, support.BuildTradeRecord(support.TradeFixture{
		Ticket: 1, Symbol: "XAUUSD", Digits: 2, Command: 0, VolumeHundredths: 1,
		OpenTime: 1700000000, OpenPrice: 3770.00, ClosePrice: 3770.00, ConvRate: 100.0,
	})...)
	// 2. US500 Sell 0.50 lot @ 200.00 (CFD, contract=10, conv_rate=100)
	trades = append(trades, support.BuildTradeRecord(support.TradeFixture{
		Ticket: 2, Symbol: "US500", Digits: 2, Command: 1, VolumeHundredths: 50,
		OpenTime: 1700000000, OpenPrice: 200.00, ClosePrice: 200.00, ConvRate: 100.0,
	})...)
	// 3. ESFUT Buy 2.00 lots @ 5000.00 (Futures, tickSize=0.25, tickValue=12.5, conv_rate=100)
	trades = append(trades, support.BuildTradeRecord(support.TradeFixture{
		Ticket: 3, Symbol: "ESFUT", Digits: 2, Command: 0, VolumeHundredths: 200,
		OpenTime: 1700000000, OpenPrice: 5000.00, ClosePrice: 5000.00, ConvRate: 100.0,
	})...)
	// 4. EURJPY Buy 0.10 lot @ 160.000 (cross pair: profit in JPY -> converted via live USDJPY to USC!)
	trades = append(trades, support.BuildTradeRecord(support.TradeFixture{
		Ticket: 4, Symbol: "EURJPY", Digits: 3, Command: 0, VolumeHundredths: 10,
		OpenTime: 1700000000, OpenPrice: 160.000, ClosePrice: 160.000, ConvRate: 0.625,
	})...)

	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		AccountBase:    acctBase,
		InitialTrades:  trades,
		Handler: func(peer *support.StreamPeer) error {
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			// Send ticks for all 5 symbols (including USDJPY for EURJPY cross-rate).
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 65, Time: 1700000100, Bid: 3775.20, Ask: 3775.40}, // adjusted: 3775.15 / 3775.45
				{SymbolIndex: 70, Time: 1700000100, Bid: 197.80, Ask: 198.00},
				{SymbolIndex: 71, Time: 1700000100, Bid: 5001.50, Ask: 5001.75},
				{SymbolIndex: 72, Time: 1700000100, Bid: 161.600, Ask: 161.620},
				{SymbolIndex: 73, Time: 1700000100, Bid: 159.950, Ask: 160.000},
			})); err != nil {
				return err
			}
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

	// ConversionSymbols must automatically include USDJPY for EURJPY.
	expanded := sess.ConversionSymbols([]string{"XAUUSD", "US500", "ESFUT", "EURJPY"})
	if !slices.Contains(expanded, "USDJPY") {
		t.Fatalf("ConversionSymbols did not include USDJPY: %v", expanded)
	}
	if err := sess.Subscribe(context.Background(), expanded); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

	snap := sess.Snapshot()
	if len(snap.Trades) != 4 {
		t.Fatalf("expected 4 trades, got %d", len(snap.Trades))
	}
	// Expected profits:
	// 1. XAUUSD Buy: (3775.15 - 3770.00) * 0.01 * 100 * 100 = 515.00
	// 2. US500 Sell: (198.00 - 200.00) * (-1) * 0.50 * 10 * 100 = 1000.00
	// 3. ESFUT Buy: ((5001.50 - 5000.00) / 0.25) * 12.5 * 2.00 * 100 = 15000.00
	// 4. EURJPY Buy: (161.600 - 160.000) * 0.10 * 100000 * (100 / 160.000) = 10000.00
	wantProfits := map[int32]float64{1: 515.00, 2: 1000.00, 3: 15000.00, 4: 10000.00}
	for _, tr := range snap.Trades {
		want := wantProfits[tr.Ticket]
		if math.Abs(tr.Profit-want) > 1e-6 {
			t.Fatalf("ticket %d (%s): profit = %v, want %v (closePrice=%v)", tr.Ticket, tr.Symbol, tr.Profit, want, tr.ClosePrice)
		}
	}
	wantEquity := 50000.0 + 1000.0 + 515.0 + 1000.0 + 15000.0 + 10000.0
	if math.Abs(snap.Account.Equity-wantEquity) > 1e-6 {
		t.Fatalf("Equity = %v, want %v", snap.Account.Equity, wantEquity)
	}

	_ = sess.Close()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestSessionTradeUpdatesAddModifyCloseAndMargin(t *testing.T) {
	symbols := support.BuildSymbolRecord(support.SymbolFixture{
		Name: "EURUSD", Currency: "EUR", Digits: 5, SymbolIndex: 12, CountOriginal: 1,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, MarginMode: 0, MarginDivider: 1, Point: 0.00001,
	})
	acctBase := support.BuildAccountBase(support.AccountFixture{
		Leverage: 100, Balance: 2000.0, Credit: 50.0, Currency: "USD", GroupName: "STD",
	})
	trade1 := support.BuildTradeRecord(support.TradeFixture{
		Ticket: 501, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 100,
		OpenTime: 1700000000, OpenPrice: 1.10000, ClosePrice: 1.10000, ConvRate: 1.0, Profit: 0, MarginRate: 1.0,
	})

	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		AccountBase:    acctBase,
		InitialTrades:  trade1,
		Handler: func(peer *support.StreamPeer) error {
			// 1. Add ticket 502 (0.50 lot buy, profit=-5)
			trade2 := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 502, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 50,
				OpenTime: 1700000050, OpenPrice: 1.10100, ClosePrice: 1.10090, ConvRate: 1.0, Profit: -5.0, MarginRate: 1.0,
			})
			if err := peer.WritePush(support.EncodeTradeUpdates([]support.TradeUpdateWire{
				{HeaderID: 1, Action: 0, Balance: 2000.0, Credit: 50.0, Trade: trade2},
			})); err != nil {
				return err
			}
			// 2. Modify ticket 502 (SL=1.09500, TP=1.11500)
			trade2Mod := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 502, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 50,
				OpenTime: 1700000050, OpenPrice: 1.10100, ClosePrice: 1.10090, SL: 1.09500, TP: 1.11500,
				ConvRate: 1.0, Profit: -5.0, MarginRate: 1.0,
			})
			if err := peer.WritePush(support.EncodeTradeUpdates([]support.TradeUpdateWire{
				{HeaderID: 2, Action: 2, Balance: 2000.0, Credit: 50.0, Trade: trade2Mod},
			})); err != nil {
				return err
			}
			// 3. Close ticket 501 with balance=2120.0, credit=60.0
			trade1Closed := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 501, Symbol: "EURUSD", Digits: 5, Command: 0, VolumeHundredths: 100,
				OpenTime: 1700000000, CloseTime: 1700000100, OpenPrice: 1.10000, ClosePrice: 1.10120,
				ConvRate: 1.0, Profit: 120.0, MarginRate: 1.0,
			})
			if err := peer.WritePush(support.EncodeTradeUpdates([]support.TradeUpdateWire{
				{HeaderID: 3, Action: 1, Balance: 2120.0, Credit: 60.0, Trade: trade1Closed},
			})); err != nil {
				return err
			}
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

	// Wait for 3 EventTrade + 1 EventAccount (on close).
	_ = waitEvent(t, sess.Events(), mt4.EventTrade, 2*time.Second)
	_ = waitEvent(t, sess.Events(), mt4.EventTrade, 2*time.Second)
	_ = waitEvent(t, sess.Events(), mt4.EventTrade, 2*time.Second)
	acctEv := waitEvent(t, sess.Events(), mt4.EventAccount, 2*time.Second)
	if acctEv.Account == nil || acctEv.Account.Balance != 2120.0 || acctEv.Account.Credit != 60.0 {
		t.Fatalf("unexpected EventAccount: %+v", acctEv)
	}

	snap := sess.Snapshot()
	if len(snap.Trades) != 1 || snap.Trades[0].Ticket != 502 || snap.Trades[0].SL != 1.09500 || snap.Trades[0].TP != 1.11500 {
		t.Fatalf("unexpected final trades after add/modify/close: %+v", snap.Trades)
	}
	// Margin for 0.50 lot EURUSD @ 100x leverage = 0.50 * 100000 / 100 = 500.0
	if !snap.Account.MarginAvailable || snap.Account.Margin != 500.0 {
		t.Fatalf("Margin = (%v, %v), want (500.0, true)", snap.Account.Margin, snap.Account.MarginAvailable)
	}
	// Equity = 2120 + 60 + (-5) = 2175.0
	if snap.Account.Equity != 2175.0 {
		t.Fatalf("Equity = %v, want 2175.0", snap.Account.Equity)
	}
	if sess.Health().TradeUpdates != 3 {
		t.Fatalf("TradeUpdates = %d, want 3", sess.Health().TradeUpdates)
	}
	_ = sess.Close()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestSessionKeepaliveAndIdleTimeout(t *testing.T) {
	// Subtest 1: Active keepalive echoes keep connection alive well past ReadIdleTimeout.
	t.Run("keepalive_preserves_session", func(t *testing.T) {
		addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
			Handler: func(peer *support.StreamPeer) error {
				for {
					op, _, err := peer.ReadClientCommand()
					if err != nil {
						return err
					}
					if op == protocol.OpcodeKeepalive {
						if err := peer.WriteKeepalive(); err != nil {
							return err
						}
					} else if op == protocol.OpcodeDisconnect {
						return peer.WriteDisconnect()
					}
				}
			},
		})
		sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
			KeepaliveInterval: 35 * time.Millisecond,
			ReadIdleTimeout:   140 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("OpenSession failed: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		h := sess.Health()
		if !h.Connected || h.KeepalivesSent < 2 || h.KeepalivesRecv < 2 {
			t.Fatalf("expected active keepalive session, got health=%+v", h)
		}
		_ = sess.Close()
		if err := <-peerDone; err != nil {
			t.Fatalf("peer error: %v", err)
		}
	})

	// Subtest 2: Silent server triggers mid-idle 0x02 probe then disconnects with NetErrReadTimeout.
	t.Run("silent_server_times_out_with_probe", func(t *testing.T) {
		var sawProbePing bool
		addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
			Handler: func(peer *support.StreamPeer) error {
				// Expect at least one 0x02 probe ping from client, then stay completely silent.
				op, _, err := peer.ReadClientCommand()
				if err == nil && op == protocol.OpcodeKeepalive {
					sawProbePing = true
				}
				// Wait for client to close socket after ReadIdleTimeout.
				buf := make([]byte, 16)
				for {
					if _, err := peer.Conn.Read(buf); err != nil {
						return nil
					}
				}
			},
		})
		sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
			KeepaliveInterval: 10 * time.Second, // disable periodic ticker so only idle probe fires
			ReadIdleTimeout:   140 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("OpenSession failed: %v", err)
		}
		defer sess.Close()

		ev := waitEvent(t, sess.Events(), mt4.EventDisconnected, 2*time.Second)
		if ev.NetErrClass != mt4.NetErrReadTimeout {
			t.Fatalf("Disconnect NetErrClass = %q (err=%v), want %q", ev.NetErrClass, ev.Err, mt4.NetErrReadTimeout)
		}
		if err := <-peerDone; err != nil {
			t.Fatalf("peer error: %v", err)
		}
		if !sawProbePing {
			t.Fatal("client did not send mid-idle 0x02 probe before disconnecting")
		}
		h := sess.Health()
		if h.Connected || h.DisconnectClass != mt4.NetErrReadTimeout {
			t.Fatalf("unexpected health after idle timeout: %+v", h)
		}
	})
}

func TestSessionGracefulCloseEchoWithoutFINAndTimeout(t *testing.T) {
	// Subtest 1: Server sends in-flight 0x97, echoes 0x0d, and holds TCP open (no FIN).
	t.Run("echo_0x0d_without_fin_exits_promptly", func(t *testing.T) {
		holdOpen := make(chan struct{})
		defer close(holdOpen)
		addr, _ := support.NewStreamServer(t, support.StreamServerOptions{
			Handler: func(peer *support.StreamPeer) error {
				op, _, err := peer.ReadClientCommand()
				if err != nil || op != protocol.OpcodeDisconnect {
					return err
				}
				_ = peer.WritePush(support.EncodeTickBatch([]support.TickWire{
					{SymbolIndex: 11, Time: 1700000100, Bid: 1.10, Ask: 1.11},
				}))
				_ = peer.WriteDisconnect()
				<-holdOpen // Intentionally do NOT send TCP FIN
				return nil
			},
		})
		sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
			CloseTimeout: 800 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("OpenSession failed: %v", err)
		}
		started := time.Now()
		if err := sess.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
			t.Fatalf("Close waited %v instead of exiting immediately on 0x0d echo", elapsed)
		}
		if sess.Err() != nil {
			t.Fatalf("clean Close recorded error: %v", sess.Err())
		}
	})

	// Subtest 2: Server never echoes 0x0d; Close exits bounded by CloseTimeout.
	t.Run("no_echo_0x0d_exits_at_close_timeout", func(t *testing.T) {
		holdOpen := make(chan struct{})
		defer close(holdOpen)
		addr, _ := support.NewStreamServer(t, support.StreamServerOptions{
			Handler: func(peer *support.StreamPeer) error {
				_, _, _ = peer.ReadClientCommand()
				<-holdOpen
				return nil
			},
		})
		sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
			CloseTimeout: 120 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("OpenSession failed: %v", err)
		}
		started := time.Now()
		_ = sess.Close()
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("Close blocked %v beyond CloseTimeout", elapsed)
		}
	})
}

func TestSessionAuxiliaryOpcodesAndUnknownOpcodeDisconnect(t *testing.T) {
	acctBase := support.BuildAccountBase(support.AccountFixture{
		Leverage: 100, Balance: 1000.0, Currency: "USD", GroupName: "SYNTH-STD",
	})
	updatedGroup := make([]byte, protocol.ConGroupSize)
	copy(updatedGroup, "SYNTH-STD")

	addr, _ := support.NewStreamServer(t, support.StreamServerOptions{
		AccountBase: acctBase,
		Handler: func(peer *support.StreamPeer) error {
			// Exercise all auxiliary opcodes in sequence, then inject unknown 0xbe.
			for _, frame := range [][]byte{
				support.EncodeRatesUpdate(3),
				support.EncodeMailUpdate(12),
				support.EncodeNewsUpdate(8),
				support.EncodeNewsBodyUpdate(0, []byte("abcd")),
				support.EncodeNewsBodyUpdate(1, []byte("news-lzo")),
				support.EncodeSymbolsUpdate(support.BuildSymbolRecord(support.SymbolFixture{
					Name: "TEST.USD", Currency: "TES", Digits: 5, SymbolIndex: 11, ContractSize: 100000, Point: 0.00001,
				})),
				support.EncodeGroupsUpdate(updatedGroup),
				{0xbe}, // unknown opcode -> must disconnect with NetErrProtocolParse!
			} {
				if err := peer.WritePush(frame); err != nil {
					return err
				}
			}
			return nil
		},
	})

	sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()

	ev := waitEvent(t, sess.Events(), mt4.EventDisconnected, 2*time.Second)
	if ev.NetErrClass != mt4.NetErrProtocolParse {
		t.Fatalf("unknown opcode NetErrClass = %q (err=%v), want %q", ev.NetErrClass, ev.Err, mt4.NetErrProtocolParse)
	}
	var mt4Err *mt4.Error
	if !errors.As(ev.Err, &mt4Err) || mt4Err.Code != mt4.UnsupportedProtocol {
		t.Fatalf("expected UnsupportedProtocol error, got %v", ev.Err)
	}
	if h := sess.Health(); h.Connected || h.DisconnectClass != mt4.NetErrProtocolParse {
		t.Fatalf("unexpected health after unknown opcode: %+v", h)
	}
}

func TestSessionSlowConsumerConcurrentCloseAndZeroLeak(t *testing.T) {
	// Warm up runtime and capture baseline goroutines.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	symbols := support.BuildSymbolRecord(support.SymbolFixture{
		Name: "EURUSD", Currency: "EUR", Digits: 5, SymbolIndex: 43, CountOriginal: 1,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, Point: 0.00001,
	})
	allSent := make(chan struct{})
	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		Handler: func(peer *support.StreamPeer) error {
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			// Blast 40 tick frames while client never drains Events() (buffer size 2).
			for i := range 40 {
				bid := float32(1.10000) + float32(i)*0.00010
				if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
					{SymbolIndex: 43, Time: uint32(1700000100 + i), Bid: bid, Ask: bid + 0.00020},
				})); err != nil {
					return err
				}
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
		CloseTimeout:    200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	if err := sess.Subscribe(context.Background(), []string{"EURUSD"}); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	<-allSent

	// Confirm readLoop never blocked despite unread Events() channel.
	deadline := time.Now().Add(2 * time.Second)
	for sess.Health().KeepalivesRecv == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	h := sess.Health()
	if h.TicksReceived != 40 || h.DroppedEvents == 0 {
		t.Fatalf("expected 40 ticks processed and >0 dropped events under slow consumer, got %+v", h)
	}

	// Concurrent Close, Snapshot, and Health calls must be race-free and idempotent.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sess.Snapshot()
			_ = sess.Health()
			_ = sess.Close()
		}()
	}
	wg.Wait()
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}

	// Verify no goroutine leak after Close completes.
	checkDeadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseGoroutines+1 && time.Now().Before(checkDeadline) {
		runtime.GC()
		time.Sleep(15 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+1 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseGoroutines, after)
	}
}

func TestSessionTradeUpdateFiltersBalanceAndCentUSDReportedCross(t *testing.T) {
	symbols := support.BuildSymbolRecord(support.SymbolFixture{
		Name: "USDJPY.c", Currency: "USD", Digits: 3, SymbolIndex: 21, CountOriginal: 1,
		ProfitMode: protocol.ProfitModeForex, ContractSize: 1000, Point: 0.001,
	})
	// Cent broker reporting Currency="USD" while ConvRate is 100x cent-scaled (100/150).
	acctBase := support.BuildAccountBase(support.AccountFixture{
		Leverage: 500, Balance: 50000.0, Currency: "USD", GroupName: "SYNTH-CENT",
	})
	openTrade := support.BuildTradeRecord(support.TradeFixture{
		Ticket: 7001, Symbol: "USDJPY.c", Digits: 3, Command: 0, VolumeHundredths: 100, // 1.00 lot
		OpenTime: 1700000000, OpenPrice: 150.000, ClosePrice: 150.000, ConvRate: 100.0 / 150.0,
		MarginRate: 100.0, Profit: 0.0, Swap: -1.25,
	})

	addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
		SymbolsPayload: symbols,
		AccountBase:    acctBase,
		InitialTrades:  openTrade,
		Handler: func(peer *support.StreamPeer) error {
			if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
				return err
			}
			// 1. Send a 0x9b action=0 Balance (cmd=6) record and closed trade (CloseTime!=0):
			//    neither may pollute Snapshot().Trades.
			balRec := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 9901, Symbol: "", Digits: 2, Command: 6, VolumeHundredths: 0,
				OpenTime: 1700000100, CloseTime: 1700000100, Profit: 100.0,
			})
			closedRec := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 9902, Symbol: "USDJPY.c", Digits: 3, Command: 0, VolumeHundredths: 100,
				OpenTime: 1700000050, CloseTime: 1700000150, OpenPrice: 150.0, ClosePrice: 151.0, Profit: 5.0,
			})
			if err := peer.WritePush(support.EncodeTradeUpdates([]support.TradeUpdateWire{
				{HeaderID: 1, Action: 0, Balance: 50100.0, Trade: balRec},
				{HeaderID: 2, Action: 0, Balance: 50105.0, Trade: closedRec},
			})); err != nil {
				return err
			}
			// 2. Send a live tick Bid=160.000: (160-150)*1.00*1000*(100/160) = +6250.00 USC!
			if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
				{SymbolIndex: 21, Time: 1700000200, Bid: 160.000, Ask: 160.020},
			})); err != nil {
				return err
			}
			op, _, err := peer.ReadClientCommand()
			if err != nil || op != protocol.OpcodeDisconnect {
				return err
			}
			return peer.WriteDisconnect()
		},
	})

	sess, err := mt4.OpenSession(context.Background(), fixtureConfig(addr), mt4.SessionOptions{
		CloseTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	defer sess.Close()
	if err := sess.Subscribe(context.Background(), []string{"USDJPY.c"}); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}

	_ = waitEvent(t, sess.Events(), mt4.EventTrade, 2*time.Second)
	_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

	snap := sess.Snapshot()
	if len(snap.Trades) != 1 || snap.Trades[0].Ticket != 7001 {
		t.Fatalf("expected only open trade 7001 (balance/closed filtered), got %+v", snap.Trades)
	}
	if math.Abs(snap.Trades[0].Profit-6250.00) > 1e-6 {
		t.Fatalf("USD-reported cent inverse-pair profit = %v, want 6250.00", snap.Trades[0].Profit)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-peerDone; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}
