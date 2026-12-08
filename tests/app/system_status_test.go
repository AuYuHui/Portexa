package app_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/auth"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/internal/vault"
	"portexa/mt4"
	"portexa/tests/testutil"
)

type stubStreamStatusProvider struct {
	snap accounts.StreamOpsSnapshot
}

func (s stubStreamStatusProvider) StreamOpsStatus() accounts.StreamOpsSnapshot {
	return s.snap
}

func openDataDirFixture(t *testing.T) (string, string, string, *storage.Store, *accounts.Service, *auth.Service) {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "db", "portexa.sqlite")
	backupDir := filepath.Join(dataDir, "backups")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	key, err := vault.New([]byte(strings.Repeat("b", 32)))
	if err != nil {
		t.Fatal(err)
	}
	accSvc := accounts.New(store, key, func(ip string) bool {
		return ip == "203.0.113.9" || ip == "203.0.113.10" || ip == "203.0.113.11"
	})
	authSvc := auth.New(store, auth.Options{})
	if err := authSvc.Initialize(context.Background(), testutil.Password); err != nil {
		t.Fatal(err)
	}
	return dataDir, dbPath, backupDir, store, accSvc, authSvc
}

func TestSystemStatusAuthAndQueryProtection(t *testing.T) {
	f := testutil.New(t, true)
	s := apiServer(t, f)

	// Unauthenticated requests must be rejected with 401.
	if w := request(s, "GET", "/api/system/status", "", nil, "", ""); w.Code != 401 {
		t.Fatalf("expected 401 for unauthenticated system status, got %d", w.Code)
	}

	cookie, _ := loginHTTP(t, s)

	// Unexpected query params are rejected with 400.
	if w := request(s, "GET", "/api/system/status?debug=1", "", cookie, "", ""); w.Code != 400 {
		t.Fatalf("expected 400 for query params, got %d: %s", w.Code, w.Body.String())
	}

	// Authenticated clean GET returns 200 with Cache-Control: no-store.
	w := request(s, "GET", "/api/system/status", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control=no-store, got %q", got)
	}
}

