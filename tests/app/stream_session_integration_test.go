package app_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

func TestStreamSessionMT4RealtimeCoalesceAndGraceClose(t *testing.T) {
	f := testutil.New(t, true)
	serverRec, endpoint := f.Server(t, "Synthetic-MT4-Stream")
	account := f.Account(t, serverRec, endpoint, 8401, "USD")

	now := time.Now()
	openWall := uint32(now.Unix())
	// Seed persisted baseline with excursion range [2.0, 10.0] so normal ticks coalesce.
	seedJob, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedRes := makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 1001, Symbol: "EURGBP", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 10.0},
	})
	seedSnap, seedPos, err := syncer.Convert(seedJob, seedRes, now.UnixMilli()-50, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), seedJob, seedSnap, seedPos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Widen baseline low bound to 2.0.
	lowSnap := seedSnap
	lowSnap.ID = storage.NewID()
	lowSnap.ObservedToMS = now.UnixMilli() + 10
	lowPos := slices.Clone(seedPos)
	lowPos[0].SnapshotID = lowSnap.ID
	lowPos[0].Profit = seedPos[0].Profit.Sub(seedPos[0].Profit).Add(lowPos[0].Profit.Div(seedPos[0].Profit).Mul(seedPos[0].Profit))
	f.Accounts.Coalescer().RecordPersisted(seedJob.Account, endpoint.ID, seedSnap, seedPos, false)

	// Start with profit 2.0 on initial stream snapshot so baseline range becomes [2.0, 10.0].
	initStreamRes := makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 1001, Symbol: "EURGBP", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 2.0},
	})
	sess := newFakeMT4Session(initStreamRes)
	sess.conversionMap["EURGBP"] = []string{"GBPUSD"}

	var openCalls atomic.Int32
	var shortPollCalls atomic.Int32
	var logBuf lockedLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		shortPollCalls.Add(1)
		return initStreamRes, nil
	}, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            80 * time.Millisecond,
		Logger:                  logger,
		MetricsInterval:         80 * time.Millisecond,
		StreamTickThrottle:      30 * time.Millisecond,
		StreamGracePeriod:       180 * time.Millisecond,
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		OpenMT4Session: func(_ context.Context, _ mt4.Config, _ mt4.SessionOptions) (syncer.MT4StreamSession, error) {
			openCalls.Add(1)
			return sess, nil
		},
	})
	startEngine(t, engine)

	ts := httptest.NewUnstartedServer(nil)
	ts.Start()
	defer ts.Close()
	apiSrv, err := httpapi.New(f.Auth, f.Accounts, engine, httpapi.Config{
		Origin:                  ts.URL,
		DevelopmentHTTP:         true,
		StreamHeartbeatInterval: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = apiSrv

	client := ts.Client()
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", strings.NewReader(`{"password":"`+testutil.Password+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", ts.URL)
	loginResp, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	cookie := loginResp.Cookies()[0]

	streamCtx, streamCancel := context.WithCancel(context.Background())
	streamReq, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/accounts/"+account.ID+"/stream", nil)
	streamReq.AddCookie(cookie)
	streamReq.Header.Set("Origin", ts.URL)
	streamResp, err := client.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()

	// Wait for stream session to open and subscribe both EURGBP and conversion pair GBPUSD.
	eventually(t, func() bool {
		hist := sess.subscribeHistory()
		return openCalls.Load() == 1 && len(hist) >= 1 &&
			slices.Contains(hist[0], "EURGBP") && slices.Contains(hist[0], "GBPUSD")
	})

	// Count snapshots after initial low-bound persist.
	eventually(t, func() bool {
		var cnt int64
		f.Store.Read.Model(&storage.Snapshot{}).Where("account_id = ?", account.ID).Count(&cnt)
		return cnt >= 2
	})
	var persistedBeforeTicks int64
	f.Store.Read.Model(&storage.Snapshot{}).Where("account_id = ?", account.ID).Count(&persistedBeforeTicks)

	// Push multiple in-band ticks strictly within [2.0, 10.0]: SSE must receive sub-second updates with zero SQLite writes.
	reader := bufio.NewReader(streamResp.Body)
	if _, err := readSSEFrame(reader); err != nil {
		t.Fatalf("failed reading retry frame: %v", err)
	}
	sess.pushTick(makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 1001, Symbol: "EURGBP", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 6.25},
	}), "EURGBP", 0.8550, 0.8552)
	time.Sleep(45 * time.Millisecond)
	sess.pushTick(makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 1001, Symbol: "EURGBP", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 7.75},
	}), "EURGBP", 0.8560, 0.8562)

	var sawTickPush bool
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !sawTickPush {
		frame, err := readSSEFrame(reader)
		if err != nil {
			t.Fatalf("reading SSE frame: %v", err)
		}
		if frame.Event != "positions" {
			continue
		}
		var view accounts.LivePositions
		if err := json.Unmarshal([]byte(frame.Data), &view); err != nil {
			t.Fatal(err)
		}
		if view.FloatingNetProfit != nil && view.FloatingNetProfit.String() == "7.75" {
			if view.Persisted {
				t.Fatalf("expected normal tick within bounds to stay coalesced (persisted=false)")
			}
			if view.StreamMode != accounts.StreamModeRealtime || view.CadenceMS != 30 {
				t.Fatalf("unexpected realtime stream metadata: mode=%q cadence=%d", view.StreamMode, view.CadenceMS)
			}
			sawTickPush = true
		}
	}
	if !sawTickPush {
		t.Fatal("did not receive throttled real-time tick over SSE")
	}

	var persistedAfterTicks int64
	f.Store.Read.Model(&storage.Snapshot{}).Where("account_id = ?", account.ID).Count(&persistedAfterTicks)
	if persistedAfterTicks != persistedBeforeTicks {
		t.Fatalf("regular ticks wrote to SQLite: before=%d after=%d", persistedBeforeTicks, persistedAfterTicks)
	}
	if shortPollCalls.Load() != 0 {
		t.Fatalf("expected zero short-poll fetches while stream is healthy, got %d", shortPollCalls.Load())
	}

	// Push an EventTrade adding a new symbol USDJPY: must push immediately, persist to SQLite, and incrementally subscribe USDJPY.
	newTrade := mt4.Trade{Ticket: 1002, Symbol: "USDJPY", Command: 1, VolumeHundredths: 20, OpenTime: openWall, Profit: 1.5}
	sess.pushTrade(makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 1001, Symbol: "EURGBP", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 7.75},
		newTrade,
	}), newTrade)

	eventually(t, func() bool {
		hist := sess.subscribeHistory()
		if len(hist) < 2 {
			return false
		}
		last := hist[len(hist)-1]
		return slices.Contains(last, "EURGBP") && slices.Contains(last, "USDJPY")
	})
	eventually(t, func() bool {
		var cnt int64
		f.Store.Read.Model(&storage.Snapshot{}).Where("account_id = ?", account.ID).Count(&cnt)
		return cnt > persistedAfterTicks
	})

	// Disconnect SSE: session must stay open during grace period, then gracefully close once grace expires.
	streamCancel()
	streamResp.Body.Close()
	eventually(t, func() bool {
		return f.Accounts.LiveHub().SubscriberCount(account.ID) == 0
	})
	time.Sleep(50 * time.Millisecond)
	if sess.isClosed() {
		t.Fatal("stream session closed prematurely before grace period elapsed")
	}
	eventually(t, func() bool {
		return sess.isClosed() && engine.ActiveStreamCount() == 0
	})

	// Verify structured lifecycle logs and collector_metrics_summary stream fields + redaction.
	eventually(t, func() bool {
		raw := logBuf.String()
		return strings.Contains(raw, `"stream_session_opened"`) &&
			strings.Contains(raw, `"stream_session_subscribed"`) &&
			strings.Contains(raw, `"stream_session_closed"`) &&
			strings.Contains(raw, `"grace_expired"`) &&
			strings.Contains(raw, `"collector_metrics_summary"`) &&
			strings.Contains(raw, `"active_stream_sessions"`) &&
			strings.Contains(raw, `"stream_ticks"`) &&
			strings.Contains(raw, `"stream_trade_updates"`)
	})
	rawLogs := logBuf.String()
	for _, secret := range []string{testutil.Password, "8401", "203.0.113.", "EURGBP", "USDJPY"} {
		if strings.Contains(rawLogs, secret) {
			t.Fatalf("sensitive value %q leaked into structured stream logs", secret)
		}
	}
}

func TestStreamSessionMT5DisconnectFallbackCooldownAndRecovery(t *testing.T) {
	f := testutil.New(t, false)
	_, _, account := createSyntheticMT5Account(t, f, 7_000_008_501)
	seedMT5Snapshot(t, f, account.ID, 2000)

	openWall := uint32(time.Now().Unix())
	firstSess := newFakeMT5Session(makeMT5ResultWithPositions(2000, []mt5.Position{
		{ID: 5001, Identifier: 5001, NativeTicket: 5001, Symbol: "XAUUSD", Side: 0, Digits: 2, OpenTime: openWall, VolumeUnits: 10_000_000, OpenPrice: 2500, CurrentPrice: 2501, Profit: 10.0},
	}))
	secondSess := newFakeMT5Session(makeMT5ResultWithPositions(2000, []mt5.Position{
		{ID: 5001, Identifier: 5001, NativeTicket: 5001, Symbol: "XAUUSD", Side: 0, Digits: 2, OpenTime: openWall, VolumeUnits: 10_000_000, OpenPrice: 2500, CurrentPrice: 2504, Profit: 40.0},
	}))

	var openCalls atomic.Int32
	var pollCalls atomic.Int32
	var logBuf lockedLogBuffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs:\n%s", logBuf.String())
		}
	})
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, nil, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            40 * time.Millisecond,
		Logger:                  logger,
		MetricsInterval:         60 * time.Millisecond,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamGracePeriod:       200 * time.Millisecond,
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		StreamCooldowns:         []time.Duration{180 * time.Millisecond, 400 * time.Millisecond},
		FetchMT5: func(_ context.Context, _ mt5.Config) (mt5.Result, error) {
			pollCalls.Add(1)
			return makeMT5ResultWithPositions(2000, []mt5.Position{
				{ID: 5001, Identifier: 5001, NativeTicket: 5001, Symbol: "XAUUSD", Side: 0, Digits: 2, OpenTime: openWall, VolumeUnits: 10_000_000, OpenPrice: 2500, CurrentPrice: 2502.5, Profit: 25.0},
			}), nil
		},
		OpenMT5Session: func(_ context.Context, _ mt5.Config, _ mt5.SessionOptions) (syncer.MT5StreamSession, error) {
			n := openCalls.Add(1)
			if n == 1 {
				return firstSess, nil
			}
			return secondSess, nil
		},
	})
	startEngine(t, engine)

	ch, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	// 1. Wait for first MT5 persistent session to connect and publish initial profit 10.0.
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return openCalls.Load() == 1 && ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "10"
	})

	// 2. Simulate unexpected disconnect -> must immediately fall back to hedged short-poll without dropping SSE subscriber.
	firstSess.disconnect(mt5.ErrConnection)
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return pollCalls.Load() >= 1 && ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "25"
	})

	// Ensure subscriber remained attached and received live updates continuously.
	select {
	case ev := <-ch:
		if ev.Kind == "stream_error" {
			t.Fatalf("unexpected stream_error during failover: %+v", ev.StreamError)
		}
	default:
	}

	// 3. After cooldown expires (180ms), persistent stream must automatically reconnect and resume pushing.
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return openCalls.Load() >= 2 && ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "40"
	})

	// Push a tick on recovered stream to verify live streaming is active again.
	secondSess.pushTick(makeMT5ResultWithPositions(2000, []mt5.Position{
		{ID: 5001, Identifier: 5001, NativeTicket: 5001, Symbol: "XAUUSD", Side: 0, Digits: 2, OpenTime: openWall, VolumeUnits: 10_000_000, OpenPrice: 2500, CurrentPrice: 2505, Profit: 50.0},
	}), "XAUUSD", 2505, 2505.2, false)
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "50"
	})

	eventually(t, func() bool {
		raw := logBuf.String()
		return strings.Contains(raw, `"stream_session_disconnected"`) &&
			strings.Contains(raw, `"fallback_to_polling":true`) &&
			strings.Contains(raw, `"stream_disconnects"`)
	})
}

func TestStreamSessionReconcileDriftPauseCancelAndMarketRest(t *testing.T) {
	f := testutil.New(t, false)
	_, _, account := createSyntheticMT5Account(t, f, 7_000_008_502)
	seedMT5Snapshot(t, f, account.ID, 1000)

	openWall := uint32(time.Now().Unix())
	steadyPos := []mt5.Position{
		{ID: 6001, Identifier: 6001, NativeTicket: 6001, Symbol: "EURUSD", Side: 0, Digits: 5, OpenTime: openWall, VolumeUnits: 10_000_000, OpenPrice: 1.1, CurrentPrice: 1.101, Profit: 10.0},
	}
	firstSess := newFakeMT5Session(makeMT5ResultWithPositions(1000, steadyPos))
	rebuiltSess := newFakeMT5Session(makeMT5ResultWithPositions(1050, steadyPos))
	thirdSess := newFakeMT5Session(makeMT5ResultWithPositions(1050, steadyPos))
	fourthSess := newFakeMT5Session(makeMT5ResultWithPositions(1050, steadyPos))
	sessionPool := []*fakeMT5Session{firstSess, rebuiltSess, thirdSess, fourthSess}

	var openCalls atomic.Int32
	var reconcileCalls atomic.Int32
	var logBuf lockedLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, nil, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            100 * time.Millisecond,
		Logger:                  logger,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamGracePeriod:       5 * time.Second,
		StreamReconcileInterval: 100 * time.Millisecond,
		StreamWatchCheckPeriod:  40 * time.Millisecond,
		FetchMT5: func(_ context.Context, _ mt5.Config) (mt5.Result, error) {
			reconcileCalls.Add(1)
			// Authoritative balance is 1050 (drifted from stream's 1000).
			return makeMT5ResultWithPositions(1050, steadyPos), nil
		},
		OpenMT5Session: func(_ context.Context, _ mt5.Config, _ mt5.SessionOptions) (syncer.MT5StreamSession, error) {
			idx := int(openCalls.Add(1) - 1)
			if idx < len(sessionPool) {
				return sessionPool[idx], nil
			}
			return newFakeMT5Session(makeMT5ResultWithPositions(1050, steadyPos)), nil
		},
	})
	startEngine(t, engine)

	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	// 1. Periodic reconciliation detects balance drift (1000 vs 1050), corrects LiveHub, and rebuilds stream.
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return reconcileCalls.Load() >= 1 && openCalls.Load() >= 2 && firstSess.isClosed() &&
			ok && latest.Balance != nil && latest.Balance.String() == "1050"
	})

	// 2. Bumping config_version must immediately close the active stream and rebuild with the new version.
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&storage.Account{}).Where("id = ?", account.ID).Update("config_version", gorm.Expr("config_version + 1")).Error
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return rebuiltSess.isClosed() && openCalls.Load() >= 3 && engine.ActiveStreamCount() == 1
	})

	// 3. Pausing the account must immediately close the active stream without waiting for the 5s grace period.
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&storage.Account{}).Where("id = ?", account.ID).Update("sync_enabled", false).Error
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return thirdSess.isClosed() && engine.ActiveStreamCount() == 0
	})

	// 4. Re-enable and verify Engine.Cancel(id) closes the active stream immediately (bypassing the 5s grace period).
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&storage.Account{}).Where("id = ?", account.ID).Update("sync_enabled", true).Error
	}); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return openCalls.Load() >= 4 && engine.ActiveStreamCount() == 1
	})
	unsub()
	engine.Cancel(account.ID)
	eventually(t, func() bool {
		return fourthSess.isClosed() && engine.ActiveStreamCount() == 0
	})

	raw := logBuf.String()
	if !strings.Contains(raw, `"stream_session_reconciled"`) || !strings.Contains(raw, `"drifted":true`) {
		t.Fatalf("expected reconciled drift log, got: %s", raw)
	}
	for _, reason := range []string{`"reconcile_rebuild"`, `"config_changed"`, `"paused"`, `"canceled"`} {
		if !strings.Contains(raw, reason) {
			t.Fatalf("expected close reason %s in logs, got: %s", reason, raw)
		}
	}
}

func TestStreamSessionMT5HistoryReuseAndFallback(t *testing.T) {
	f := testutil.New(t, false)
	serverRec, _, account := createSyntheticMT5Account(t, f, 7_000_008_503)
	seedMT5Snapshot(t, f, account.ID, 2000)

	day := time.Now().UTC().Truncate(24 * time.Hour)
	deals := testutil.MT5Deals(day)
	if _, err := f.Accounts.ConfirmServerTime(t.Context(), serverRec.ID, accounts.ServerTimeInput{
		Mode:          "manual",
		TimeZone:      "UTC",
		EffectiveDate: day.AddDate(0, 0, -2).Format(time.DateOnly),
	}); err != nil {
		t.Fatal(err)
	}

	var streamHistCalls atomic.Int32
	var shortHistCalls atomic.Int32
	var failStreamHistory atomic.Bool

	sess := newFakeMT5Session(makeMT5ResultWithPositions(2000, nil))
	sess.fetchHistory = func(_ context.Context, window mt5.HistoryRange) (mt5.HistoryResult, error) {
		streamHistCalls.Add(1)
		if failStreamHistory.Load() {
			return mt5.HistoryResult{}, errors.New("in-band history busy")
		}
		return testutil.MT5History(window, deals), nil
	}

	engine := syncer.New(f.Accounts, nil, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            100 * time.Millisecond,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamGracePeriod:       time.Second,
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		FetchMT5: func(_ context.Context, _ mt5.Config) (mt5.Result, error) {
			return makeMT5ResultWithPositions(2000, nil), nil
		},
		FetchMT5History: func(_ context.Context, _ mt5.Config, window mt5.HistoryRange) (mt5.HistoryResult, error) {
			shortHistCalls.Add(1)
			return testutil.MT5History(window, deals), nil
		},
		OpenMT5Session: func(_ context.Context, _ mt5.Config, _ mt5.SessionOptions) (syncer.MT5StreamSession, error) {
			return sess, nil
		},
	})
	startEngine(t, engine)

	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	eventually(t, func() bool {
		return engine.ActiveStreamCount() == 1
	})

	// Trigger daily report -> must reuse the active MT5 persistent session's FetchHistory.
	if err := f.Accounts.RequestDaily(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		detail, err := f.Accounts.Detail(t.Context(), account.ID, "")
		return err == nil && detail.Account.Daily.Report != nil && streamHistCalls.Load() >= 1
	})

	// Now make in-band FetchHistory fail -> must seamlessly fall back to short FetchMT5History without closing the stream.
	failStreamHistory.Store(true)
	if err := f.Accounts.RequestDaily(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return shortHistCalls.Load() >= 1
	})
	if sess.isClosed() || engine.ActiveStreamCount() != 1 {
		t.Fatal("in-band history fallback unexpectedly disrupted the healthy persistent MT5 session")
	}
}

func TestStreamSessionPermanentErrorDoesNotLoopReconnect(t *testing.T) {
	f := testutil.New(t, true)
	serverRec, endpoint := f.Server(t, "Synthetic-MT4-Perm")
	account := f.Account(t, serverRec, endpoint, 8405, "USD")

	// Seed an initial snapshot far from NextSyncAtMS so scheduled snapshot polling does not race.
	now := time.Now()
	seedJob, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedSnap, seedPos, err := syncer.Convert(seedJob, testutil.Result("USD"), now.UnixMilli()-20, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), seedJob, seedSnap, seedPos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var openCalls atomic.Int32
	var pollCalls atomic.Int32
	var logBuf lockedLogBuffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs:\n%s", logBuf.String())
		}
	})
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		pollCalls.Add(1)
		return testutil.Result("USD"), nil
	}, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            40 * time.Millisecond,
		Logger:                  logger,
		StreamCooldowns:         []time.Duration{40 * time.Millisecond},
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		OpenMT4Session: func(_ context.Context, _ mt4.Config, _ mt4.SessionOptions) (syncer.MT4StreamSession, error) {
			openCalls.Add(1)
			return nil, &mt4.Error{Code: mt4.ReadOnlyRequired, Operation: "authentication"}
		},
	})
	startEngine(t, engine)

	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	eventually(t, func() bool {
		detail, err := f.Accounts.Detail(t.Context(), account.ID, "")
		return err == nil && !detail.Account.SyncEnabled
	})

	time.Sleep(150 * time.Millisecond)
	if openCalls.Load() != 1 {
		t.Fatalf("expected permanent error to stop immediately with 1 open attempt, got %d", openCalls.Load())
	}
	if pollCalls.Load() != 0 {
		t.Fatalf("expected permanent error not to fall back to polling, got %d poll calls", pollCalls.Load())
	}
	raw := logBuf.String()
	if !strings.Contains(raw, `"stream_session_disconnected"`) || !strings.Contains(raw, `"fallback_to_polling":false`) {
		t.Fatalf("expected permanent stream disconnect log, got: %s", raw)
	}
}

func TestStreamSessionUnsupportedProtocolFallsBackWithoutDisablingAccount(t *testing.T) {
	f := testutil.New(t, true)
	serverRec, endpoint := f.Server(t, "Synthetic-MT4-UnsupportedStream")
	account := f.Account(t, serverRec, endpoint, 8406, "USD")

	now := time.Now()
	openWall := uint32(now.Unix())
	seedJob, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedRes := makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 2001, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 3.0},
	})
	seedSnap, seedPos, err := syncer.Convert(seedJob, seedRes, now.UnixMilli()-20, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), seedJob, seedSnap, seedPos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	sess := newFakeMT4Session(makeMT4ResultWithTrades(1000, []mt4.Trade{
		{Ticket: 2001, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 5.0},
	}))

	var pollCalls atomic.Int32
	var logBuf lockedLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		pollCalls.Add(1)
		return makeMT4ResultWithTrades(1000, []mt4.Trade{
			{Ticket: 2001, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: openWall, Profit: 8.5},
		}), nil
	}, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            40 * time.Millisecond,
		Logger:                  logger,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamCooldowns:         []time.Duration{5 * time.Second},
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		OpenMT4Session: func(_ context.Context, _ mt4.Config, _ mt4.SessionOptions) (syncer.MT4StreamSession, error) {
			return sess, nil
		},
	})
	startEngine(t, engine)

	ch, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	// 1. Wait for active MT4 stream to publish initial profit 5.0.
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "5"
	})

	// 2. Simulate an unknown/unsupported push opcode on the live stream.
	sess.disconnect(&mt4.Error{
		Code:      mt4.UnsupportedProtocol,
		Operation: "stream",
		NetClass:  mt4.NetErrProtocolParse,
	}, mt4.NetErrProtocolParse)

	// 3. Must NOT disable account; must seamlessly fall back to short-poll hedged collection.
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return pollCalls.Load() >= 1 && ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "8.5"
	})

	detail, err := f.Accounts.Detail(t.Context(), account.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Account.SyncEnabled {
		t.Fatal("unsupported stream opcode erroneously disabled account sync_enabled")
	}
	if counts := engine.Health().NetErrorCounts(account.ID, endpoint.ID); len(counts) != 0 {
		t.Fatalf("stream-layer incompatibility should not penalize endpoint health circuit, got %+v", counts)
	}
	select {
	case ev := <-ch:
		if ev.Kind == "stream_error" {
			t.Fatalf("unexpected terminal stream_error during stream incompatibility fallback: %+v", ev.StreamError)
		}
	default:
	}

	raw := logBuf.String()
	if !strings.Contains(raw, `"stream_session_disconnected"`) ||
		!strings.Contains(raw, `"fallback_to_polling":true`) ||
		!strings.Contains(raw, `"protocol_parse"`) {
		t.Fatalf("expected fallback_to_polling=true protocol_parse log, got: %s", raw)
	}
}

func TestStreamSessionReconcileDetectsSwapDriftAndRebuilds(t *testing.T) {
	f := testutil.New(t, true)
	serverRec, endpoint := f.Server(t, "Synthetic-MT5-SwapDrift")
	account := f.Account(t, serverRec, endpoint, 8409, "USC")

	now := time.Now()
	openWall := uint32(now.Unix())
	seedJob, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedRes := makeMT4ResultWithTrades(50000, []mt4.Trade{
		{Ticket: 9101, Symbol: "XAUUSD.c", Command: 1, VolumeHundredths: 1, OpenTime: openWall, Profit: -6.88, Swap: 0},
	})
	seedSnap, seedPos, err := syncer.Convert(seedJob, seedRes, now.UnixMilli()-20, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), seedJob, seedSnap, seedPos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var openCalls atomic.Int32
	var logBuf lockedLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		// Authoritative reconcile reports overnight rollover swap = -3.20.
		return makeMT4ResultWithTrades(50000, []mt4.Trade{
			{Ticket: 9101, Symbol: "XAUUSD.c", Command: 1, VolumeHundredths: 1, OpenTime: openWall, Profit: -6.88, Swap: -3.20},
		}), nil
	}, syncer.Options{
		Interval:                time.Hour,
		LiveInterval:            40 * time.Millisecond,
		Logger:                  logger,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamReconcileInterval: 60 * time.Millisecond,
		StreamWatchCheckPeriod:  time.Hour,
		OpenMT4Session: func(_ context.Context, _ mt4.Config, _ mt4.SessionOptions) (syncer.MT4StreamSession, error) {
			n := openCalls.Add(1)
			swap := 0.0
			if n >= 2 {
				swap = -3.20
			}
			return newFakeMT4Session(makeMT4ResultWithTrades(50000, []mt4.Trade{
				{Ticket: 9101, Symbol: "XAUUSD.c", Command: 1, VolumeHundredths: 1, OpenTime: openWall, Profit: -6.88, Swap: swap},
			})), nil
		},
	})
	startEngine(t, engine)

	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	// Reconcile must detect the swap change (-3.20 vs 0.0), trigger rebuild (openCalls >= 2),
	// and publish updated floating net profit (-10.08).
	eventually(t, func() bool {
		latest, ok := f.Accounts.LiveHub().Latest(account.ID)
		return openCalls.Load() >= 2 && ok && latest.FloatingProfit != nil && latest.FloatingProfit.String() == "-10.08"
	})

	raw := logBuf.String()
	if !strings.Contains(raw, `"stream_session_reconciled"`) ||
		!strings.Contains(raw, `"drifted":true`) ||
		!strings.Contains(raw, `"needs_rebuild":true`) {
		t.Fatalf("expected swap drift rebuild log, got: %s", raw)
	}
}
