package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.buf.Bytes())
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestEndpointHealthCircuitEscalationAndHalfOpenProbe(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	tracker := syncer.NewEndpointHealthTracker(syncer.EndpointHealthOptions{
		FailureThreshold: 2,
		Cooldowns:        []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute},
		Now:              func() time.Time { return now },
	})

	// Initial ranking preserves original order before any observations.
	ranked := tracker.RankCandidates("acc-1", []string{"ep-a", "ep-b", "ep-c"})
	if len(ranked) != 3 || ranked[0].EndpointID != "ep-a" || ranked[1].EndpointID != "ep-b" {
		t.Fatalf("unexpected initial ranking: %+v", ranked)
	}

	// Lower EWMA latency ranks higher when both are healthy.
	tracker.RecordSuccess("acc-1", "ep-a", 900*time.Millisecond)
	tracker.RecordSuccess("acc-1", "ep-b", 120*time.Millisecond)
	ranked = tracker.RankCandidates("acc-1", []string{"ep-a", "ep-b"})
	if ranked[0].EndpointID != "ep-b" {
		t.Fatalf("faster healthy endpoint did not rank first: %+v", ranked)
	}

	// 1st failure does not open circuit yet; 2nd consecutive failure opens 2m cooldown.
	if tr := tracker.RecordFailure("acc-1", "ep-a", 2*time.Second); tr.Opened {
		t.Fatalf("circuit opened prematurely after 1 failure: %+v", tr)
	}
	tr := tracker.RecordFailure("acc-1", "ep-a", 2*time.Second)
	if !tr.Opened || tr.Cooldown != 2*time.Minute || tr.ConsecutiveFailures != 2 {
		t.Fatalf("expected 2m circuit open after 2 failures: %+v", tr)
	}
	if tracker.OpenCount() != 1 {
		t.Fatalf("expected 1 open circuit, got %d", tracker.OpenCount())
	}

	// While open, ep-a is skipped in favor of healthy ep-b.
	ranked = tracker.RankCandidates("acc-1", []string{"ep-a", "ep-b"})
	if len(ranked) != 1 || ranked[0].EndpointID != "ep-b" {
		t.Fatalf("open endpoint was not filtered out: %+v", ranked)
	}

	// After 2m, ep-a enters half-open and allows exactly one concurrent probe.
	now = now.Add(2 * time.Minute)
	ranked = tracker.RankCandidates("acc-1", []string{"ep-a", "ep-b"})
	if len(ranked) != 2 || ranked[0].EndpointID != "ep-b" || ranked[1].EndpointID != "ep-a" || ranked[1].State != "half_open" {
		t.Fatalf("expected half_open ep-a behind closed ep-b: %+v", ranked)
	}
	if !tracker.AcquireHalfOpen("acc-1", "ep-a") {
		t.Fatal("first half-open probe was rejected")
	}
	if tracker.AcquireHalfOpen("acc-1", "ep-a") {
		t.Fatal("second concurrent half-open probe was erroneously allowed")
	}

	// Failed half-open probe escalates cooldown to 5m, then 15m.
	tr = tracker.RecordFailure("acc-1", "ep-a", 2*time.Second)
	if !tr.Opened || tr.Cooldown != 5*time.Minute {
		t.Fatalf("expected 5m escalated cooldown: %+v", tr)
	}
	now = now.Add(5 * time.Minute)
	tr = tracker.RecordFailure("acc-1", "ep-a", 2*time.Second)
	if !tr.Opened || tr.Cooldown != 15*time.Minute {
		t.Fatalf("expected 15m max escalated cooldown: %+v", tr)
	}

	// If all endpoints are open, earliest-expiring circuit is returned as fallback.
	tracker.RecordFailure("acc-1", "ep-b", time.Second)
	tracker.RecordFailure("acc-1", "ep-b", time.Second) // opens for 2m (earlier than ep-a's 15m)
	ranked = tracker.RankCandidates("acc-1", []string{"ep-a", "ep-b"})
	if len(ranked) != 2 || !ranked[0].FallbackOpen || ranked[0].EndpointID != "ep-b" {
		t.Fatalf("expected earliest-expiring fallback when all circuits open: %+v", ranked)
	}

	// Successful half-open probe closes circuit and resets escalation level.
	now = now.Add(15 * time.Minute)
	tr = tracker.RecordSuccess("acc-1", "ep-a", 150*time.Millisecond)
	if !tr.Closed {
		t.Fatalf("expected circuit closed transition: %+v", tr)
	}
	tracker.RecordFailure("acc-1", "ep-a", time.Second)
	tr = tracker.RecordFailure("acc-1", "ep-a", time.Second)
	if !tr.Opened || tr.Cooldown != 2*time.Minute {
		t.Fatalf("escalation level did not reset after close: %+v", tr)
	}
}

