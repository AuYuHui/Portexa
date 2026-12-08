package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/discovery"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/tests/testutil"
)

func TestTradeClockPreservesCalibrationAcrossConfiguredBackupFailover(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	f := testutil.New(t, false)
	f.Accounts.Now = func() time.Time { return now }
	ctx := context.Background()

	catalog := discovery.New(discovery.Options{
		Now:         func() time.Time { return now },
		AllowTarget: f.Accounts.AllowTarget,
		Fetch: func(context.Context, string) ([]byte, error) {
			return []byte(directoryBody), nil
		},
	})
	candidates, err := catalog.Search(ctx, "Synthetic")
	if err != nil || len(candidates) != 1 {
		t.Fatalf("directory search failed: %v", err)
	}
	server, primary, err := f.Accounts.CreateDiscoveredServer(ctx, candidates[0], []int{0, 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	var endpoints []storage.Endpoint
	if err := f.Store.Read.Where("server_id = ? AND state = 'reviewed'", server.ID).Order("revision").Find(&endpoints).Error; err != nil || len(endpoints) != 2 {
		t.Fatalf("expected 2 reviewed endpoints, got %d (%v)", len(endpoints), err)
	}
	backup := endpoints[1]
	account := f.Account(t, server, primary, 7991, "USC")
	backups := []string{backup.ID}
	if err := f.Accounts.UpdateAccount(ctx, account.ID, accounts.AccountPatch{BackupEndpointIDs: &backups}); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&account, "id = ?", account.ID).Error; err != nil {
		t.Fatal(err)
	}

	// Learn UTC+2 (120 min) via observations recorded on the primary endpoint.
	learnClock(t, f, account, &now, 1001, 120)
	before := clockView(t, f)
	if before.TimeMode != "calibrated" || before.TimeZone != "UTC+2" || before.AutomaticTimeZone.EvidenceCount != 3 {
		t.Fatalf("expected calibrated clock before failover, got %+v", before)
	}
	var rulesBefore int64
	if err := f.Store.Read.Table("server_time_rule_sets").Where("server_id = ?", server.ID).Count(&rulesBefore).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate failover: last_collection_endpoint_id switches to the configured backup endpoint.
	if err := f.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		return tx.Model(&storage.Account{}).Where("id = ?", account.ID).Update("last_collection_endpoint_id", backup.ID).Error
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := f.Accounts.RefreshServerTimes(ctx); err != nil {
		t.Fatal(err)
	}
	after := clockView(t, f)
	if after.TimeMode != "calibrated" || after.TimeZone != "UTC+2" || after.AutomaticTimeZone.EvidenceCount != 3 {
		t.Fatalf("failover to configured backup dropped clock calibration: %+v", after)
	}
	var rulesAfter int64
	if err := f.Store.Read.Table("server_time_rule_sets").Where("server_id = ?", server.ID).Count(&rulesAfter).Error; err != nil {
		t.Fatal(err)
	}
	if rulesAfter != rulesBefore {
		t.Fatalf("failover caused unexpected ruleset churn: before=%d after=%d", rulesBefore, rulesAfter)
	}

	// Security boundary: retiring the primary endpoint must exclude its observations.
	if _, _, err := f.Accounts.RetireEndpoint(ctx, primary.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := f.Accounts.RefreshServerTimes(ctx); err != nil {
		t.Fatal(err)
	}
	retiredView := clockView(t, f)
	if retiredView.AutomaticTimeZone.EvidenceCount != 0 {
		t.Fatalf("retired endpoint observations were still counted: %+v", retiredView)
	}
}

func TestDirectoryCandidateProbeHTTPAndZeroCredentials(t *testing.T) {
	f := testutil.New(t, true)
	f.Accounts.Prober = func(_ context.Context, target accounts.EndpointProbeTarget) accounts.EndpointProbeOutcome {
		if target.IPAddress == "203.0.113.9" {
			return accounts.EndpointProbeOutcome{OK: true, LatencyMS: 38}
		}
		return accounts.EndpointProbeOutcome{
			OK:        false,
			LatencyMS: 3500,
			ErrorCode: "dial_timeout",
			Error:     accounts.SanitizeEndpointErrorSummary("dial_timeout"),
		}
	}
	catalog := discovery.New(discovery.Options{
		AllowTarget: f.Accounts.AllowTarget,
		Fetch: func(context.Context, string) ([]byte, error) {
			return []byte(directoryBody), nil
		},
	})
	s, err := httpapi.New(f.Auth, f.Accounts, noopScheduler{}, httpapi.Config{
		Origin:    "https://portexa.test",
		Directory: catalog,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated requests must be rejected.
	if w := request(s, "POST", "/api/server-directory/probe", `{"candidate_id":"any"}`, nil, "", "https://portexa.test"); w.Code != 401 {
		t.Fatalf("expected 401 unauthenticated, got %d", w.Code)
	}

	cookie, csrf := loginHTTP(t, s)
	search := request(s, "GET", "/api/server-directory?q=Synthetic", "", cookie, "", "")
	var list []discovery.Candidate
	if err := json.Unmarshal(search.Body.Bytes(), &list); err != nil || search.Code != 200 || len(list) != 1 {
		t.Fatalf("search failed: %d %v", search.Code, err)
	}

	// Forged candidate must be rejected.
	if w := request(s, "POST", "/api/server-directory/probe", `{"candidate_id":"forged"}`, cookie, csrf, "https://portexa.test"); w.Code != 409 {
		t.Fatalf("expected 409 for unknown candidate, got %d", w.Code)
	}

	// Valid candidate returns structured per-endpoint probe outcomes.
	w := request(s, "POST", "/api/server-directory/probe", fmt.Sprintf(`{"candidate_id":%q}`, list[0].ID), cookie, csrf, "https://portexa.test")
	if w.Code != 200 {
		t.Fatalf("probe failed: %d %s", w.Code, w.Body.String())
	}
	var res accounts.DirectoryProbeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.CandidateID != list[0].ID || len(res.Results) != 2 {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if !res.Results[0].OK || res.Results[0].LatencyMS != 38 || res.Results[0].ErrorCode != nil {
		t.Fatalf("unexpected reachable result: %+v", res.Results[0])
	}
	if res.Results[1].OK || res.Results[1].ErrorCode == nil || *res.Results[1].ErrorCode != "dial_timeout" {
		t.Fatalf("unexpected unreachable result: %+v", res.Results[1])
	}

	// AllowTarget rejection is surfaced safely without dialing.
	blockedRes, err := f.Accounts.ProbeDirectoryCandidate(context.Background(), discovery.Candidate{
		ID:         "blocked-cand",
		Protocol:   "mt4",
		ServerName: "Synthetic-Private",
		Endpoints:  []discovery.Access{{IPAddress: "127.0.0.1", Port: 443}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blockedRes.Results) != 1 || blockedRes.Results[0].OK || blockedRes.Results[0].ErrorCode == nil || *blockedRes.Results[0].ErrorCode != "target_blocked" {
		t.Fatalf("private IP was not blocked safely: %+v", blockedRes)
	}
}
