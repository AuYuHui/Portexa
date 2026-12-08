package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/internal/vault"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

type recordingScheduler struct {
	mu       sync.Mutex
	wakes    int
	canceled []string
}

func (s *recordingScheduler) Wake() {
	s.mu.Lock()
	s.wakes++
	s.mu.Unlock()
}

func (s *recordingScheduler) Cancel(id string) {
	s.mu.Lock()
	s.canceled = append(s.canceled, id)
	s.mu.Unlock()
}

func (s *recordingScheduler) snapshot() (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wakes, slices.Clone(s.canceled)
}

type fakeDialTimeoutErr struct{}

func (fakeDialTimeoutErr) Error() string   { return "mt5 dial_timeout" }
func (fakeDialTimeoutErr) Timeout() bool   { return true }
func (fakeDialTimeoutErr) Temporary() bool { return true }
func (fakeDialTimeoutErr) Unwrap() error   { return os.ErrDeadlineExceeded }

func findServerEndpoint(t *testing.T, servers []accounts.ServerView, endpointID string) (accounts.ServerView, accounts.EndpointView) {
	t.Helper()
	for _, srv := range servers {
		for _, ep := range srv.Endpoints {
			if ep.ID == endpointID {
				return srv, ep
			}
		}
	}
	t.Fatalf("endpoint %s not found in servers", endpointID)
	return accounts.ServerView{}, accounts.EndpointView{}
}