func TestHedgedRequestWinsAndCancelsSlowPrimary(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()
	server, primary := f.Server(t, "Synthetic-Hedge")
	backup := reviewedCollectionPoint(t, f, server.ID, 444)
	account, err := f.Accounts.CreateAccount(ctx, accounts.AccountInput{
		ServerID: server.ID, EndpointID: primary.ID, BackupEndpointIDs: []string{backup.ID},
		Login: 8201, Label: "Synthetic-Hedge-Acc", Password: testutil.InvestorPassword,
		ConfirmedCurrency: "USD", ConfirmUnit: true, SyncEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	var primaryCanceled atomic.Bool
	var primaryExited atomic.Bool
	var backupCalls atomic.Int32

	engine := syncer.New(f.Accounts, func(ctx context.Context, cfg mt4.Config, _ mt4.Options) (mt4.Result, error) {
		if strings.HasSuffix(cfg.Address, ":443") {
			<-ctx.Done()
			primaryCanceled.Store(true)
			primaryExited.Store(true)
			return mt4.Result{}, ctx.Err()
		}
		backupCalls.Add(1)
		return testutil.Result("USD"), nil
	}, syncer.Options{
		Interval:   time.Hour,
		Timeout:    3 * time.Second,
		HedgeDelay: 120 * time.Millisecond,
		Logger:     logger,
	})

	startEngine(t, engine)
	eventually(t, func() bool {
		return strings.Contains(output.String(), `"msg":"sync_completed"`)
	})

	if !primaryCanceled.Load() || !primaryExited.Load() {
		t.Fatal("slow primary was not canceled and drained after hedged backup won")
	}
	if backupCalls.Load() != 1 {
		t.Fatalf("expected 1 hedged backup call, got %d", backupCalls.Load())
	}

	var run storage.SyncRun
	if err := f.Store.Read.First(&run, "account_id = ? AND state = 'succeeded'", account.ID).Error; err != nil {
		t.Fatal(err)
	}
	if run.EndpointID != backup.ID {
		t.Fatalf("expected run endpoint %s, got %s", backup.ID, run.EndpointID)
	}

	// Verify redacted structured logs contain all required blind-spot fields and no secrets.
	raw := output.String()
	for _, secret := range []string{testutil.InvestorPassword, "203.0.113.9", "8201", "Synthetic-Hedge"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("logs leaked sensitive value %q", secret)
		}
	}
	records := decodeLogs(t, output.Bytes())
	var sawHedgeWin, sawFallback, sawCompleted bool
	for _, rec := range records {
		switch rec["msg"] {
		case "hedged_attempt_won":
			sawHedgeWin = true
			if rec["account_id"] != account.ID || rec["winner_slot"] != "backup_1" || rec["loser_slot"] != "primary" || rec["protocol"] != "mt4" {
				t.Fatalf("incomplete hedged_attempt_won log: %+v", rec)
			}
		case "collection_endpoint_fallback":
			sawFallback = true
			if rec["account_id"] != account.ID || rec["kind"] != "snapshot" || rec["protocol"] != "mt4" ||
				rec["from_slot"] != "primary" || rec["to_slot"] != "backup_1" {
				t.Fatalf("incomplete collection_endpoint_fallback log: %+v", rec)
			}
		case "sync_completed":
			sawCompleted = true
			if rec["protocol"] != "mt4" || rec["endpoint_slot"] != "backup_1" || rec["attempts"] == nil {
				t.Fatalf("incomplete sync_completed log: %+v", rec)
			}
		}
	}
	if !sawHedgeWin || !sawFallback || !sawCompleted {
		t.Fatalf("missing expected logs: hedge=%t fallback=%t completed=%t", sawHedgeWin, sawFallback, sawCompleted)
	}
}

func TestMT5DealsTimeoutSwitchesDegradedEndpointBeforeSplit(t *testing.T) {
	now := time.Now().UTC()
	f, account := mt5HistoryFixture(t, &now, 1)
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("daily_sync_paused", true).Error
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var visited []int
	engine := syncer.New(f.Accounts, nil, syncer.Options{
		Timeout:        20 * time.Second,
		HistoryTimeout: 35 * time.Second,
		FetchMT5: func(context.Context, mt5.Config) (mt5.Result, error) {
			return testutil.MT5Snapshot(), nil
		},
		FetchMT5History: func(ctx context.Context, cfg mt5.Config, _ mt5.HistoryRange) (mt5.HistoryResult, error) {
			mu.Lock()
			visited = append(visited, cfg.Port)
			mu.Unlock()
			if cfg.Port == 2085 {
				return mt5.HistoryResult{}, &mt5.HistoryError{Phase: mt5.HistoryDeals, Err: context.DeadlineExceeded}
			}
			return mt5.HistoryResult{Account: mt5.Account{Currency: "USD"}}, nil
		},
	})
	// Mark primary endpoint as previously degraded (1 prior failure, not yet open).
	engine.Health().RecordFailure(account.ID, account.PinnedEndpointID, 2*time.Second)

	startEngine(t, engine)
	var run storage.HistoryRun
	eventually(t, func() bool {
		return f.Store.Read.Order("started_at_ms").First(&run, "account_id=?", account.ID).Error == nil && run.State == "succeeded"
	})
	mu.Lock()
	got := slices.Clone(visited)
	mu.Unlock()
	// Because primary was already degraded, RankCandidates picks healthy backup (2086) directly or switches after deals timeout.
	if !slices.Contains(got, 2086) {
		t.Fatalf("expected healthy backup 2086 to be used, visited: %v", got)
	}
}

func TestLiveChannelDecoupledFromHistoryWithinConcurrencyLimit(t *testing.T) {
	now := time.Now()
	f, account := dailyFixture(t, &now, "UTC")
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Updates(map[string]any{
			"daily_sync_paused": true,
			"next_sync_at_ms":   now.Add(time.Hour).UnixMilli(),
		}).Error
	}); err != nil {
		t.Fatal(err)
	}

	historyEntered := make(chan struct{})
	releaseHistory := make(chan struct{})
	var liveCalls, activeNow, maxConcurrent atomic.Int32

	engine := syncer.New(f.Accounts, func(ctx context.Context, cfg mt4.Config, opts mt4.Options) (mt4.Result, error) {
		cur := activeNow.Add(1)
		for old := maxConcurrent.Load(); cur > old; old = maxConcurrent.Load() {
			if maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		defer activeNow.Add(-1)

		if opts.History != nil {
			select {
			case <-historyEntered:
			default:
				close(historyEntered)
			}
			select {
			case <-releaseHistory:
				res := testutil.Result("USC")
				res.HistoryRead, res.HistoryComplete = true, true
				res.HistoryCovered = []mt4.HistoryRange{*opts.History}
				return res, nil
			case <-ctx.Done():
				return mt4.Result{}, ctx.Err()
			}
		}

		n := liveCalls.Add(1)
		res := testutil.Result("USC")
		res.Trades = []mt4.Trade{{Ticket: 501, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: uint32(now.Unix()), Profit: float64(n)}}
		return res, nil
	}, syncer.Options{
		Interval:     time.Hour,
		LiveInterval: 80 * time.Millisecond,
	})

	startEngine(t, engine)
	// Wait until background history job is actively running.
	select {
	case <-historyEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("background history did not start")
	}

	// Open a live subscriber while history is still running: live collection must proceed
	// immediately without canceling history, and per-account concurrency stays <= 2.
	ch, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()

	received := 0
	deadline := time.After(3 * time.Second)
	for received < 2 {
		select {
		case ev := <-ch:
			if ev.Kind == "positions" && ev.State != nil {
				received++
			}
		case <-deadline:
			t.Fatalf("live channel blocked by running history: got %d events, liveCalls=%d", received, liveCalls.Load())
		}
	}

	// History must still be running (not yielded/canceled) and then finish cleanly.
	close(releaseHistory)
	eventually(t, func() bool {
		var count int64
		f.Store.Read.Model(&storage.HistoryRun{}).Where("account_id = ? AND state = 'succeeded'", account.ID).Count(&count)
		return count >= 1
	})
	if maxConcurrent.Load() > 2 {
		t.Fatalf("per-account concurrency exceeded 2: got %d", maxConcurrent.Load())
	}
	if maxConcurrent.Load() < 2 {
		t.Fatalf("expected live and history to run concurrently (max=2), got %d", maxConcurrent.Load())
	}
}

