package app_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt5"
	"portexa/tests/testutil"
)

func TestMT5TimeoutDoesNotBisectTo2sOrBlockMicroSlice(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	f, account := mt5HistoryFixture(t, &now, 0)

	// Claim once to initialize server day and coverage, then replace with
	// synthetic small slices (60s floor and 2s micro-slice).
	root, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	day := root.Day
	if err := f.Accounts.FailHistory(ctx, root, accounts.Failure{Code: "snapshot_deadline", Operation: "history", Canceled: true}, false); err != nil {
		t.Fatal(err)
	}

	slice60 := storage.HistoryCoverage{
		ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
		TimeRulesetID: day.TimeRulesetID, ParentID: &root.Coverage.ID,
		StartWall: day.CurrentWall - 120, EndWall: day.CurrentWall - 60, State: "pending",
	}
	slice2 := storage.HistoryCoverage{
		ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
		TimeRulesetID: day.TimeRulesetID, ParentID: &root.Coverage.ID,
		StartWall: day.CurrentWall - 60, EndWall: day.CurrentWall - 58, State: "pending",
	}
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		if err := tx.Model(&account).Update("included_at_ms", now.Add(-time.Hour).UnixMilli()).Error; err != nil {
			return err
		}
		if err := tx.Model(&storage.HistoryCoverage{}).Where("account_id=?", account.ID).Update("state", "split").Error; err != nil {
			return err
		}
		return tx.Create(&[]storage.HistoryCoverage{slice60, slice2}).Error
	}); err != nil {
		t.Fatal(err)
	}

	// Claim the 2s micro-slice first (more recent start_wall in the recent band).
	now = now.Add(6 * time.Second)
	job2, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || job2.Coverage.ID != slice2.ID {
		t.Fatalf("expected 2s slice %q, got %q: %v", slice2.ID, job2.Coverage.ID, err)
	}
	// Even with split=true, a timeout on a 2s slice must stay retryable (failed)
	// with escalating backoff, never transitioning to blocked.
	if err := f.Accounts.FailHistory(ctx, job2, accounts.Failure{Code: "timeout", Operation: "history"}, true); err != nil {
		t.Fatal(err)
	}
	var got2 storage.HistoryCoverage
	if err := f.Store.Read.First(&got2, "id=?", slice2.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got2.State != "failed" || got2.FailureCount != 1 || got2.NextAttemptAtMS != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("2s timeout unexpectedly blocked or wrong backoff: %+v", got2)
	}

	// Because slice60 is still due, the micro-slice's 1m backoff must not freeze
	// the account's next_history_sync_at_ms for a full minute.
	var acc storage.Account
	if err := f.Store.Read.First(&acc, "id=?", account.ID).Error; err != nil {
		t.Fatal(err)
	}
	if acc.NextHistorySyncAtMS > now.Add(5*time.Second).UnixMilli() {
		t.Fatalf("micro-slice timeout backoff stalled other due windows: next_history_sync_at_ms=%d, now=%d", acc.NextHistorySyncAtMS, now.UnixMilli())
	}

	// Claim the 60s slice and verify timeout does not split at the 60s floor.
	now = now.Add(6 * time.Second)
	job60, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || job60.Coverage.ID != slice60.ID {
		t.Fatalf("expected 60s slice %q, got %q: %v", slice60.ID, job60.Coverage.ID, err)
	}
	if err := f.Accounts.FailHistory(ctx, job60, accounts.Failure{Code: "timeout", Operation: "history"}, true); err != nil {
		t.Fatal(err)
	}
	var got60 storage.HistoryCoverage
	if err := f.Store.Read.First(&got60, "id=?", slice60.ID).Error; err != nil {
		t.Fatal(err)
	}
	var children int64
	if err := f.Store.Read.Model(&storage.HistoryCoverage{}).Where("parent_id=?", slice60.ID).Count(&children).Error; err != nil {
		t.Fatal(err)
	}
	if got60.State != "failed" || children != 0 || got60.NextAttemptAtMS != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("60s slice should not bisect on timeout: %+v children=%d", got60, children)
	}

	// Advance past backoff: second timeout on slice2 escalates to 5m backoff.
	now = now.Add(time.Minute)
	job2Retry, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || job2Retry.Coverage.ID != slice2.ID {
		t.Fatalf("expected retry of 2s slice %q, got %q: %v", slice2.ID, job2Retry.Coverage.ID, err)
	}
	if err := f.Accounts.FailHistory(ctx, job2Retry, accounts.Failure{Code: "timeout", Operation: "history"}, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&got2, "id=?", slice2.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got2.State != "failed" || got2.FailureCount != 2 || got2.NextAttemptAtMS != now.Add(5*time.Minute).UnixMilli() {
		t.Fatalf("second timeout did not escalate backoff cleanly: %+v", got2)
	}

	// Complete slice60 so slice2 is next after its 5m backoff, then verify
	// a genuine resource_limit on a 2s slice still marks blocked.
	now = now.Add(6 * time.Second)
	job60Retry, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || job60Retry.Coverage.ID != slice60.ID {
		t.Fatalf("expected retry of 60s slice %q, got %q: %v", slice60.ID, job60Retry.Coverage.ID, err)
	}
	if err := f.Accounts.PublishHistory(ctx, job60Retry, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	job2Limit, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || job2Limit.Coverage.ID != slice2.ID {
		t.Fatalf("expected 2s slice %q after backoff, got %q: %v", slice2.ID, job2Limit.Coverage.ID, err)
	}
	if err := f.Accounts.FailHistory(ctx, job2Limit, accounts.Failure{Code: "resource_limit", Operation: string(mt5.HistoryDeals)}, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&got2, "id=?", slice2.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got2.State != "blocked" {
		t.Fatalf("genuine 2s resource_limit should still block, got %q", got2.State)
	}
}

func TestMT5DealsInterruptedBySnapshotDeadlineYieldsWithoutSplitting(t *testing.T) {
	now := time.Now().UTC()
	f, account := mt5HistoryFixture(t, &now, 0)
	// Next snapshot is due in DailyAdmissionLead + 250ms, so HistoryDue admits
	// the account immediately while fetchCtx's snapshot deadline
	// (NextSyncAtMS - DailySnapshotGuard ≈ 20.25s) expires well before the
	// 35s HistoryTimeout.
	snapAt := time.Now().Add(accounts.DailyAdmissionLead + 250*time.Millisecond).UnixMilli()
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Updates(map[string]any{
			"daily_sync_paused":       true,
			"next_sync_at_ms":         snapAt,
			"next_history_sync_at_ms": 0,
		}).Error
	}); err != nil {
		t.Fatal(err)
	}
	f.Accounts.Now = time.Now

	entered := make(chan struct{}, 1)
	engine := syncer.New(f.Accounts, nil, syncer.Options{
		HistoryTimeout: 35 * time.Second,
		FetchMT5: func(context.Context, mt5.Config) (mt5.Result, error) {
			return testutil.MT5Snapshot(), nil
		},
		FetchMT5History: func(ctx context.Context, _ mt5.Config, _ mt5.HistoryRange) (mt5.HistoryResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return mt5.HistoryResult{}, &mt5.HistoryError{Phase: mt5.HistoryDeals, Err: ctx.Err()}
		},
	})

	startEngine(t, engine)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("history fetch did not start")
	}

	var run storage.HistoryRun
	waitUntil := time.Now().Add(25 * time.Second)
	for {
		if f.Store.Read.Order("started_at_ms").First(&run, "account_id=?", account.ID).Error == nil && run.State != "running" {
			break
		}
		if time.Now().After(waitUntil) {
			t.Fatal("history run did not terminate at snapshot deadline")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if run.State != "canceled" || run.ErrorCode == nil || *run.ErrorCode != "snapshot_deadline" {
		t.Fatalf("expected snapshot_deadline cancel during deals, got state=%q code=%v", run.State, run.ErrorCode)
	}
	var cov storage.HistoryCoverage
	if err := f.Store.Read.First(&cov, "id=?", run.CoverageID).Error; err != nil {
		t.Fatal(err)
	}
	if cov.State != "pending" {
		t.Fatalf("snapshot deadline cutoff must not split coverage: got state=%q", cov.State)
	}
	var children int64
	if err := f.Store.Read.Model(&storage.HistoryCoverage{}).Where("parent_id=?", cov.ID).Count(&children).Error; err != nil {
		t.Fatal(err)
	}
	if children != 0 {
		t.Fatalf("expected 0 split children on snapshot deadline yield, got %d", children)
	}
}

func TestMT5Blocked2sMicroSlicesAutoRecoverWithBackoffAndCap(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f, account := mt5HistoryFixture(t, &now, 0)

	// Mark the initial day windows complete so only our synthetic blocked slices remain.
	for i := 0; i < 2; i++ {
		job, err := f.Accounts.ClaimHistory(ctx, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Accounts.PublishHistory(ctx, job, nil, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}

	var server storage.Server
	if err := f.Store.Read.First(&server, "id=?", account.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	rulesetID := *server.ActiveTimeRulesetID
	baseWall := uint32(time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).Unix())
	// Set included_at_ms earlier than 2026-12-05 so all these slices are post-inclusion.
	includedMS := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("included_at_ms", includedMS).Error
	}); err != nil {
		t.Fatal(err)
	}

	timeoutCode := "timeout"
	limitCode := "resource_limit"
	histReason := "history"
	dealsReason := string(mt5.HistoryDeals)

	makeBlocked := func(offset uint32, failures int64, failedAt time.Time, errCode, reason string) storage.HistoryCoverage {
		win := storage.HistoryCoverage{
			ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
			TimeRulesetID: rulesetID, StartWall: baseWall + offset, EndWall: baseWall + offset + 2,
			State: "blocked", FailureCount: failures, NextAttemptAtMS: failedAt.Add(time.Second).UnixMilli(),
		}
		fin := failedAt.UnixMilli()
		run := storage.HistoryRun{
			ID: storage.NewID(), AccountID: account.ID, ServerID: account.ServerID,
			EndpointID: account.PinnedEndpointID, CoverageID: win.ID, ConfigVersion: account.ConfigVersion,
			UnitRevision: account.UnitRevision, NativeCurrency: "USD", State: "failed",
			StartedAtMS: fin, FinishedAtMS: &fin, ErrorCode: &errCode, CompletionReason: &reason,
		}
		if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
			if err := tx.Create(&win).Error; err != nil {
				return err
			}
			return tx.Create(&run).Error
		}); err != nil {
			t.Fatal(err)
		}
		return win
	}

	// Slice A: 2s timeout blocked 10s ago (failure_count=1 -> 1m backoff).
	sliceA := makeBlocked(0, 1, now.Add(-10*time.Second), timeoutCode, histReason)
	// Slice B: 2s timeout blocked 2m ago (failure_count=2 -> 5m backoff).
	sliceB := makeBlocked(10, 2, now.Add(-2*time.Minute), timeoutCode, histReason)
	// Slice C: genuine 2s resource_limit/deals blocked 2h ago -> must stay blocked.
	sliceC := makeBlocked(20, 1, now.Add(-2*time.Hour), limitCode, dealsReason)
	// Slice D: 2s timeout blocked 2h ago but already hit max auto-recovery attempts (6) -> must stay blocked.
	sliceD := makeBlocked(30, 6, now.Add(-2*time.Hour), timeoutCode, histReason)

	// Right now, neither A (needs +50s) nor B (needs +3m) has passed its backoff,
	// and C/D are ineligible. ClaimHistory must pause rather than storm.
	if _, err := f.Accounts.ClaimHistory(ctx, account.ID); !errors.Is(err, accounts.ErrPaused) {
		t.Fatalf("expected ErrPaused while blocked slices are in backoff, got %v", err)
	}
	for _, id := range []string{sliceA.ID, sliceB.ID, sliceC.ID, sliceD.ID} {
		var got storage.HistoryCoverage
		if err := f.Store.Read.First(&got, "id=?", id).Error; err != nil {
			t.Fatal(err)
		}
		if got.State != "blocked" {
			t.Fatalf("slice %s left blocked prematurely: %+v", id, got)
		}
	}

	// Advance 65s: Slice A passes 1m backoff and is automatically promoted & claimed.
	now = now.Add(65 * time.Second)
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("next_history_sync_at_ms", 0).Error
	}); err != nil {
		t.Fatal(err)
	}
	jobA, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || jobA.Coverage.ID != sliceA.ID {
		t.Fatalf("expected auto-recovered slice A %q, got %q: %v", sliceA.ID, jobA.Coverage.ID, err)
	}
	if err := f.Accounts.PublishHistory(ctx, jobA, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var healedA storage.HistoryCoverage
	if err := f.Store.Read.First(&healedA, "id=?", sliceA.ID).Error; err != nil {
		t.Fatal(err)
	}
	if healedA.State != "complete" || healedA.FailureCount != 0 || healedA.CheckedThroughWall == nil || *healedA.CheckedThroughWall != sliceA.EndWall {
		t.Fatalf("slice A did not heal cleanly: %+v", healedA)
	}

	// Slice B is still within its 5m backoff (only 3m5s elapsed).
	var gotB storage.HistoryCoverage
	if err := f.Store.Read.First(&gotB, "id=?", sliceB.ID).Error; err != nil {
		t.Fatal(err)
	}
	if gotB.State != "blocked" {
		t.Fatalf("slice B should still wait for 5m backoff, got %+v", gotB)
	}

	// Startup Recover() promotes Slice B to pending while preserving its 5m backoff
	// timestamp, and keeps C (genuine deals resource_limit) and D (retry cap) blocked.
	if err := f.Accounts.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&gotB, "id=?", sliceB.ID).Error; err != nil {
		t.Fatal(err)
	}
	if gotB.State != "pending" || gotB.NextAttemptAtMS <= now.UnixMilli() {
		t.Fatalf("Recover did not preserve backoff on slice B: %+v", gotB)
	}
	for _, id := range []string{sliceC.ID, sliceD.ID} {
		var got storage.HistoryCoverage
		if err := f.Store.Read.First(&got, "id=?", id).Error; err != nil {
			t.Fatal(err)
		}
		if got.State != "blocked" {
			t.Fatalf("ineligible slice %s was wrongly resumed by Recover: %+v", id, got)
		}
	}

	// Advance past Slice B's 5m backoff and confirm it heals cleanly too.
	now = now.Add(3 * time.Minute)
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("next_history_sync_at_ms", 0).Error
	}); err != nil {
		t.Fatal(err)
	}
	jobB, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || jobB.Coverage.ID != sliceB.ID {
		t.Fatalf("expected slice B %q after 5m backoff, got %q: %v", sliceB.ID, jobB.Coverage.ID, err)
	}
	if err := f.Accounts.PublishHistory(ctx, jobB, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var healedB storage.HistoryCoverage
	if err := f.Store.Read.First(&healedB, "id=?", sliceB.ID).Error; err != nil {
		t.Fatal(err)
	}
	if healedB.State != "complete" || healedB.FailureCount != 0 {
		t.Fatalf("slice B did not heal cleanly: %+v", healedB)
	}
}

