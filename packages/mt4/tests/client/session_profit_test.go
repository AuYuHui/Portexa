package client_test

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"portexa/mt4"
	"portexa/mt4/internal/protocol"
	"portexa/mt4/tests/support"
)

func buildRawSymbol(name, currency string, digits int32, symIndex uint32, profitMode, spread uint32, contractSize, point float64) []byte {
	rec := support.BuildSymbolRecord(support.SymbolFixture{
		Name: name, Currency: currency, Digits: digits, SymbolIndex: symIndex, CountOriginal: symIndex + 100,
		ContractSize: contractSize, MarginDivider: 1, Point: point,
	})
	// Official ConSymbol layout verified in MetaTrader4Terminal (0x1000a40b0 / 0x1000a4288):
	// +0x654 is profit_mode (0=Forex, 1=CFD, 2=Futures); +0x678 is spread.
	binary.LittleEndian.PutUint32(rec[0x654:], profitMode)
	binary.LittleEndian.PutUint32(rec[0x678:], spread)
	return rec
}

func TestSessionUSDJPYInverseForexWithNonZeroSpreadAt0x678(t *testing.T) {
	// Reproduces production MT4 bug on USDJPY where:
	// - ConSymbol+0x654 profit_mode = 0 (Forex), while ConSymbol+0x678 spread = 1
	// - ConSymbol+0x58 currency may be "USD" or "JPY" depending on broker
	// - TradeRecord+0x50 conv_rates[0] is unpopulated (1.0 or 0.0) on open orders
	// Selling 0.03 USDJPY @ 160.737 with live Ask = 160.672 must yield +1.21 USD,
	// NEVER +195.00 (missing /160.672) and NEVER +121.37 (false 100x cent scale).
	cases := []struct {
		name        string
		symCurrency string
		convRate    float64
		initClose   float64
		initProfit  float64
	}{
		{name: "currency_USD_convRate_1_with_init_profit", symCurrency: "USD", convRate: 1.0, initClose: 160.666, initProfit: 1.33},
		{name: "currency_JPY_convRate_1_zero_init_profit", symCurrency: "JPY", convRate: 1.0, initClose: 160.737, initProfit: 0.0},
		{name: "currency_empty_convRate_0_zero_init_profit", symCurrency: "", convRate: 0.0, initClose: 160.737, initProfit: 0.0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			symbols := buildRawSymbol("USDJPY", tc.symCurrency, 3, 21, protocol.ProfitModeForex, 1, 100000, 0.001)
			acctBase := support.BuildAccountBase(support.AccountFixture{
				Leverage: 1000, Balance: 514.32, Credit: 0, Currency: "USD", GroupName: "STD-USD",
			})
			trade := support.BuildTradeRecord(support.TradeFixture{
				Ticket: 68433020, Symbol: "USDJPY", Digits: 3, Command: 1, VolumeHundredths: 3, // 0.03 lot sell
				OpenTime: 1796632008, OpenPrice: 160.737, ClosePrice: tc.initClose,
				ConvRate: tc.convRate, Profit: tc.initProfit, MarginRate: 1.0,
			})

			addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
				SymbolsPayload: symbols,
				AccountBase:    acctBase,
				InitialTrades:  trade,
				Handler: func(peer *support.StreamPeer) error {
					if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
						return err
					}
					if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
						{SymbolIndex: 21, Time: 1796632100, Bid: 160.661, Ask: 160.672},
					})); err != nil {
						return err
					}
					if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

			if err := sess.Subscribe(context.Background(), []string{"USDJPY"}); err != nil {
				t.Fatalf("Subscribe failed: %v", err)
			}
			_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

			snap := sess.Snapshot()
			if len(snap.Trades) != 1 {
				t.Fatalf("expected 1 trade, got %d", len(snap.Trades))
			}
			tr := snap.Trades[0]
			if math.Abs(tr.ClosePrice-160.672) > 1e-6 {
				t.Fatalf("ClosePrice = %v, want 160.672", tr.ClosePrice)
			}
			if math.Abs(tr.Profit-1.21) > 1e-6 {
				t.Fatalf("Profit = %v, want 1.21 (equity=%v)", tr.Profit, snap.Account.Equity)
			}
			if math.Abs(snap.Account.Equity-515.53) > 1e-6 {
				t.Fatalf("Equity = %v, want 515.53", snap.Account.Equity)
			}

			_ = sess.Close()
			if err := <-peerDone; err != nil {
				t.Fatalf("peer error: %v", err)
			}
		})
	}
}