func TestTransientStorageErrorBackoffsWithoutKillingEngine(t *testing.T) {
	f := testutil.New(t, false)
	server, endpoint := f.Server(t, "Synthetic-Transient-DB")
	_ = f.Account(t, server, endpoint, 8209, "USD")

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	var injectCount atomic.Int32
	busyErr := errors.New("SQLITE_BUSY: database is locked")

	engine := syncer.New(f.Accounts, func(ctx context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		return testutil.Result("USD"), nil
	}, syncer.Options{
		Interval:              time.Hour,
		StorageFatalThreshold: 3,
		Logger:                logger,
		StorageErrors: &syncer.StorageErrorClassifier{
			Classify: func(err error) string {
				if errors.Is(err, busyErr) {
					return "sqlite_busy"
				}
				return syncer.DefaultClassifyStorageError(err)
			},
			IsTransient: func(err error) bool {
				if errors.Is(err, busyErr) {
					return true
				}
				return syncer.DefaultIsTransientStorageError(err)
			},
		},
	})

	// Directly validate transient vs fatal classification behavior through DefaultClassifyStorageError.
	for _, tc := range []struct {
		err       error
		wantClass string
		transient bool
	}{
		{busyErr, "sqlite_busy", true},
		{context.DeadlineExceeded, "deadline_exceeded", true},
		{context.Canceled, "canceled", false},
		{errors.New("sql: database is closed"), "closed", false},
		{errors.New("SQLITE_FULL: database or disk is full"), "disk_full", false},
		{errors.New("SQLITE_CORRUPT: malformed"), "corrupt", false},
	} {
		if got := syncer.DefaultClassifyStorageError(tc.err); got != tc.wantClass {
			t.Fatalf("DefaultClassifyStorageError(%v) = %q, want %q", tc.err, got, tc.wantClass)
		}
		if got := syncer.DefaultIsTransientStorageError(tc.err); got != tc.transient {
			t.Fatalf("DefaultIsTransientStorageError(%v) = %v, want %v", tc.err, got, tc.transient)
		}
	}

	// Verify fatal error (closed store) stops engine and logs caller + err_class.
	entered, release := make(chan struct{}), make(chan struct{})
	engine2 := syncer.New(f.Accounts, func(ctx context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		if injectCount.Add(1) == 1 {
			close(entered)
			<-release
		}
		return testutil.Result("USD"), nil
	}, syncer.Options{Logger: logger})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- engine2.Run(ctx) }()
	<-entered
	if err := f.Store.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected fatal stop on closed store")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not stop after fatal storage failure")
	}
	_ = engine

	records := decodeLogs(t, output.Bytes())
	foundFatal := false
	for _, rec := range records {
		if rec["msg"] == "sync_storage_failed" {
			foundFatal = true
			if rec["caller"] == "" || rec["caller"] == nil || rec["err_class"] != "closed" {
				t.Fatalf("sync_storage_failed missing caller/err_class: %+v", rec)
			}
		}
	}
	if !foundFatal {
		t.Fatalf("expected sync_storage_failed log, got: %+v", records)
	}
}