func TestMT5StreamReuseTimeoutFallsBackWithoutSplitting(t *testing.T) {
	now := time.Now().UTC()
	f, account := mt5HistoryFixture(t, &now, 0)
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("daily_sync_paused", true).Error
	}); err != nil {
		t.Fatal(err)
	}
	f.Accounts.Now = time.Now

	var streamCalls, fallbackCalls atomic.Int32
	sess := newFakeMT5Session(testutil.MT5Snapshot())
	sess.fetchHistory = func(ctx context.Context, _ mt5.HistoryRange) (mt5.HistoryResult, error) {
		streamCalls.Add(1)
		// Simulate a hung persistent stream that never replies to 0x65.
		<-ctx.Done()
		return mt5.HistoryResult{}, ctx.Err()
	}

	// With HistoryTimeout = 8.4s and mt5StreamFallbackReserve = 8s, stream reuse
	// gets ~400ms before falling back cleanly to the short-lived connection.
	engine := syncer.New(f.Accounts, nil, syncer.Options{
		HistoryTimeout:          8400 * time.Millisecond,
		Interval:                time.Hour,
		LiveInterval:            100 * time.Millisecond,
		StreamTickThrottle:      20 * time.Millisecond,
		StreamGracePeriod:       time.Second,
		StreamReconcileInterval: time.Hour,
		StreamWatchCheckPeriod:  time.Hour,
		FetchMT5: func(_ context.Context, _ mt5.Config) (mt5.Result, error) {
			return testutil.MT5Snapshot(), nil
		},
		FetchMT5History: func(_ context.Context, _ mt5.Config, window mt5.HistoryRange) (mt5.HistoryResult, error) {
			fallbackCalls.Add(1)
			return testutil.MT5History(window, nil), nil
		},
		OpenMT5Session: func(_ context.Context, _ mt5.Config, _ mt5.SessionOptions) (syncer.MT5StreamSession, error) {
			return sess, nil
		},
	})
	startEngine(t, engine)

	_, unsub := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsub()
	eventually(t, func() bool { return engine.ActiveStreamCount() == 1 })

	if err := f.Accounts.RequestHistory(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()

	eventually(t, func() bool {
		return streamCalls.Load() >= 1 && fallbackCalls.Load() >= 1
	})
	var splits int64
	if err := f.Store.Read.Model(&storage.HistoryCoverage{}).Where("account_id=? AND state='split'", account.ID).Count(&splits).Error; err != nil {
		t.Fatal(err)
	}
	if splits != 0 {
		t.Fatalf("stalled stream reuse triggered %d unexpected splits", splits)
	}
}