func TestSessionForeignCurrencyCFDAndTwoHopCrossConversion(t *testing.T) {
	// 1. Foreign-currency CFD: JP225 (profit_mode=1 at +0x654, currency="JPY" at +0x58, spread=5 at +0x678)
	//    on a USD account must auto-subscribe USDJPY and convert JPY profit to USD.
	// 2. Two-hop cross Forex: EURJPY on a GBP account without GBPJPY must auto-subscribe
	//    USDJPY + GBPUSD and convert JPY -> USD -> GBP.
	t.Run("foreign_currency_cfd_jp225_on_usd", func(t *testing.T) {
		var symbols []byte
		symbols = append(symbols, buildRawSymbol("JP225", "JPY", 0, 31, protocol.ProfitModeCFD, 5, 1, 1)...)
		symbols = append(symbols, buildRawSymbol("USDJPY", "USD", 3, 32, protocol.ProfitModeForex, 2, 100000, 0.001)...)

		acctBase := support.BuildAccountBase(support.AccountFixture{
			Leverage: 100, Balance: 1000.0, Currency: "USD", GroupName: "STD-USD",
		})
		trade := support.BuildTradeRecord(support.TradeFixture{
			Ticket: 8001, Symbol: "JP225", Digits: 0, Command: 0, VolumeHundredths: 100, // 1.00 lot buy
			OpenTime: 1700000000, OpenPrice: 38000, ClosePrice: 38000, ConvRate: 1.0, MarginRate: 1.0,
		})

		addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
			SymbolsPayload: symbols,
			AccountBase:    acctBase,
			InitialTrades:  trade,
			Handler: func(peer *support.StreamPeer) error {
				if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
					return err
				}
				if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
					{SymbolIndex: 31, Time: 1700000100, Bid: 39600, Ask: 39610},     // +1600 JPY
					{SymbolIndex: 32, Time: 1700000100, Bid: 159.950, Ask: 160.000}, // +profit -> /160.000 = +10.00 USD
				})); err != nil {
					return err
				}
				if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

		expanded := sess.ConversionSymbols([]string{"JP225"})
		if !slices.Contains(expanded, "USDJPY") {
			t.Fatalf("ConversionSymbols(JP225) did not include USDJPY: %v", expanded)
		}
		if err := sess.Subscribe(context.Background(), expanded); err != nil {
			t.Fatalf("Subscribe failed: %v", err)
		}
		_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

		snap := sess.Snapshot()
		if math.Abs(snap.Trades[0].Profit-10.00) > 1e-6 {
			t.Fatalf("JP225 CFD Profit = %v, want 10.00 USD", snap.Trades[0].Profit)
		}
		_ = sess.Close()
		if err := <-peerDone; err != nil {
			t.Fatalf("peer error: %v", err)
		}
	})

	t.Run("two_hop_cross_eurjpy_on_gbp_via_usd", func(t *testing.T) {
		var symbols []byte
		symbols = append(symbols, buildRawSymbol("EURJPY", "EUR", 3, 41, protocol.ProfitModeForex, 3, 100000, 0.001)...)
		symbols = append(symbols, buildRawSymbol("USDJPY", "USD", 3, 42, protocol.ProfitModeForex, 1, 100000, 0.001)...)
		symbols = append(symbols, buildRawSymbol("GBPUSD", "GBP", 5, 43, protocol.ProfitModeForex, 2, 100000, 0.00001)...)

		acctBase := support.BuildAccountBase(support.AccountFixture{
			Leverage: 100, Balance: 1000.0, Currency: "GBP", GroupName: "STD-GBP",
		})
		trade := support.BuildTradeRecord(support.TradeFixture{
			Ticket: 8002, Symbol: "EURJPY", Digits: 3, Command: 0, VolumeHundredths: 10, // 0.10 lot buy
			OpenTime: 1700000000, OpenPrice: 160.000, ClosePrice: 160.000, ConvRate: 0.0, MarginRate: 1.0,
		})

		addr, peerDone := support.NewStreamServer(t, support.StreamServerOptions{
			SymbolsPayload: symbols,
			AccountBase:    acctBase,
			InitialTrades:  trade,
			Handler: func(peer *support.StreamPeer) error {
				if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeSubscribe {
					return err
				}
				// EURJPY +1.600 * 0.10 * 100000 = +16,000 JPY
				// -> / USDJPY Ask (160.000) = +100.00 USD
				// -> / GBPUSD Ask (1.25000) = +80.00 GBP
				if err := peer.WritePush(support.EncodeTickBatch([]support.TickWire{
					{SymbolIndex: 41, Time: 1700000100, Bid: 161.600, Ask: 161.620},
					{SymbolIndex: 42, Time: 1700000100, Bid: 159.950, Ask: 160.000},
					{SymbolIndex: 43, Time: 1700000100, Bid: 1.24980, Ask: 1.25000},
				})); err != nil {
					return err
				}
				if op, _, err := peer.ReadClientCommand(); err != nil || op != protocol.OpcodeDisconnect {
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

		expanded := sess.ConversionSymbols([]string{"EURJPY"})
		if !slices.Contains(expanded, "USDJPY") || !slices.Contains(expanded, "GBPUSD") {
			t.Fatalf("ConversionSymbols(EURJPY on GBP) missing USDJPY/GBPUSD: %v", expanded)
		}
		if err := sess.Subscribe(context.Background(), expanded); err != nil {
			t.Fatalf("Subscribe failed: %v", err)
		}
		_ = waitEvent(t, sess.Events(), mt4.EventTick, 2*time.Second)

		snap := sess.Snapshot()
		if math.Abs(snap.Trades[0].Profit-80.00) > 1e-6 {
			t.Fatalf("EURJPY on GBP Profit = %v, want 80.00 GBP", snap.Trades[0].Profit)
		}
		_ = sess.Close()
		if err := <-peerDone; err != nil {
			t.Fatalf("peer error: %v", err)
		}
	})
}
