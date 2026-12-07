package app_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/appcli"
	"portexa/internal/auth"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/vault"
	"portexa/tests/testutil"
)

func TestStoreBusyTimeoutAndTieredWriteTimeouts(t *testing.T) {
	f := testutil.New(t, false)
	ctx := context.Background()

	var readBusy int
	if err := f.Store.Read.Raw("PRAGMA busy_timeout").Scan(&readBusy).Error; err != nil {
		t.Fatal(err)
	}
	if readBusy != 5000 {
		t.Fatalf("read busy_timeout = %d, want 5000", readBusy)
	}

	var writeBusy int
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Raw("PRAGMA busy_timeout").Scan(&writeBusy).Error
	}); err != nil {
		t.Fatal(err)
	}
	if writeBusy != 5000 {
		t.Fatalf("write busy_timeout = %d, want 5000", writeBusy)
	}

	if storage.High.String() != "high" || storage.Low.String() != "low" {
		t.Fatalf("unexpected priority strings: %q %q", storage.High.String(), storage.Low.String())
	}

	// Verify High write is no longer hard-killed at 1s.
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		time.Sleep(1150 * time.Millisecond)
		var one int
		return tx.Raw("SELECT 1").Scan(&one).Error
	}); err != nil {
		t.Fatalf("High write exceeding 1s failed unexpectedly: %v", err)
	}

	// Verify WriteWithTimeout enforces explicit shorter budget.
	err := f.Store.WriteWithTimeout(ctx, storage.High, 80*time.Millisecond, func(tx *gorm.DB) error {
		select {
		case <-tx.Statement.Context.Done():
			return tx.Statement.Context.Err()
		case <-time.After(500 * time.Millisecond):
			return nil
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WriteWithTimeout err = %v, want context.DeadlineExceeded", err)
	}
	if got := storage.ClassifyError(err); got != storage.ErrClassDeadlineExceeded || !storage.IsTransientError(err) {
		t.Fatalf("ClassifyError=%q IsTransient=%v", got, storage.IsTransientError(err))
	}

	// Already canceled context must not execute the callback.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	ran := false
	err = f.Store.Write(canceledCtx, storage.High, func(tx *gorm.DB) error {
		ran = true
		return nil
	})
	if !errors.Is(err, context.Canceled) || ran {
		t.Fatalf("canceled write err=%v ran=%v", err, ran)
	}
	if got := storage.ClassifyError(err); got != storage.ErrClassCanceled || storage.IsTransientError(err) {
		t.Fatalf("canceled ClassifyError=%q IsTransient=%v", got, storage.IsTransientError(err))
	}
}

func TestClassifyErrorAndIsTransientError(t *testing.T) {
	f := testutil.New(t, false)
	ctx := context.Background()

	// Trigger a real SQLite constraint error.
	server, endpoint := f.Server(t, "Synthetic-Classify")
	account := f.Account(t, server, endpoint, 3001, "USD")
	constraintErr := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Create(&storage.Account{
			ID: storage.NewID(), ServerID: server.ID, Login: account.Login,
			PinnedEndpointID: endpoint.ID, CredentialEnvelope: []byte("x"), CredentialKeyID: "k",
		}).Error
	})
	if constraintErr == nil {
		t.Fatal("expected duplicate account constraint error")
	}
	if got := storage.ClassifyError(constraintErr); got != storage.ErrClassConstraint || storage.IsTransientError(constraintErr) {
		t.Fatalf("constraint error classified as %q transient=%v", got, storage.IsTransientError(constraintErr))
	}

	// Trigger a real SQLite SQLITE_BUSY error with a separate connection using busy_timeout=0.
	dbPath := filepath.Join(t.TempDir(), "busy.sqlite")
	s, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	if err := s.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Exec("CREATE TABLE IF NOT EXISTS _busy_probe (id INTEGER PRIMARY KEY)").Error
	}); err != nil {
		t.Fatal(err)
	}
	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- s.Write(ctx, storage.High, func(tx *gorm.DB) error {
			if err := tx.Exec("INSERT INTO _busy_probe (id) VALUES (1)").Error; err != nil {
				return err
			}
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	<-lockHeld
	_, busyErr := rawDB.Exec("INSERT INTO _busy_probe (id) VALUES (2)")
	close(releaseLock)
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if busyErr == nil {
		t.Fatal("expected SQLITE_BUSY from competing writer")
	}
	if got := storage.ClassifyError(busyErr); got != storage.ErrClassSQLiteBusy || !storage.IsTransientError(busyErr) {
		t.Fatalf("real busy error classified as %q transient=%v (err=%v)", got, storage.IsTransientError(busyErr), busyErr)
	}

	// Trigger a real corrupt-file error via ValidateDatabase.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.sqlite")
	if err := os.WriteFile(corruptPath, []byte("not a valid sqlite database"), 0600); err != nil {
		t.Fatal(err)
	}
	corruptErr := storage.ValidateDatabase(ctx, corruptPath)
	if corruptErr == nil {
		t.Fatal("expected corrupt validation error")
	}
	if got := storage.ClassifyError(corruptErr); got != storage.ErrClassCorrupt || storage.IsTransientError(corruptErr) {
		t.Fatalf("corrupt error classified as %q transient=%v (err=%v)", got, storage.IsTransientError(corruptErr), corruptErr)
	}

	// Verify closed store error.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	closedErr := s.Write(ctx, storage.High, func(tx *gorm.DB) error { return nil })
	if got := storage.ClassifyError(closedErr); got != storage.ErrClassClosed || storage.IsTransientError(closedErr) {
		t.Fatalf("closed error classified as %q transient=%v", got, storage.IsTransientError(closedErr))
	}

	cases := []struct {
		name      string
		err       error
		wantClass string
		transient bool
	}{
		{"nil", nil, "", false},
		{"deadline", fmt.Errorf("wrap: %w", context.DeadlineExceeded), storage.ErrClassDeadlineExceeded, true},
		{"canceled", fmt.Errorf("wrap: %w", context.Canceled), storage.ErrClassCanceled, false},
		{"enospc", fmt.Errorf("write failed: %w", syscall.ENOSPC), storage.ErrClassDiskFull, false},
		{"eio", fmt.Errorf("read failed: %w", syscall.EIO), storage.ErrClassIOError, false},
		{"permission", fmt.Errorf("open: %w", os.ErrPermission), storage.ErrClassIOError, false},
		{"gorm_dup", gorm.ErrDuplicatedKey, storage.ErrClassConstraint, false},
		{"gorm_fk", gorm.ErrForeignKeyViolated, storage.ErrClassConstraint, false},
		{"sql_conn_done", sql.ErrConnDone, storage.ErrClassClosed, false},
		{"busy_text", errors.New("SQLITE_BUSY: database is locked for secret-account-9999"), storage.ErrClassSQLiteBusy, true},
		{"disk_full_text", errors.New("database or disk is full: /secret/path"), storage.ErrClassDiskFull, false},
		{"io_text", errors.New("disk I/O error on /secret/db"), storage.ErrClassIOError, false},
		{"corrupt_text", errors.New("database disk image is malformed"), storage.ErrClassCorrupt, false},
		{"other_text", errors.New("unexpected error with sensitive-token-abc"), storage.ErrClassOther, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := storage.ClassifyError(tc.err)
			if got != tc.wantClass {
				t.Fatalf("ClassifyError(%v) = %q, want %q", tc.err, got, tc.wantClass)
			}
			if storage.IsTransientError(tc.err) != tc.transient {
				t.Fatalf("IsTransientError(%v) = %v, want %v", tc.err, !tc.transient, tc.transient)
			}
			for _, secret := range []string{"secret-account-9999", "/secret/path", "/secret/db", "sensitive-token-abc"} {
				if strings.Contains(got, secret) {
					t.Fatalf("ClassifyError leaked %q", secret)
				}
			}
		})
	}
}