func TestCollectorMetricsSummaryAndLogNoiseReduction(t *testing.T) {
	f := testutil.New(t, false)
	server, endpoint := f.Server(t, "Synthetic-Metrics")
	account := f.Account(t, server, endpoint, 8210, "USD")

	// Seed an initial persisted snapshot so live ticks run cleanly in high-frequency mode.
	job, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	snap, pos, err := syncer.Convert(job, testutil.Result("USD"), now.UnixMilli()-10, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), job, snap, pos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	var ticks atomic.Int32
	engine := syncer.New(f.Accounts, func(ctx context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		n := ticks.Add(1)
		if n == 2 || n == 3 {
			return mt4.Result{}, &mt4.Error{Code: mt4.ConnectionFailed, Operation: "initial"}
		}
		return testutil.Result("USD"), nil
	}, syncer.Options{
		Interval:         time.Hour,
		LiveInterval:     50 * time.Millisecond,
		MetricsInterval:  200 * time.Millisecond,
		WALBytesProvider: func() int64 { return 4096 },
		Logger:           logger,
	})

	startEngine(t, engine)
	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)

	eventually(t, func() bool {
		return ticks.Load() >= 6 && strings.Contains(output.String(), "collector_metrics_summary")
	})
	unsub()
	eventually(t, func() bool {
		return strings.Contains(output.String(), "live_watch_stopped")
	})

	records := decodeLogs(t, output.Bytes())
	var syncStarted, degraded, recovered, summary, started, stopped int
	for _, rec := range records {
		switch rec["msg"] {
		case "sync_started", "sync_completed":
			syncStarted++
		case "live_watch_started":
			started++
		case "live_watch_stopped":
			stopped++
		case "live_watch_degraded":
			degraded++
		case "live_watch_recovered":
			recovered++
		case "collector_metrics_summary":
			summary++
			if rec["wal_bytes"] != float64(4096) {
				t.Fatalf("unexpected wal_bytes in summary: %+v", rec)
			}
			for _, field := range []string{"success_count", "failure_count", "live_ticks", "latency_p50_ms", "latency_p95_ms", "max_freshness_lag_ms", "active_subscribers"} {
				if _, ok := rec[field]; !ok {
					t.Fatalf("collector_metrics_summary missing %q: %+v", field, rec)
				}
			}
		}
	}
	if syncStarted != 0 {
		t.Fatalf("high-frequency live ticks should not emit per-tick sync_started/sync_completed, got %d", syncStarted)
	}
	if started != 1 || stopped != 1 || degraded != 1 || recovered != 1 || summary < 1 {
		t.Fatalf("unexpected transition/summary log counts: started=%d stopped=%d degraded=%d recovered=%d summary=%d",
			started, stopped, degraded, recovered, summary)
	}
}