func TestServerEndpointsHealthObservability(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f.Accounts.Now = func() time.Time { return now }

	server, ep1Raw, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt4",
		BrokerName: "Synthetic Broker",
		ServerName: "Synthetic-Health",
		IPAddress:  "203.0.113.9",
		Port:       443,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep1, err := f.Accounts.Review(ctx, ep1Raw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic independent evidence",
		EvidenceSHA256: strings.Repeat("aa", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2 := reviewedCollectionPoint(t, f, server.ID, 444)
	ep3 := reviewedCollectionPoint(t, f, server.ID, 445)
	ep4Pending, _, err := f.Accounts.NewEndpoint(ctx, server.ID, accounts.EndpointInput{
		IPAddress:    "203.0.113.9",
		Port:         446,
		KeepExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	acc1 := f.Account(t, server, ep1, 9001, "USD")
	b1 := []string{ep2.ID}
	if err := f.Accounts.UpdateAccount(ctx, acc1.ID, accounts.AccountPatch{BackupEndpointIDs: &b1}); err != nil {
		t.Fatal(err)
	}
	acc2 := f.Account(t, server, ep1, 9002, "USD")
	b2 := []string{ep3.ID}
	if err := f.Accounts.UpdateAccount(ctx, acc2.ID, accounts.AccountPatch{BackupEndpointIDs: &b2}); err != nil {
		t.Fatal(err)
	}
	accDeleted := f.Account(t, server, ep3, 9003, "USD")
	if err := f.Accounts.DeleteAccount(ctx, accDeleted.ID); err != nil {
		t.Fatal(err)
	}

	engine := syncer.New(f.Accounts, nil, syncer.Options{
		HealthNow:               func() time.Time { return now },
		CircuitFailureThreshold: 3,
		CircuitCooldowns:        []time.Duration{2 * time.Minute},
	})

	// Initial state: all untested, active=3 (pending ep4 excluded), healthy=0.
	servers, err := f.Accounts.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv, v1 := findServerEndpoint(t, servers, ep1.ID)
	_, v2 := findServerEndpoint(t, servers, ep2.ID)
	_, v3 := findServerEndpoint(t, servers, ep3.ID)
	_, v4 := findServerEndpoint(t, servers, ep4Pending.ID)

	if srv.ActiveEndpointsCount != 3 || srv.HealthyEndpointsCount != 0 {
		t.Fatalf("unexpected server counts: active=%d healthy=%d", srv.ActiveEndpointsCount, srv.HealthyEndpointsCount)
	}
	if v1.HealthStatus != accounts.EndpointHealthUntested || v1.BoundAccountsCount != 2 {
		t.Fatalf("unexpected ep1 initial view: %+v", v1)
	}
	if v2.BoundAccountsCount != 1 || v3.BoundAccountsCount != 1 || v4.BoundAccountsCount != 0 {
		t.Fatalf("unexpected bound counts: ep2=%d ep3=%d ep4=%d", v2.BoundAccountsCount, v3.BoundAccountsCount, v4.BoundAccountsCount)
	}

	// Simulate runtime health transitions via syncer's EndpointHealthTracker.
	engine.Health().RecordSuccess(acc1.ID, ep1.ID, 68*time.Millisecond)
	engine.Health().RecordFailureWithClass(acc1.ID, ep2.ID, 3502*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass(acc2.ID, ep3.ID, 3501*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass(acc2.ID, ep3.ID, 3503*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass(acc2.ID, ep3.ID, 3505*time.Millisecond, "dial_timeout")

	servers, err = f.Accounts.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv, v1 = findServerEndpoint(t, servers, ep1.ID)
	_, v2 = findServerEndpoint(t, servers, ep2.ID)
	_, v3 = findServerEndpoint(t, servers, ep3.ID)

	if srv.ActiveEndpointsCount != 3 || srv.HealthyEndpointsCount != 1 {
		t.Fatalf("expected active=3 healthy=1, got active=%d healthy=%d", srv.ActiveEndpointsCount, srv.HealthyEndpointsCount)
	}
	if v1.HealthStatus != accounts.EndpointHealthHealthy || v1.LastLatencyMS == nil || *v1.LastLatencyMS != 68 ||
		v1.LastSuccessAtMS == nil || v1.LastErrorCode != nil || v1.LastError != nil || v1.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected healthy ep1: %+v", v1)
	}
	if v2.HealthStatus != accounts.EndpointHealthDegraded || v2.ConsecutiveFailures != 1 ||
		v2.LastErrorCode == nil || *v2.LastErrorCode != "dial_timeout" || v2.LastError == nil ||
		strings.Contains(*v2.LastError, "203.0.113") || v2.CircuitOpenUntilMS != nil {
		t.Fatalf("unexpected degraded ep2: %+v", v2)
	}
	if v3.HealthStatus != accounts.EndpointHealthCircuitOpen || v3.ConsecutiveFailures != 3 ||
		v3.CircuitOpenUntilMS == nil || *v3.CircuitOpenUntilMS <= now.UnixMilli() ||
		v3.LastErrorCode == nil || *v3.LastErrorCode != "dial_timeout" {
		t.Fatalf("unexpected circuit_open ep3: %+v", v3)
	}

	// Advance clock past cooldown -> ep3 becomes half_open (reported as degraded, circuit_open_until_ms=nil).
	now = now.Add(3 * time.Minute)
	servers, err = f.Accounts.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, v3 = findServerEndpoint(t, servers, ep3.ID)
	if v3.HealthStatus != accounts.EndpointHealthDegraded || v3.CircuitOpenUntilMS != nil {
		t.Fatalf("expected ep3 degraded after cooldown expiry, got %+v", v3)
	}

	// Recovery on ep3 -> healthy, healthy_endpoints_count increments to 2.
	engine.Health().RecordSuccess(acc2.ID, ep3.ID, 92*time.Millisecond)
	servers, err = f.Accounts.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv, v3 = findServerEndpoint(t, servers, ep3.ID)
	if srv.HealthyEndpointsCount != 2 || v3.HealthStatus != accounts.EndpointHealthHealthy ||
		v3.ConsecutiveFailures != 0 || v3.LastErrorCode != nil || v3.LastLatencyMS == nil || *v3.LastLatencyMS != 92 {
		t.Fatalf("unexpected recovered ep3: %+v (healthy=%d)", v3, srv.HealthyEndpointsCount)
	}

	// Verify DB sync_runs fallback after restart (fresh accounts.Service with no runtime tracker state).
	startedAt := now.Add(-10 * time.Second).UnixMilli()
	finishedAt := now.Add(-9850 * time.Millisecond).UnixMilli()
	errCode := "timeout"
	if err := f.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		return tx.Create(&storage.SyncRun{
			ID:                storage.NewID(),
			AccountID:         acc1.ID,
			ServerID:          server.ID,
			EndpointID:        ep2.ID,
			CredentialVersion: 1,
			ConfigVersion:     1,
			Kind:              "snapshot",
			State:             "failed",
			DueAtMS:           startedAt,
			NotBeforeMS:       startedAt,
			StartedAtMS:       &startedAt,
			FinishedAtMS:      &finishedAt,
			Attempt:           1,
			ErrorCode:         &errCode,
		}).Error
	}); err != nil {
		t.Fatal(err)
	}
	restarted := accounts.New(f.Store, f.Vault, func(string) bool { return true })
	restarted.Now = func() time.Time { return now }
	restartedServers, err := restarted.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, v2Restarted := findServerEndpoint(t, restartedServers, ep2.ID)
	if v2Restarted.HealthStatus != accounts.EndpointHealthDegraded || v2Restarted.ConsecutiveFailures != 1 ||
		v2Restarted.LastLatencyMS == nil || *v2Restarted.LastLatencyMS != 150 ||
		v2Restarted.LastErrorCode == nil || *v2Restarted.LastErrorCode != "timeout" {
		t.Fatalf("unexpected DB fallback view for ep2: %+v", v2Restarted)
	}
}

func TestEndpointProbeHTTPAndZeroCredentials(t *testing.T) {
	f := testutil.New(t, true)
	ctx := t.Context()

	server, epRaw, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt5",
		BrokerName: "Synthetic MT5",
		ServerName: "Synthetic-MT5-Live",
		IPAddress:  "203.0.113.9",
		Port:       443,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep1, err := f.Accounts.Review(ctx, epRaw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic evidence",
		EvidenceSHA256: strings.Repeat("cd", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2 := reviewedCollectionPoint(t, f, server.ID, 444)

	// Explicitly remove vault readiness to prove probe NEVER opens credentials or vault.
	f.Accounts.Vault = &vault.Vault{}

	engine := syncer.New(f.Accounts, nil, syncer.Options{CircuitFailureThreshold: 2})
	engine.Health().RecordFailureWithClass("acc-x", ep1.ID, 3500*time.Millisecond, "dial_timeout")
	engine.Health().RecordFailureWithClass("acc-x", ep1.ID, 3500*time.Millisecond, "dial_timeout")

	var probedTargets []accounts.EndpointProbeTarget
	s, err := httpapi.New(f.Auth, f.Accounts, noopScheduler{}, httpapi.Config{
		Origin: "https://portexa.test",
		EndpointProber: func(_ context.Context, target accounts.EndpointProbeTarget) accounts.EndpointProbeOutcome {
			probedTargets = append(probedTargets, target)
			if target.EndpointID == ep1.ID {
				return accounts.EndpointProbeOutcome{OK: true, LatencyMS: 42}
			}
			return accounts.EndpointProbeOutcome{OK: false, LatencyMS: 3501, ErrorCode: "dial_timeout"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Auth and CSRF checks.
	if w := request(s, "POST", "/api/endpoints/"+ep1.ID+"/probe", "", nil, "", "https://portexa.test"); w.Code != 401 {
		t.Fatalf("unauthenticated probe status=%d", w.Code)
	}
	cookie, csrf := loginHTTP(t, s)
	if w := request(s, "POST", "/api/endpoints/"+ep1.ID+"/probe", "", cookie, "", "https://portexa.test"); w.Code != 403 {
		t.Fatalf("missing CSRF probe status=%d", w.Code)
	}

	// Probe ep1 (which had an open circuit) -> succeeds, closes circuit, returns refreshed healthy endpoint.
	w := request(s, "POST", "/api/endpoints/"+ep1.ID+"/probe", "", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("probe ep1 failed: %d %s", w.Code, w.Body.String())
	}
	var res1 accounts.EndpointProbeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res1); err != nil {
		t.Fatal(err)
	}
	if !res1.OK || res1.LatencyMS != 42 || res1.Protocol != "mt5" || res1.ServerName != "Synthetic-MT5-Live" ||
		res1.ErrorCode != nil || res1.Error != nil || res1.ProbedAtMS <= 0 ||
		res1.Endpoint.HealthStatus != accounts.EndpointHealthHealthy ||
		res1.Endpoint.LastLatencyMS == nil || *res1.Endpoint.LastLatencyMS != 42 ||
		res1.Endpoint.CircuitOpenUntilMS != nil {
		t.Fatalf("unexpected probe success payload: %+v", res1)
	}

	// Probe ep2 -> fails with dial_timeout, returns HTTP 200 with ok=false and refreshed degraded endpoint.
	w = request(s, "POST", "/api/endpoints/"+ep2.ID+"/probe", "{}", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("probe ep2 failed: %d %s", w.Code, w.Body.String())
	}
	var res2 accounts.EndpointProbeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res2); err != nil {
		t.Fatal(err)
	}
	if res2.OK || res2.LatencyMS != 3501 || res2.ErrorCode == nil || *res2.ErrorCode != "dial_timeout" ||
		res2.Error == nil || *res2.Error == "" || res2.Endpoint.HealthStatus != accounts.EndpointHealthDegraded ||
		res2.Endpoint.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected probe failure payload: %+v", res2)
	}

	// GET /api/servers reflects both probe results and server healthy count.
	w = request(s, "GET", "/api/servers", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("GET /api/servers failed: %d %s", w.Code, w.Body.String())
	}
	var servers []accounts.ServerView
	if err := json.Unmarshal(w.Body.Bytes(), &servers); err != nil {
		t.Fatal(err)
	}
	srv, v1 := findServerEndpoint(t, servers, ep1.ID)
	_, v2 := findServerEndpoint(t, servers, ep2.ID)
	if srv.ActiveEndpointsCount != 2 || srv.HealthyEndpointsCount != 1 ||
		v1.HealthStatus != accounts.EndpointHealthHealthy || v2.HealthStatus != accounts.EndpointHealthDegraded {
		t.Fatalf("GET /api/servers did not reflect probe state: srv=%+v v1=%+v v2=%+v", srv, v1, v2)
	}

	// Unknown endpoint -> 404.
	if w := request(s, "POST", "/api/endpoints/missing-id/probe", "", cookie, csrf, "https://portexa.test"); w.Code != 404 {
		t.Fatalf("expected 404 for unknown endpoint, got %d", w.Code)
	}

	// Target policy rejection -> 409 and prober is never invoked.
	prevCalls := len(probedTargets)
	f.Accounts.AllowTarget = func(string) bool { return false }
	if w := request(s, "POST", "/api/endpoints/"+ep1.ID+"/probe", "", cookie, csrf, "https://portexa.test"); w.Code != 409 {
		t.Fatalf("expected 409 for blocked target, got %d %s", w.Code, w.Body.String())
	}
	if len(probedTargets) != prevCalls {
		t.Fatalf("prober invoked despite target policy denial")
	}

	// Verify DefaultEndpointProbe against a local loopback TCP listener sends zero bytes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bytesReadCh := make(chan int, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			bytesReadCh <- -1
			return
		}
		defer conn.Close()
		buf := make([]byte, 64)
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _ := conn.Read(buf)
		bytesReadCh <- n
	}()
	addr := ln.Addr().(*net.TCPAddr)
	outcome := accounts.DefaultEndpointProbe(ctx, accounts.EndpointProbeTarget{
		Protocol:  "mt4",
		IPAddress: "127.0.0.1",
		Port:      addr.Port,
	})
	if !outcome.OK {
		_ = ln.Close()
		t.Fatalf("DefaultEndpointProbe failed against local listener: %+v", outcome)
	}
	if n := <-bytesReadCh; n != 0 {
		_ = ln.Close()
		t.Fatalf("DefaultEndpointProbe wrote %d bytes; expected strictly 0 bytes (zero credentials)", n)
	}
	_ = ln.Close()

	// Closed local port -> conn_refused.
	refused := accounts.DefaultEndpointProbe(ctx, accounts.EndpointProbeTarget{
		Protocol:  "mt4",
		IPAddress: "127.0.0.1",
		Port:      addr.Port,
	})
	if refused.OK || refused.ErrorCode != "conn_refused" {
		t.Fatalf("expected conn_refused on closed port, got %+v", refused)
	}
}

func TestEndpointRetireRestoreAndLastEndpointProtection(t *testing.T) {
	f := testutil.New(t, true)
	ctx := t.Context()

	server, ep1Raw, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt4",
		BrokerName: "Synthetic Broker",
		ServerName: "Synthetic-Retire",
		IPAddress:  "203.0.113.9",
		Port:       443,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep1, err := f.Accounts.Review(ctx, ep1Raw.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic evidence",
		EvidenceSHA256: strings.Repeat("11", 32),
		AcceptRisk:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2 := reviewedCollectionPoint(t, f, server.ID, 444)
	epPending, _, err := f.Accounts.NewEndpoint(ctx, server.ID, accounts.EndpointInput{
		IPAddress:    "203.0.113.9",
		Port:         445,
		KeepExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	acc := f.Account(t, server, ep1, 9100, "USD")

	sched := &recordingScheduler{}
	s, err := httpapi.New(f.Auth, f.Accounts, sched, httpapi.Config{Origin: "https://portexa.test"})
	if err != nil {
		t.Fatal(err)
	}
	cookie, csrf := loginHTTP(t, s)

	// Active account relies solely on ep1 -> retiring ep1 must be rejected with 409.
	w := request(s, "POST", "/api/endpoints/"+ep1.ID+"/retire", "", cookie, csrf, "https://portexa.test")
	if w.Code != 409 {
		t.Fatalf("expected 409 when retiring last active endpoint, got %d %s", w.Code, w.Body.String())
	}

	// Bind ep2 as backup -> now retiring ep1 is allowed and cancels affected active account.
	backups := []string{ep2.ID}
	if err := f.Accounts.UpdateAccount(ctx, acc.ID, accounts.AccountPatch{BackupEndpointIDs: &backups}); err != nil {
		t.Fatal(err)
	}
	w = request(s, "POST", "/api/endpoints/"+ep1.ID+"/retire", "", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("retire ep1 with backup failed: %d %s", w.Code, w.Body.String())
	}
	var retiredView accounts.EndpointView
	if err := json.Unmarshal(w.Body.Bytes(), &retiredView); err != nil {
		t.Fatal(err)
	}
	if retiredView.State != "retired" || retiredView.HealthStatus != accounts.EndpointHealthRetired {
		t.Fatalf("unexpected retired view: %+v", retiredView)
	}
	_, canceled := sched.snapshot()
	if !slices.Contains(canceled, acc.ID) {
		t.Fatalf("expected scheduler.Cancel(%s), got %v", acc.ID, canceled)
	}

	// Retiring ep2 now (last remaining approved endpoint for active account) must fail with 409.
	w = request(s, "POST", "/api/endpoints/"+ep2.ID+"/retire", "", cookie, csrf, "https://portexa.test")
	if w.Code != 409 {
		t.Fatalf("expected 409 when retiring last remaining endpoint ep2, got %d %s", w.Code, w.Body.String())
	}

	// Pause account -> retiring ep2 succeeds.
	disabled := false
	if err := f.Accounts.UpdateAccount(ctx, acc.ID, accounts.AccountPatch{SyncEnabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	w = request(s, "POST", "/api/endpoints/"+ep2.ID+"/retire", "", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("retire ep2 after pausing account failed: %d %s", w.Code, w.Body.String())
	}

	// Restore ep1 -> returns to reviewed (preserving evidence/risk), wakes scheduler, clears failure state.
	wakesBefore, _ := sched.snapshot()
	w = request(s, "POST", "/api/endpoints/"+ep1.ID+"/restore", "", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("restore ep1 failed: %d %s", w.Code, w.Body.String())
	}
	var restoredView accounts.EndpointView
	if err := json.Unmarshal(w.Body.Bytes(), &restoredView); err != nil {
		t.Fatal(err)
	}
	if restoredView.State != "reviewed" || restoredView.EvidenceRef == nil || restoredView.ReviewedAtMS == nil ||
		restoredView.RiskAcceptedAtMS == nil || restoredView.HealthStatus != accounts.EndpointHealthUntested {
		t.Fatalf("unexpected restored reviewed view: %+v", restoredView)
	}
	wakesAfter, _ := sched.snapshot()
	if wakesAfter <= wakesBefore {
		t.Fatalf("expected scheduler.Wake on restoring reviewed endpoint")
	}

	// Retire and restore pending endpoint -> returns to pending.
	if w := request(s, "POST", "/api/endpoints/"+epPending.ID+"/retire", "", cookie, csrf, "https://portexa.test"); w.Code != 200 {
		t.Fatalf("retire pending failed: %d %s", w.Code, w.Body.String())
	}
	w = request(s, "POST", "/api/endpoints/"+epPending.ID+"/restore", "", cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("restore pending failed: %d %s", w.Code, w.Body.String())
	}
	var restoredPending accounts.EndpointView
	if err := json.Unmarshal(w.Body.Bytes(), &restoredPending); err != nil {
		t.Fatal(err)
	}
	if restoredPending.State != "pending" || restoredPending.Approved() {
		t.Fatalf("expected pending state on restore, got %+v", restoredPending)
	}

	// Duplicate active address on restore -> 400.
	if _, _, err := f.Accounts.NewEndpoint(ctx, server.ID, accounts.EndpointInput{
		IPAddress:    ep2.IPAddress,
		Port:         ep2.Port,
		KeepExisting: true,
	}); err != nil {
		t.Fatal(err)
	}
	if w := request(s, "POST", "/api/endpoints/"+ep2.ID+"/restore", "", cookie, csrf, "https://portexa.test"); w.Code != 400 {
		t.Fatalf("expected 400 restoring duplicate active address, got %d %s", w.Code, w.Body.String())
	}

	// Unknown endpoint -> 404.
	if w := request(s, "POST", "/api/endpoints/missing/retire", "", cookie, csrf, "https://portexa.test"); w.Code != 404 {
		t.Fatalf("expected 404 retiring missing endpoint, got %d", w.Code)
	}
	if w := request(s, "POST", "/api/endpoints/missing/restore", "", cookie, csrf, "https://portexa.test"); w.Code != 404 {
		t.Fatalf("expected 404 restoring missing endpoint, got %d", w.Code)
	}
}

func TestDeadEndpointFastDialTimeoutFailover(t *testing.T) {
	for _, protocol := range []string{"mt4", "mt5"} {
		t.Run(protocol, func(t *testing.T) {
			f := testutil.New(t, false)
			ctx := t.Context()

			server, _, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
				Protocol:   protocol,
				BrokerName: "Synthetic Broker",
				ServerName: "Synthetic-FastDial",
				IPAddress:  "203.0.113.9",
				Port:       443,
			})
			if err != nil {
				t.Fatal(err)
			}
			deadPrimary := reviewedCollectionPoint(t, f, server.ID, 443)
			healthyBackup := reviewedCollectionPoint(t, f, server.ID, 444)
			acc := f.Account(t, server, deadPrimary, 9200, "USD")
			backups := []string{healthyBackup.ID}
			if err := f.Accounts.UpdateAccount(ctx, acc.ID, accounts.AccountPatch{BackupEndpointIDs: &backups}); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var seenDialTimeout time.Duration
			var attempts []int

			engine := syncer.New(f.Accounts, func(ctx context.Context, cfg mt4.Config, opts mt4.Options) (mt4.Result, error) {
				mu.Lock()
				seenDialTimeout = opts.DialTimeout
				mu.Unlock()
				if strings.HasSuffix(cfg.Address, ":443") {
					mu.Lock()
					attempts = append(attempts, 443)
					mu.Unlock()
					// Simulate fast dial timeout while snapshot ctx (15s) still has ample budget.
					time.Sleep(25 * time.Millisecond)
					return mt4.Result{}, &mt4.Error{Code: mt4.Timeout, Operation: "connect", NetClass: mt4.NetErrDialTimeout}
				}
				mu.Lock()
				attempts = append(attempts, 444)
				mu.Unlock()
				return testutil.Result("USD"), nil
			}, syncer.Options{
				Interval:    time.Hour,
				Timeout:     15 * time.Second,
				DialTimeout: 3500 * time.Millisecond,
				FetchMT5WithOptions: func(ctx context.Context, cfg mt5.Config, opts mt5.SnapshotOptions) (mt5.Result, error) {
					mu.Lock()
					seenDialTimeout = opts.DialTimeout
					mu.Unlock()
					if cfg.Port == 443 {
						mu.Lock()
						attempts = append(attempts, 443)
						mu.Unlock()
						time.Sleep(25 * time.Millisecond)
						// Simulate mt5.classifyDialError returning net.Error timeout wrapping os.ErrDeadlineExceeded.
						return mt5.Result{}, fakeDialTimeoutErr{}
					}
					mu.Lock()
					attempts = append(attempts, 444)
					mu.Unlock()
					return testutil.MT5Snapshot(), nil
				},
			})

			started := time.Now()
			startEngine(t, engine)

			eventually(t, func() bool {
				var count int64
				f.Store.Read.Model(&storage.SyncRun{}).Where("account_id = ? AND state = 'succeeded'", acc.ID).Count(&count)
				return count == 1
			})
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("failover took too long (%v); dead dial should fail over immediately", elapsed)
			}

			mu.Lock()
			gotDial := seenDialTimeout
			gotAttempts := slices.Clone(attempts)
			mu.Unlock()

			if gotDial != 3500*time.Millisecond {
				t.Fatalf("expected DialTimeout=3500ms forwarded to %s client, got %v", protocol, gotDial)
			}
			if !slices.Equal(gotAttempts, []int{443, 444}) {
				t.Fatalf("unexpected failover sequence for %s: %v", protocol, gotAttempts)
			}

			// Verify dead primary recorded failure & healthy backup recorded success in GET /api/servers view.
			servers, err := f.Accounts.Servers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			srv, vDead := findServerEndpoint(t, servers, deadPrimary.ID)
			_, vBackup := findServerEndpoint(t, servers, healthyBackup.ID)
			if srv.ActiveEndpointsCount != 2 || srv.HealthyEndpointsCount != 1 {
				t.Fatalf("expected active=2 healthy=1 after failover, got active=%d healthy=%d", srv.ActiveEndpointsCount, srv.HealthyEndpointsCount)
			}
			if vDead.HealthStatus != accounts.EndpointHealthDegraded || vDead.ConsecutiveFailures != 1 {
				t.Fatalf("expected dead primary degraded, got %+v", vDead)
			}
			if vBackup.HealthStatus != accounts.EndpointHealthHealthy || vBackup.LastLatencyMS == nil {
				t.Fatalf("expected healthy backup after failover, got %+v", vBackup)
			}
		})
	}
}

func TestSyncerDefaultDialTimeoutIsWithinFastFailBounds(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()

	server, _, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt4",
		BrokerName: "Synthetic Broker",
		ServerName: "Synthetic-DefaultDial",
		IPAddress:  "203.0.113.9",
		Port:       443,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep := reviewedCollectionPoint(t, f, server.ID, 443)
	acc := f.Account(t, server, ep, 9201, "USD")

	dialCh := make(chan time.Duration, 1)
	engine := syncer.New(f.Accounts, func(_ context.Context, _ mt4.Config, opts mt4.Options) (mt4.Result, error) {
		select {
		case dialCh <- opts.DialTimeout:
		default:
		}
		return testutil.Result("USD"), nil
	}, syncer.Options{Interval: time.Hour})
	startEngine(t, engine)

	select {
	case got := <-dialCh:
		if got < 3*time.Second || got > 4*time.Second {
			t.Fatalf("default DialTimeout=%v out of expected 3s..4s range", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for account %s snapshot attempt", acc.ID)
	}

	// Ensure dead endpoint error does not leak errors.New raw socket details in sanitized summary.
	if msg := accounts.SanitizeEndpointErrorSummary("dial_timeout"); msg == "" || strings.Contains(msg, "203.") {
		t.Fatalf("unexpected error summary: %q", msg)
	}
	if !errors.Is(accounts.ErrLastEndpoint, accounts.ErrLastEndpoint) {
		t.Fatal("ErrLastEndpoint sentinel check failed")
	}
}