func TestSystemStatusStorageMissingBackupsAndPopulatedBackups(t *testing.T) {
	dataDir, dbPath, backupDir, _, accSvc, authSvc := openDataDirFixture(t)
	now := time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)
	accSvc.Now = func() time.Time { return now }

	s, err := httpapi.New(authSvc, accSvc, noopScheduler{}, httpapi.Config{
		Origin:    "https://portexa.test",
		DataDir:   dataDir,
		DBPath:    dbPath,
		BackupDir: backupDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := loginHTTP(t, s)

	// backups/ directory does not exist yet: gracefully returns 0 and null.
	w := request(s, "GET", "/api/system/status", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("expected 200 without backup dir, got %d: %s", w.Code, w.Body.String())
	}
	var initial accounts.SystemStatus
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Storage.SQLiteSizeBytes <= 0 {
		t.Fatalf("expected positive sqlite_size_bytes, got %d", initial.Storage.SQLiteSizeBytes)
	}
	if initial.Storage.JournalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", initial.Storage.JournalMode)
	}
	if initial.Storage.BackupCount != 0 || initial.Storage.LatestBackupAtMS != nil {
		t.Fatalf("expected 0 backups and nil latest_backup_at_ms, got count=%d latest=%v",
			initial.Storage.BackupCount, initial.Storage.LatestBackupAtMS)
	}
	if initial.CollectedAtMS != now.UnixMilli() {
		t.Fatalf("expected collected_at_ms=%d, got %d", now.UnixMilli(), initial.CollectedAtMS)
	}

	// Create backup dir with two valid .sqlite files, one hidden temp file, one unrelated file, and one subdir.
	if err := os.MkdirAll(filepath.Join(backupDir, "nested.sqlite"), 0700); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(backupDir, "portexa-day-2026-12-07.sqlite")
	newer := filepath.Join(backupDir, "portexa-day-2026-12-08.sqlite")
	hidden := filepath.Join(backupDir, ".backup-temp.sqlite")
	notes := filepath.Join(backupDir, "README.txt")
	for _, p := range []string{older, newer, hidden, notes} {
		if err := os.WriteFile(p, []byte("synthetic-backup-bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tOlder := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	tNewer := time.Date(2026, 12, 8, 2, 15, 30, 0, time.UTC)
	if err := os.Chtimes(older, tOlder, tOlder); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, tNewer, tNewer); err != nil {
		t.Fatal(err)
	}

	// Ensure a synthetic WAL file size is reflected when present.
	walPath := dbPath + "-wal"
	walInfoBefore, walErr := os.Stat(walPath)
	expectedWAL := int64(0)
	if walErr == nil {
		expectedWAL = walInfoBefore.Size()
	}

	w = request(s, "GET", "/api/system/status", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("expected 200 with backups, got %d: %s", w.Code, w.Body.String())
	}
	var populated accounts.SystemStatus
	if err := json.Unmarshal(w.Body.Bytes(), &populated); err != nil {
		t.Fatal(err)
	}
	if populated.Storage.BackupCount != 2 {
		t.Fatalf("expected backup_count=2, got %d", populated.Storage.BackupCount)
	}
	if populated.Storage.LatestBackupAtMS == nil || *populated.Storage.LatestBackupAtMS != tNewer.UnixMilli() {
		t.Fatalf("expected latest_backup_at_ms=%d, got %v", tNewer.UnixMilli(), populated.Storage.LatestBackupAtMS)
	}
	if populated.Storage.WALSizeBytes < expectedWAL {
		t.Fatalf("expected wal_size_bytes >= %d, got %d", expectedWAL, populated.Storage.WALSizeBytes)
	}

	// Verify no local paths or filenames leaked into response body.
	raw := w.Body.String()
	for _, forbidden := range []string{dataDir, dbPath, backupDir, "portexa.sqlite", "portexa-day-2026-12-08"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("response leaked local path/filename %q: %s", forbidden, raw)
		}
	}
}

func TestSystemStatusStreamsCircuitsAndRedactionBoundary(t *testing.T) {
	dataDir, dbPath, backupDir, _, accSvc, authSvc := openDataDirFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	accSvc.Now = func() time.Time { return now }

	server, ep1Raw, err := accSvc.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt4",
		BrokerName: "Synthetic Broker",
		ServerName: "Synthetic-Ops-Live",
		IPAddress:  "203.0.113.9",
		Port:       443,
		TimeZone:   "Etc/UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	ep1, err := accSvc.Review(ctx, ep1Raw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic-ops-evidence",
		EvidenceSHA256: strings.Repeat("cc", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2Raw, _, err := accSvc.NewEndpoint(ctx, server.ID, accounts.EndpointInput{
		IPAddress:    "203.0.113.10",
		Port:         444,
		KeepExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2, err := accSvc.Review(ctx, ep2Raw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic-ops-evidence-2",
		EvidenceSHA256: strings.Repeat("dd", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep3Raw, _, err := accSvc.NewEndpoint(ctx, server.ID, accounts.EndpointInput{
		IPAddress:    "203.0.113.11",
		Port:         445,
		KeepExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep3, err := accSvc.Review(ctx, ep3Raw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic-ops-evidence-3",
		EvidenceSHA256: strings.Repeat("ee", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create 2 enabled accounts, 1 paused account, and 1 deleted account.
	accEnabled1, err := accSvc.CreateAccount(ctx, accounts.AccountInput{
		ServerID:          server.ID,
		EndpointID:        ep1.ID,
		Login:             10001,
		Label:             "Enabled One",
		Password:          testutil.InvestorPassword,
		ConfirmedCurrency: "USD",
		ConfirmUnit:       true,
		SyncEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accSvc.CreateAccount(ctx, accounts.AccountInput{
		ServerID:          server.ID,
		EndpointID:        ep1.ID,
		Login:             10002,
		Label:             "Enabled Two",
		Password:          testutil.InvestorPassword,
		ConfirmedCurrency: "USD",
		ConfirmUnit:       true,
		SyncEnabled:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := accSvc.CreateAccount(ctx, accounts.AccountInput{
		ServerID:          server.ID,
		EndpointID:        ep1.ID,
		Login:             10003,
		Label:             "Paused Account",
		Password:          testutil.InvestorPassword,
		ConfirmedCurrency: "USD",
		ConfirmUnit:       true,
		SyncEnabled:       false,
	}); err != nil {
		t.Fatal(err)
	}
	accDeleted, err := accSvc.CreateAccount(ctx, accounts.AccountInput{
		ServerID:          server.ID,
		EndpointID:        ep1.ID,
		Login:             10004,
		Label:             "Deleted Account",
		Password:          testutil.InvestorPassword,
		ConfirmedCurrency: "USD",
		ConfirmUnit:       true,
		SyncEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := accSvc.DeleteAccount(ctx, accDeleted.ID); err != nil {
		t.Fatal(err)
	}

	engine := syncer.New(accSvc, nil, syncer.Options{
		HealthNow:               func() time.Time { return now },
		CircuitFailureThreshold: 3,
		CircuitCooldowns:        []time.Duration{2 * time.Minute},
	})
	// ep1 healthy, ep2 degraded (1 failure), ep3 circuit_open (3 failures).
	engine.Health().RecordSuccess(accEnabled1.ID, ep1.ID, 42*time.Millisecond)
	engine.Health().RecordFailureWithClass(accEnabled1.ID, ep2.ID, 1500*time.Millisecond, "conn_refused")
	engine.Health().RecordFailureWithClass(accEnabled1.ID, ep3.ID, 3500*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass(accEnabled1.ID, ep3.ID, 3500*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass(accEnabled1.ID, ep3.ID, 3500*time.Millisecond, "dial_timeout")

	// Also verify engine's read-only StreamOpsStatus returns zero cleanly when idle.
	if idle := engine.StreamOpsStatus(); idle.ActiveSessionsCount != 0 || idle.ConnectedAccountsCount != 0 {
		t.Fatalf("expected idle engine stream ops status to be 0/0, got %+v", idle)
	}

	streamProvider := stubStreamStatusProvider{
		snap: accounts.StreamOpsSnapshot{
			ActiveSessionsCount:    2,
			ConnectedAccountsCount: 1,
		},
	}
	s, err := httpapi.New(authSvc, accSvc, engine, httpapi.Config{
		Origin:       "https://portexa.test",
		DataDir:      dataDir,
		DBPath:       dbPath,
		BackupDir:    backupDir,
		StreamStatus: streamProvider,
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := loginHTTP(t, s)

	w := request(s, "GET", "/api/system/status", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	raw := w.Body.String()

	// Strictly verify redaction boundaries: no paths, no IPs, no credentials.
	for _, forbidden := range []string{
		dataDir,
		dbPath,
		backupDir,
		"203.0.113.9",
		"203.0.113.10",
		"203.0.113.11",
		testutil.InvestorPassword,
		testutil.Password,
		"ip_address",
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("redaction breach: response contains %q: %s", forbidden, raw)
		}
	}

	var status accounts.SystemStatus
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Streams.ActiveSessionsCount != 2 ||
		status.Streams.ConnectedAccountsCount != 1 ||
		status.Streams.EnabledAccountsCount != 2 {
		t.Fatalf("unexpected streams status: %+v", status.Streams)
	}
	if status.Endpoints.OpenCircuitsCount != 1 || status.Endpoints.DegradedEndpointsCount != 1 {
		t.Fatalf("unexpected endpoint counts: %+v", status.Endpoints)
	}
	if len(status.Endpoints.OpenCircuits) != 1 {
		t.Fatalf("expected 1 open circuit item, got %d", len(status.Endpoints.OpenCircuits))
	}
	item := status.Endpoints.OpenCircuits[0]
	if item.ServerID != server.ID ||
		item.ServerName != "Synthetic-Ops-Live" ||
		item.EndpointID != ep3.ID ||
		item.Protocol != "mt4" ||
		item.ConsecutiveFailures != 3 ||
		item.CircuitOpenUntilMS == nil || *item.CircuitOpenUntilMS != now.Add(2*time.Minute).UnixMilli() ||
		item.LastErrorCode == nil || *item.LastErrorCode != "dial_timeout" {
		t.Fatalf("unexpected open circuit summary: %+v", item)
	}

	// Verify open_circuits JSON objects contain only the allowed redacted keys.
	var rawDoc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rawDoc); err != nil {
		t.Fatal(err)
	}
	endpointsObj := rawDoc["endpoints"].(map[string]any)
	circuits := endpointsObj["open_circuits"].([]any)
	entry := circuits[0].(map[string]any)
	allowedKeys := map[string]bool{
		"server_id":             true,
		"server_name":           true,
		"endpoint_id":           true,
		"protocol":              true,
		"consecutive_failures":  true,
		"circuit_open_until_ms": true,
		"last_error_code":       true,
	}
	for k := range entry {
		if !allowedKeys[k] {
			t.Fatalf("unexpected key %q in open_circuits entry", k)
		}
	}

	// Retiring ep3 removes it from open_circuits immediately.
	if _, _, err := accSvc.RetireEndpoint(ctx, ep3.ID); err != nil {
		t.Fatal(err)
	}
	w = request(s, "GET", "/api/system/status", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("expected 200 after retire, got %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Endpoints.OpenCircuitsCount != 0 || len(status.Endpoints.OpenCircuits) != 0 {
		t.Fatalf("expected retired circuit endpoint excluded, got %+v", status.Endpoints)
	}
}

func TestSyncerStreamOpsStatusLiveSession(t *testing.T) {
	f := testutil.New(t, false)
	server, endpoint := f.Server(t, "Synthetic-Stream-Ops")
	account := f.Account(t, server, endpoint, 30001, "USD")

	fakeSess := newFakeMT4Session(testutil.Result("USD"))
	started := make(chan struct{})
	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		return testutil.Result("USD"), nil
	}, syncer.Options{
		Workers:                 1,
		Interval:                time.Hour,
		LiveInterval:            50 * time.Millisecond,
		StreamReconcileInterval: time.Hour,
		StreamGracePeriod:       5 * time.Second,
		StreamTickThrottle:      10 * time.Millisecond,
		OpenMT4Session: func(ctx context.Context, cfg mt4.Config, opts mt4.SessionOptions) (syncer.MT4StreamSession, error) {
			close(started)
			return fakeSess, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()

	// Subscribe to live hub so the engine opens a persistent stream for account.
	_, unsubscribe := f.Accounts.LiveHub().Subscribe(account.ID)
	defer unsubscribe()
	engine.Wake()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for persistent stream session to open")
	}

	// Poll briefly until the session is marked connected.
	deadline := time.Now().Add(3 * time.Second)
	var snap accounts.StreamOpsSnapshot
	for time.Now().Before(deadline) {
		snap = engine.StreamOpsStatus()
		if snap.ActiveSessionsCount == 1 && snap.ConnectedAccountsCount == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snap.ActiveSessionsCount != 1 || snap.ConnectedAccountsCount != 1 {
		cancel()
		<-done
		t.Fatalf("expected active=1 connected=1 while stream running, got %+v", snap)
	}

	cancel()
	<-done

	after := engine.StreamOpsStatus()
	if after.ActiveSessionsCount != 0 || after.ConnectedAccountsCount != 0 {
		t.Fatalf("expected active=0 connected=0 after shutdown, got %+v", after)
	}
}