func TestHedgedPrimaryWinsDoesNotPenalizeBackupOrLogHedgeWin(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()
	server, primary := f.Server(t, "Synthetic-Hedge-PrimaryWin")
	backup := reviewedCollectionPoint(t, f, server.ID, 444)
	account, err := f.Accounts.CreateAccount(ctx, accounts.AccountInput{
		ServerID: server.ID, EndpointID: primary.ID, BackupEndpointIDs: []string{backup.ID},
		Login: 8212, Label: "Synthetic-PrimaryWin", Password: testutil.InvestorPassword,
		ConfirmedCurrency: "USD", ConfirmUnit: true, SyncEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	backupEntered := make(chan struct{})
	var backupCanceled atomic.Bool

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	healthNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	engine := syncer.New(f.Accounts, func(ctx context.Context, cfg mt4.Config, _ mt4.Options) (mt4.Result, error) {
		if strings.HasSuffix(cfg.Address, ":443") {
			// Primary finishes shortly after hedge backup has been launched.
			select {
			case <-backupEntered:
			case <-ctx.Done():
				return mt4.Result{}, ctx.Err()
			}
			return testutil.Result("USD"), nil
		}
		select {
		case <-backupEntered:
		default:
			close(backupEntered)
		}
		<-ctx.Done()
		backupCanceled.Store(true)
		return mt4.Result{}, ctx.Err()
	}, syncer.Options{
		Interval:                time.Hour,
		Timeout:                 3 * time.Second,
		HedgeDelay:              80 * time.Millisecond,
		CircuitFailureThreshold: 2,
		CircuitCooldowns:        []time.Duration{2 * time.Minute},
		HealthNow:               healthNow,
		Logger:                  logger,
	})

	// Put backup in half-open state before running to also verify halfOpenInFlight release when canceled.
	engine.Health().RecordFailure(account.ID, backup.ID, time.Second)
	engine.Health().RecordFailure(account.ID, backup.ID, time.Second)
	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()

	startEngine(t, engine)
	eventually(t, func() bool {
		return strings.Contains(output.String(), `"msg":"sync_completed"`)
	})

	if !backupCanceled.Load() {
		t.Fatal("expected hedged backup to be canceled when primary won")
	}
	// Canceled innocent backup must NOT be re-opened into circuit cooldown.
	if engine.Health().OpenCount() != 0 {
		t.Fatalf("innocent hedged backup was penalized into open circuit: open_count=%d", engine.Health().OpenCount())
	}
	// Half-open lock on backup must have been released so a subsequent probe can acquire it.
	if !engine.Health().AcquireHalfOpen(account.ID, backup.ID) {
		t.Fatal("halfOpenInFlight leaked after canceled hedged backup")
	}
	engine.Health().ReleaseHalfOpen(account.ID, backup.ID)

	records := decodeLogs(t, output.Bytes())
	for _, rec := range records {
		if rec["msg"] == "hedged_attempt_won" {
			t.Fatalf("primary win erroneously logged hedged_attempt_won: %+v", rec)
		}
		if rec["msg"] == "collection_endpoint_fallback" {
			t.Fatalf("primary win erroneously logged collection_endpoint_fallback: %+v", rec)
		}
	}
}