func TestPreInclusionFailedOrBlockedCoverageDoesNotBlockPostInclusion(t *testing.T) {
	ctx := t.Context()
	// Account is included on 2026-12-01 10:00 UTC (12:00 server Etc/GMT-2).
	includedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := includedAt
	f, account := mt5HistoryFixture(t, &now, 0)

	// Move forward to 2026-12-03 10:00 UTC before history has ever run.
	now = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("next_sync_at_ms", now.Add(2*time.Hour).UnixMilli()).Error
	}); err != nil {
		t.Fatal(err)
	}

	// First claim initializes history windows and splits backfill at includedWall:
	//   [0, includedWall)               -> pre-inclusion
	//   [includedWall, day3.Start+1)    -> post-inclusion backfill
	//   [day3.Start, day3.End)          -> today (recent)
	todayJob, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	includedWall := uint32(includedAt.Add(2 * time.Hour).Unix())
	var windows []storage.HistoryCoverage
	if err := f.Store.Read.Where("account_id=?", account.ID).Order("start_wall,end_wall").Find(&windows).Error; err != nil {
		t.Fatal(err)
	}
	if len(windows) != 3 ||
		windows[0].StartWall != 0 || windows[0].EndWall != includedWall ||
		windows[1].StartWall != includedWall || windows[1].EndWall != todayJob.Day.Start+1 ||
		windows[2].StartWall != todayJob.Day.Start || windows[2].EndWall != todayJob.Day.End {
		t.Fatalf("initial backfill did not isolate pre-inclusion at includedWall=%d: %+v", includedWall, windows)
	}
	if todayJob.Coverage.ID != windows[2].ID {
		t.Fatalf("expected today's recent window first, got %+v", todayJob.Coverage)
	}

	// Seed additional failed and blocked pre-inclusion slices; they must NEVER
	// outrank post-inclusion backfill [includedWall, day3.Start+1).
	preFailed := storage.HistoryCoverage{
		ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
		TimeRulesetID: todayJob.Day.TimeRulesetID, StartWall: includedWall - 600, EndWall: includedWall - 300,
		State: "failed", FailureCount: 1, NextAttemptAtMS: 0,
	}
	preBlocked := storage.HistoryCoverage{
		ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
		TimeRulesetID: todayJob.Day.TimeRulesetID, StartWall: includedWall - 20, EndWall: includedWall - 18,
		State: "blocked", FailureCount: 1, NextAttemptAtMS: 0,
	}
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Create(&[]storage.HistoryCoverage{preFailed, preBlocked}).Error
	}); err != nil {
		t.Fatal(err)
	}

	// Complete today's window; next claimed MUST be post-inclusion backfill (windows[1]),
	// NOT pre-inclusion windows[0] (start_wall=0) or preFailed!
	if err := f.Accounts.PublishHistory(ctx, todayJob, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	postJob, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if postJob.Coverage.ID != windows[1].ID {
		t.Fatalf("pre-inclusion window starved post-inclusion backfill: got %+v, expected %+v", postJob.Coverage, windows[1])
	}
	if err := f.Accounts.PublishHistory(ctx, postJob, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Now all post-inclusion windows are complete for the next 5m, so a pre-inclusion
	// window is claimed. Make it fail with a permanent window error (resource_limit)
	// while scheduling today's post-inclusion window due in 10s; the pre-inclusion
	// failure must NOT pause history_sync_paused and must NOT push next_history_sync_at_ms
	// past the due post-inclusion window!
	now = now.Add(2 * time.Second)
	preJob, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if preJob.Coverage.EndWall > includedWall {
		t.Fatalf("expected a pre-inclusion window once post-inclusion is caught up, got %+v", preJob.Coverage)
	}
	postDueAt := now.Add(10 * time.Second).UnixMilli()
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Model(&storage.HistoryCoverage{}).Where("id=?", windows[2].ID).Update("next_attempt_at_ms", postDueAt).Error
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.FailHistory(ctx, preJob, accounts.Failure{Code: "resource_limit", Operation: "history", Permanent: true}, false); err != nil {
		t.Fatal(err)
	}
	var current storage.Account
	if err := f.Store.Read.First(&current, "id=?", account.ID).Error; err != nil {
		t.Fatal(err)
	}
	if current.HistorySyncPaused {
		t.Fatal("pre-inclusion window-specific failure must not pause account history sync")
	}
	if current.NextHistorySyncAtMS != postDueAt {
		t.Fatalf("pre-inclusion failure delayed post-inclusion sync: got next=%d, expected %d", current.NextHistorySyncAtMS, postDueAt)
	}

	// Advance 10s and verify today's post-inclusion window is claimed and published cleanly.
	now = now.Add(10 * time.Second)
	resumedPost, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil || resumedPost.Coverage.ID != windows[2].ID {
		t.Fatalf("post-inclusion window was not claimed on time after pre-inclusion failure: got %q err=%v", resumedPost.Coverage.ID, err)
	}
	if err := f.Accounts.PublishHistory(ctx, resumedPost, nil, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}