func TestSlowWriteObserverTriggersOnWaitAndTxThresholds(t *testing.T) {
	f := testutil.New(t, false)
	ctx := context.Background()

	var mu sync.Mutex
	var events []storage.SlowWriteEvent
	f.Store.SetSlowWriteObserver(func(ev storage.SlowWriteEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	// Fast write should not trigger slow write callback.
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var one int
		return tx.Raw("SELECT 1").Scan(&one).Error
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(events) != 0 {
		t.Fatalf("fast write triggered slow write observer: %+v", events)
	}
	mu.Unlock()

	// Slow transaction (>200ms) triggers observer with TxMS > 200.
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		time.Sleep(230 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(events) != 1 || events[0].Priority != storage.High || events[0].TxMS <= 200 || events[0].QueueDepth < 1 || events[0].ErrClass != "" {
		t.Fatalf("unexpected slow tx event: %+v", events)
	}
	events = nil
	mu.Unlock()

	// Queue wait (>100ms) triggers observer even when the second write's own tx is fast.
	blockerStarted := make(chan struct{})
	blockerDone := make(chan error, 1)
	go func() {
		blockerDone <- f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
			close(blockerStarted)
			time.Sleep(150 * time.Millisecond)
			return nil
		})
	}()
	<-blockerStarted
	if err := f.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-blockerDone; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	foundQueued := false
	for _, ev := range events {
		if ev.Priority == storage.Low && ev.WaitMS > 100 && ev.QueueDepth >= 1 {
			foundQueued = true
		}
	}
	if !foundQueued {
		t.Fatalf("expected queued Low write slow event with WaitMS>100, got %+v", events)
	}
}

func TestBackupYieldingAllowsConcurrentWritesAndRespectsCancel(t *testing.T) {
	f := testutil.New(t, false)
	ctx := context.Background()

	// Ensure database has multiple pages so StepPages=1 takes several steps.
	if err := f.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		if err := tx.Exec("CREATE TABLE IF NOT EXISTS _backup_pad (id INTEGER PRIMARY KEY, body TEXT)").Error; err != nil {
			return err
		}
		payload := strings.Repeat("x", 3000)
		for i := 0; i < 12; i++ {
			if err := tx.Exec("INSERT INTO _backup_pad (body) VALUES (?)", payload).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var pages int
	if err := f.Store.Read.Raw("PRAGMA page_count").Scan(&pages).Error; err != nil {
		t.Fatal(err)
	}
	if pages < 8 {
		t.Fatalf("expected multi-page db, got page_count=%d", pages)
	}

	dst := filepath.Join(t.TempDir(), "yield-backup.sqlite")
	started := time.Now()
	writeErrCh := make(chan error, 1)
	go func() {
		for i := 0; i < 5; i++ {
			if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
				return tx.Exec("INSERT INTO _backup_pad (body) VALUES (?)", "concurrent").Error
			}); err != nil {
				writeErrCh <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		writeErrCh <- nil
	}()

	if err := f.Store.BackupWithOptions(ctx, dst, storage.BackupOptions{
		StepPages: 2,
		StepPause: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("BackupWithOptions failed: %v", err)
	}
	elapsed := time.Since(started)
	if err := <-writeErrCh; err != nil {
		t.Fatalf("concurrent write during backup failed: %v", err)
	}
	if elapsed < 15*time.Millisecond {
		t.Fatalf("expected backup step yielding to pause between batches, elapsed=%v", elapsed)
	}
	if err := storage.ValidateDatabase(ctx, dst); err != nil {
		t.Fatalf("backup failed validation: %v", err)
	}

	// Verify context cancellation interrupts step pause promptly and does not publish destination.
	cancelCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	canceledDst := filepath.Join(t.TempDir(), "canceled-backup.sqlite")
	err := f.Store.BackupWithOptions(cancelCtx, canceledDst, storage.BackupOptions{
		StepPages: 1,
		StepPause: 50 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled backup err=%v, want context.DeadlineExceeded", err)
	}
	if _, statErr := os.Stat(canceledDst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled backup published destination file: %v", statErr)
	}
}

func TestMaintainWithReportSanitizedTasksAndAppCLILogging(t *testing.T) {
	// 1. Validate task failure on corrupt existing daily backup.
	t.Run("validate_corrupt", func(t *testing.T) {
		f := testutil.New(t, false)
		dir := t.TempDir()
		now := time.Now().UTC()
		corruptFile := filepath.Join(dir, "portexa-day-"+now.Format("2006-01-02")+".sqlite")
		if err := os.WriteFile(corruptFile, []byte("synthetic corrupt payload"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		var reported []storage.MaintenanceError
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.Store.MaintainWithReport(ctx, dir, func(err storage.MaintenanceError) {
				mu.Lock()
				reported = append(reported, err)
				mu.Unlock()
				cancel()
			})
		}()
		<-done
		mu.Lock()
		defer mu.Unlock()
		if len(reported) == 0 {
			t.Fatal("expected maintenance error report")
		}
		got := reported[0]
		if got.Task != storage.MaintenanceTaskValidate || got.ErrClass != storage.ErrClassCorrupt || got.DurationMS < 0 {
			t.Fatalf("unexpected maintenance error: %+v", got)
		}
		if strings.Contains(got.Error(), dir) || strings.Contains(got.Error(), "synthetic corrupt") {
			t.Fatalf("MaintenanceError.Error leaked path or payload: %q", got.Error())
		}
	})

	// 2. Backup task failure when backupDir is not a directory.
	t.Run("backup_failure", func(t *testing.T) {
		f := testutil.New(t, false)
		notADir := filepath.Join(t.TempDir(), "regular-file")
		if err := os.WriteFile(notADir, []byte("blocker"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		var reported []storage.MaintenanceError
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.Store.MaintainWithReport(ctx, notADir, func(err storage.MaintenanceError) {
				mu.Lock()
				reported = append(reported, err)
				mu.Unlock()
				cancel()
			})
		}()
		<-done
		mu.Lock()
		defer mu.Unlock()
		if len(reported) == 0 || reported[0].Task != storage.MaintenanceTaskBackup || reported[0].ErrClass == "" || reported[0].DurationMS < 0 {
			t.Fatalf("unexpected backup maintenance report: %+v", reported)
		}
	})

	// 3. Checkpoint and session_prune task failures when store closes while MaintainWithReport ticks.
	t.Run("checkpoint_and_session_prune", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "maint.sqlite")
		store, err := storage.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		store.SetMaintenanceInterval(20 * time.Millisecond)
		backupDir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var mu sync.Mutex
		seen := map[string]storage.MaintenanceError{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			store.MaintainWithReport(ctx, backupDir, func(mErr storage.MaintenanceError) {
				mu.Lock()
				seen[mErr.Task] = mErr
				if _, hasCP := seen[storage.MaintenanceTaskCheckpoint]; hasCP {
					if _, hasPrune := seen[storage.MaintenanceTaskSessionPrune]; hasPrune {
						cancel()
					}
				}
				mu.Unlock()
			})
		}()

		eventually(t, func() bool {
			return store.Maintenance().LastBackupAtMS > 0
		})
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, task := range []string{storage.MaintenanceTaskCheckpoint, storage.MaintenanceTaskSessionPrune} {
			mErr, ok := seen[task]
			if !ok {
				t.Fatalf("missing maintenance report for task %q (seen=%+v)", task, seen)
			}
			if mErr.ErrClass != storage.ErrClassClosed || mErr.DurationMS < 0 {
				t.Fatalf("unexpected report for %q: %+v", task, mErr)
			}
		}
	})

	// 4. End-to-end appcli serve logs database_maintenance_failed with task/err_class/duration_ms.
	t.Run("appcli_serve_maintenance_log", func(t *testing.T) {
		dataDir := t.TempDir()
		webDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<!doctype html>"), 0600); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(dataDir, "db", "portexa.sqlite")
		store, err := storage.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vault.Create(filepath.Join(dataDir, "keys", "credentials.key")); err != nil {
			store.Close()
			t.Fatal(err)
		}
		if err := auth.New(store, auth.Options{}).Initialize(context.Background(), testutil.Password); err != nil {
			store.Close()
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		backupDir := filepath.Join(dataDir, "backups")
		if err := os.MkdirAll(backupDir, 0700); err != nil {
			t.Fatal(err)
		}
		corruptDaily := filepath.Join(backupDir, "portexa-day-"+time.Now().UTC().Format("2006-01-02")+".sqlite")
		if err := os.WriteFile(corruptDaily, []byte("synthetic corrupt backup secret-marker"), 0600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runErr := make(chan error, 1)
		go func() {
			runErr <- appcli.Run(ctx, []string{
				"serve",
				"-data", dataDir,
				"-web", webDir,
				"-dev-http",
				"-listen", "127.0.0.1:0",
			})
		}()

		logFile := filepath.Join(dataDir, "logs", "portexa.jsonl")
		eventually(t, func() bool {
			raw, err := os.ReadFile(logFile)
			return err == nil && strings.Contains(string(raw), `"database_maintenance_failed"`)
		})
		cancel()
		if err := <-runErr; err != nil {
			t.Fatalf("appcli serve returned error on clean shutdown: %v", err)
		}

		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "secret-marker") || strings.Contains(string(raw), dataDir) {
			t.Fatal("appcli JSONL log leaked sensitive backup payload or local data directory path")
		}
		records := decodeLogs(t, raw)
		found := false
		for _, rec := range records {
			if rec["msg"] == "database_maintenance_failed" {
				if rec["task"] != storage.MaintenanceTaskValidate || rec["err_class"] != storage.ErrClassCorrupt {
					t.Fatalf("unexpected database_maintenance_failed fields: %+v", rec)
				}
				if dur, ok := rec["duration_ms"].(float64); !ok || dur < 0 {
					t.Fatalf("missing or invalid duration_ms: %+v", rec)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("database_maintenance_failed log not found in %s", string(raw))
		}
	})
}

func TestHTTPTrendsDistinguishCanceled499AndDeadline503(t *testing.T) {
	f := testutil.New(t, true)
	now := time.Now()
	server, endpoint := f.Server(t, "Synthetic-Trend-Cancel")
	account := f.Account(t, server, endpoint, 9501, "USD")
	trendSample(t, f, account, now, 1000.00)

	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	handler, err := httpapi.New(f.Auth, f.Accounts, noopScheduler{}, httpapi.Config{
		Origin: "https://portexa.test",
		Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := loginHTTP(t, handler)
	output.Reset()

	query := fmt.Sprintf("?from_ms=%d&to_ms=%d", now.Add(-time.Hour).UnixMilli(), now.Add(time.Second).UnixMilli())

	// 1. Client cancellation -> 499 + INFO log (for both account and portfolio endpoints).
	for _, tc := range []struct {
		path      string
		wantRoute string
	}{
		{"/api/accounts/" + account.ID + "/equity-history" + query, "GET /api/accounts/{id}/equity-history"},
		{"/api/portfolio/equity-history" + query, "GET /api/portfolio/equity-history"},
	} {
		output.Reset()
		reqCtx, cancel := context.WithCancel(context.Background())
		f.Accounts.Now = func() time.Time {
			cancel()
			return now
		}
		r := httptest.NewRequest(http.MethodGet, "https://portexa.test"+tc.path, nil).WithContext(reqCtx)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		if w.Code != httpapi.StatusClientClosedRequest {
			t.Fatalf("%s canceled status = %d, want 499 (body=%s)", tc.path, w.Code, w.Body.String())
		}
		records := decodeLogs(t, output.Bytes())
		if len(records) != 1 {
			t.Fatalf("%s expected 1 log record, got %d", tc.path, len(records))
		}
		rec := records[0]
		if rec["status"] != float64(httpapi.StatusClientClosedRequest) || rec["level"] != "INFO" || rec["route"] != tc.wantRoute {
			t.Fatalf("%s canceled log mismatch: %+v", tc.path, rec)
		}
		if strings.Contains(output.String(), account.ID) {
			t.Fatal("HTTP trend log leaked account ID")
		}
	}

	// 2. Server/query deadline exceeded -> 503 + ERROR log.
	output.Reset()
	reqCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	f.Accounts.Now = func() time.Time {
		time.Sleep(80 * time.Millisecond)
		return now
	}
	r := httptest.NewRequest(http.MethodGet, "https://portexa.test/api/accounts/"+account.ID+"/equity-history"+query, nil).WithContext(reqCtx)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("deadline status = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	records := decodeLogs(t, output.Bytes())
	if len(records) != 1 {
		t.Fatalf("expected 1 log record for 503, got %d", len(records))
	}
	if records[0]["status"] != float64(http.StatusServiceUnavailable) || records[0]["level"] != "ERROR" {
		t.Fatalf("deadline log mismatch: %+v", records[0])
	}
}
