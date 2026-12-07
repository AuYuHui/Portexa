package app_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

func explainPlan(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	type planRow struct {
		ID     int    `gorm:"column:id"`
		Parent int    `gorm:"column:parent"`
		NotUse int    `gorm:"column:notused"`
		Detail string `gorm:"column:detail"`
	}
	var rows []planRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nSQL: %s", err, query)
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, r.Detail)
	}
	return strings.Join(lines, "\n")
}

func assertPlanContains(t *testing.T, name, plan string, want ...string) {
	t.Helper()
	for _, needle := range want {
		if !strings.Contains(plan, needle) {
			t.Errorf("%s: query plan missing %q\nactual plan:\n%s", name, needle, plan)
		}
	}
}

func assertPlanNotContains(t *testing.T, name, plan string, forbid ...string) {
	t.Helper()
	for _, needle := range forbid {
		if strings.Contains(plan, needle) {
			t.Errorf("%s: query plan unexpectedly contains %q\nactual plan:\n%s", name, needle, plan)
		}
	}
}

func TestStorePRAGMAsAndMigrationV22(t *testing.T) {
	f := testutil.New(t, false)
	var version, cacheSize, tempStore, fk int
	if err := f.Store.Read.Raw("PRAGMA user_version").Scan(&version).Error; err != nil || version != storage.SchemaVersion || storage.SchemaVersion < 22 {
		t.Fatalf("unexpected user_version=%d schema=%d err=%v", version, storage.SchemaVersion, err)
	}
	if err := f.Store.Read.Raw("PRAGMA cache_size").Scan(&cacheSize).Error; err != nil || cacheSize != -32768 {
		t.Fatalf("unexpected read cache_size=%d err=%v", cacheSize, err)
	}
	if err := f.Store.Read.Raw("PRAGMA temp_store").Scan(&tempStore).Error; err != nil || tempStore != 2 {
		t.Fatalf("unexpected read temp_store=%d err=%v", tempStore, err)
	}
	if err := f.Store.Read.Raw("PRAGMA foreign_keys").Scan(&fk).Error; err != nil || fk != 1 {
		t.Fatalf("unexpected read foreign_keys=%d err=%v", fk, err)
	}
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		var wCache, wTemp, wSync int
		if err := tx.Raw("PRAGMA cache_size").Scan(&wCache).Error; err != nil || wCache != -32768 {
			t.Fatalf("unexpected write cache_size=%d err=%v", wCache, err)
		}
		if err := tx.Raw("PRAGMA temp_store").Scan(&wTemp).Error; err != nil || wTemp != 2 {
			t.Fatalf("unexpected write temp_store=%d err=%v", wTemp, err)
		}
		if err := tx.Raw("PRAGMA synchronous").Scan(&wSync).Error; err != nil || wSync != 2 {
			t.Fatalf("unexpected write synchronous=%d err=%v", wSync, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify upgrading a v21 database creates all v22 performance indexes idempotently.
	path := filepath.Join(t.TempDir(), "synthetic-v21.sqlite")
	if err := f.Store.Backup(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	expectedIndexes := []string{
		"history_order_event_time",
		"history_funds_command6_page",
		"history_funds_command6_time",
		"history_order_recent_trades",
		"history_mt5_order_ticket",
		"history_runs_succeeded_reason",
		"history_runs_succeeded_coverage",
		"history_runs_failed_ids",
		"sessions_revoked",
	}
	for _, idx := range expectedIndexes {
		if _, err := raw.Exec("DROP INDEX " + idx); err != nil {
			t.Fatalf("drop index %s: %v", idx, err)
		}
	}
	if _, err := raw.Exec("PRAGMA user_version=21"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Read.Raw("PRAGMA user_version").Scan(&version).Error; err != nil || version != 22 {
		t.Fatalf("expected migrated version 22, got %d (%v)", version, err)
	}
	var names []string
	if err := reopened.Read.Raw("SELECT name FROM sqlite_master WHERE type='index'").Scan(&names).Error; err != nil {
		t.Fatal(err)
	}
	present := make(map[string]bool, len(names))
	for _, n := range names {
		present[n] = true
	}
	for _, idx := range expectedIndexes {
		if !present[idx] {
			t.Errorf("missing expected v22 index %q", idx)
		}
	}
}

func TestPerformanceExplainQueryPlans(t *testing.T) {
	f, account, now, _ := fundingFixture(t)
	db := f.Store.Read

	// 1. analyticsEvents range query (eliminates Temp B-Tree).
	plan := explainPlan(t, db, `
		SELECT o.*, c.category AS manual_category
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		LEFT JOIN cash_flow_classifications AS c ON c.account_id=o.account_id AND c.ticket=o.ticket
			AND c.revision=(SELECT MAX(c2.revision) FROM cash_flow_classifications AS c2 WHERE c2.account_id=o.account_id AND c2.ticket=o.ticket)
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.command IN (0,1,6,7)
			AND o.event_time_wall>=? AND o.event_time_wall<?
		ORDER BY o.event_time_wall, o.ticket
		LIMIT 1000`, account.ID, "mt5_deals_complete", 1700000000, 1800000000)
	t.Logf("analyticsEvents:\n%s", plan)
	assertPlanContains(t, "analyticsEvents", plan, "history_order_event_time")
	assertPlanNotContains(t, "analyticsEvents", plan, "USE TEMP B-TREE")

	// 2. readFundingView command=6 query.
	plan = explainPlan(t, db, `
		SELECT o.net_profit, o.revision
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		LEFT JOIN cash_flow_classifications AS c ON c.account_id=o.account_id AND c.ticket=o.ticket
			AND c.revision=(SELECT MAX(c2.revision) FROM cash_flow_classifications AS c2 WHERE c2.account_id=o.account_id AND c2.ticket=o.ticket)
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.unit_revision=? AND o.native_currency=? AND o.command=6`,
		account.ID, "mt5_deals_complete", account.UnitRevision, "USD")
	t.Logf("readFundingView:\n%s", plan)
	assertPlanContains(t, "readFundingView", plan, "history_funds_command6_page")

	// 3. Funds unclassified=true with cursor.
	plan = explainPlan(t, db, `
		SELECT o.*, c.revision AS manual_revision
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		LEFT JOIN cash_flow_classifications AS c ON c.account_id=o.account_id AND c.ticket=o.ticket
			AND c.revision=(SELECT MAX(c2.revision) FROM cash_flow_classifications AS c2 WHERE c2.account_id=o.account_id AND c2.ticket=o.ticket)
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.unit_revision=? AND o.native_currency=? AND o.command=6
			AND (o.event_time_wall, o.ticket) < (?, ?)
		ORDER BY o.event_time_wall DESC, o.ticket DESC
		LIMIT 50`,
		account.ID, "mt5_deals_complete", account.UnitRevision, "USD", 1800000000, 100)
	t.Logf("Funds(unclassified=true):\n%s", plan)
	assertPlanContains(t, "Funds(unclassified=true)", plan, "history_funds_command6_page")
	assertPlanNotContains(t, "Funds(unclassified=true)", plan, "USE TEMP B-TREE")

	// 4. trendFundEvents command=6 time range.
	plan = explainPlan(t, db, `
		SELECT o.*
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.command=6 AND o.event_time_wall>=? AND o.event_time_wall<?
		ORDER BY o.event_time_wall, o.ticket
		LIMIT 501`, account.ID, "mt5_deals_complete", 1700000000, 1800000000)
	t.Logf("trendFundEvents:\n%s", plan)
	assertPlanContains(t, "trendFundEvents", plan, "history_funds_command6_time")
	assertPlanNotContains(t, "trendFundEvents", plan, "USE TEMP B-TREE")

	// 5. restSchedule recent symbols covering index.
	plan = explainPlan(t, db, `
		SELECT o.symbol
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.unit_revision=? AND o.command IN (0,1)
		ORDER BY o.event_time_wall DESC, o.ticket DESC
		LIMIT 100`, account.ID, "mt5_deals_complete", account.UnitRevision)
	t.Logf("restSchedule:\n%s", plan)
	assertPlanContains(t, "restSchedule", plan, "COVERING INDEX history_order_recent_trades")
	assertPlanNotContains(t, "restSchedule", plan, "USE TEMP B-TREE")

	// 6. OrderHistory MT4 ticket lookup.
	plan = explainPlan(t, db, `
		SELECT o.ticket, o.event_time_wall, o.mt5_wall_time_ms, o.net_profit
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.unit_revision=? AND o.native_currency=? AND o.command IN (0,1) AND o.close_time_wall>0
			AND o.mt5_deal_type IS NULL AND o.ticket=?`,
		account.ID, "mt5_deals_complete", account.UnitRevision, "USD", 1)
	t.Logf("OrderHistory MT4 ticket:\n%s", plan)
	assertPlanContains(t, "OrderHistory MT4 ticket", plan, "ticket=?")

	// 7. OrderHistory MT5 ticket lookup (step 1 covering index lookup + step 2 PK lookup, with and without time range).
	plan = explainPlan(t, db, `
		SELECT ticket FROM history_order_revisions
		WHERE account_id=? AND mt5_order_ticket=? AND mt5_order_ticket IS NOT NULL`,
		account.ID, 42)
	t.Logf("OrderHistory MT5 order_ticket index lookup:\n%s", plan)
	assertPlanContains(t, "OrderHistory MT5 order_ticket lookup", plan, "COVERING INDEX history_mt5_order_ticket")

	plan = explainPlan(t, db, `
		SELECT o.ticket, o.event_time_wall, o.mt5_wall_time_ms, o.net_profit
		FROM history_order_revisions AS o
		JOIN history_order_heads AS h ON h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision
		WHERE o.account_id=?
			AND (o.mt5_deal_type IS NULL OR EXISTS (SELECT 1 FROM history_runs r WHERE r.id=o.source_run_id AND r.completion_reason=?))
			AND o.unit_revision=? AND o.native_currency=? AND o.command IN (0,1) AND o.close_time_wall>0
			AND o.mt5_deal_type IN (0,1) AND o.mt5_entry IN (1,2,3)
			AND h.ticket IN (?, ?) AND o.ticket IN (?, ?) AND (o.ticket=? OR o.mt5_order_ticket=?)
			AND +o.event_time_wall>=? AND +o.event_time_wall<?`,
		account.ID, "mt5_deals_complete", account.UnitRevision, "USD", 42, 43, 42, 43, 42, 42, 1700000000, 1800000000)
	t.Logf("OrderHistory MT5 ticket (resolved tickets IN + date bounds):\n%s", plan)
	assertPlanContains(t, "OrderHistory MT5 ticket", plan,
		"SEARCH h USING INDEX sqlite_autoindex_history_order_heads_1 (account_id=? AND ticket=?)",
		"SEARCH o USING INDEX sqlite_autoindex_history_order_revisions_1 (account_id=? AND ticket=? AND revision=?)")
	assertPlanNotContains(t, "OrderHistory MT5 ticket", plan, "history_mt5_deal_page", "history_order_event_time", "history_order_recent_trades")

	// 8. analyticsSource / orderHistoryCoverage (JOIN and correlated scalar subquery forms, MT4 & MT5).
	plan = explainPlan(t, db, `
		SELECT c.*, (SELECT r.started_at_ms FROM history_runs r
			WHERE r.account_id=c.account_id AND r.coverage_id=c.id AND r.state='succeeded'
			ORDER BY r.started_at_ms DESC LIMIT 1) AS source_through_ms
		FROM history_coverage c
		WHERE c.account_id=? AND c.unit_revision=?
		ORDER BY c.start_wall, c.end_wall`, account.ID, account.UnitRevision)
	t.Logf("analyticsSource MT4 scalar subquery:\n%s", plan)
	assertPlanContains(t, "analyticsSource MT4 scalar", plan, "COVERING INDEX history_runs_succeeded_coverage")

	plan = explainPlan(t, db, `
		SELECT c.*, (SELECT r.started_at_ms FROM history_runs r
			WHERE r.account_id=c.account_id AND r.coverage_id=c.id AND r.state='succeeded' AND r.completion_reason=?
			ORDER BY r.started_at_ms DESC LIMIT 1) AS source_through_ms
		FROM history_coverage c
		WHERE c.account_id=? AND c.unit_revision=?
		ORDER BY c.start_wall, c.end_wall`, "mt5_deals_complete", account.ID, account.UnitRevision)
	t.Logf("analyticsSource MT5 scalar subquery:\n%s", plan)
	assertPlanContains(t, "analyticsSource MT5 scalar", plan, "COVERING INDEX history_runs_succeeded_reason")

	// 8. analyticsSource / orderHistoryCoverage (MT4 & MT5).
	plan = explainPlan(t, db, `
		SELECT c.*, MAX(r.started_at_ms) AS source_through_ms
		FROM history_coverage c
		JOIN history_runs r ON r.coverage_id=c.id AND r.account_id=c.account_id AND r.state='succeeded'
		WHERE c.account_id=? AND c.unit_revision=?
		GROUP BY c.id
		ORDER BY c.start_wall, c.end_wall`, account.ID, account.UnitRevision)
	t.Logf("analyticsSource MT4:\n%s", plan)
	assertPlanContains(t, "analyticsSource MT4", plan, "COVERING INDEX history_runs_succeeded_coverage")

	plan = explainPlan(t, db, `
		SELECT c.*, MAX(r.started_at_ms) AS source_through_ms
		FROM history_coverage c
		JOIN history_runs r ON r.coverage_id=c.id AND r.account_id=c.account_id AND r.state='succeeded'
		WHERE c.account_id=? AND c.unit_revision=? AND r.completion_reason=?
		GROUP BY c.id
		ORDER BY c.start_wall, c.end_wall`, account.ID, account.UnitRevision, "mt5_deals_complete")
	t.Logf("analyticsSource MT5:\n%s", plan)
	assertPlanContains(t, "analyticsSource MT5", plan, "COVERING INDEX history_runs_succeeded_reason")

	// 9. DiscardUnpublishedHistory (startup recovery) & DiscardUnpublishedHistoryRun (single run).
	plan = explainPlan(t, db, `
		DELETE FROM history_order_revisions AS o
		WHERE o.source_run_id IN (SELECT id FROM history_runs WHERE state IN ('failed','canceled','interrupted'))
		AND NOT EXISTS (SELECT 1 FROM history_order_heads h
			WHERE h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision)`)
	t.Logf("DiscardUnpublishedHistory:\n%s", plan)
	assertPlanContains(t, "DiscardUnpublishedHistory", plan, "history_runs_failed_ids", "history_order_run")

	plan = explainPlan(t, db, `
		DELETE FROM history_order_revisions AS o
		WHERE o.source_run_id=?
		AND NOT EXISTS (SELECT 1 FROM history_order_heads h
			WHERE h.account_id=o.account_id AND h.ticket=o.ticket AND h.revision=o.revision)`, "run-1")
	t.Logf("DiscardUnpublishedHistoryRun:\n%s", plan)
	assertPlanContains(t, "DiscardUnpublishedHistoryRun", plan, "history_order_run")
	assertPlanNotContains(t, "DiscardUnpublishedHistoryRun", plan, "history_runs")

	// 10. pruneSessions multi-index OR.
	before := now.Add(-7 * 24 * time.Hour).UnixMilli()
	plan = explainPlan(t, db, `
		DELETE FROM sessions WHERE token_sha256 IN (
			SELECT token_sha256 FROM sessions WHERE expires_at_ms < ? OR revoked_at_ms < ? LIMIT 1000
		)`, before, before)
	t.Logf("pruneSessions:\n%s", plan)
	assertPlanContains(t, "pruneSessions", plan, "sessions_expiry", "sessions_revoked")
	assertPlanNotContains(t, "pruneSessions", plan, "SCAN sessions")

	// 11. visitPortfolioSnapshots bounded expression index scan.
	from := now.Add(-2 * time.Hour).UnixMilli()
	to := now.UnixMilli()
	afterBucket := (from+59999)/60000 - 1
	plan = explainPlan(t, db, `
		SELECT (observed_to_ms+59999)/60000 AS bucket, MAX(observed_to_ms) AS stamp
		FROM account_snapshots
		WHERE account_id=? AND observed_to_ms>=? AND observed_to_ms<?
		  AND (observed_to_ms+59999)/60000>?
		  AND (observed_to_ms+59999)/60000<=(?+59999)/60000
		GROUP BY (observed_to_ms+59999)/60000
		ORDER BY (observed_to_ms+59999)/60000 LIMIT 2048`,
		account.ID, from, to, afterBucket, to)
	t.Logf("visitPortfolioSnapshots:\n%s", plan)
	assertPlanContains(t, "visitPortfolioSnapshots", plan, "snapshots_account_minute", "<expr>>?", "<expr><")
	assertPlanNotContains(t, "visitPortfolioSnapshots", plan, "USE TEMP B-TREE")
}

func TestDiscardUnpublishedHistoryRunOnlyDeletesTargetRun(t *testing.T) {
	f, account, now, _ := fundingFixture(t)
	ctx := t.Context()

	// Create two running/failed runs with unpublished staging rows.
	if err := f.Accounts.RequestHistory(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	job1, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	order1 := storage.HistoryOrder{
		AccountID: account.ID, Ticket: 90001, Revision: 1, SourceRunID: job1.Run.ID,
		SourceHash: make([]byte, 32), UnitRevision: account.UnitRevision, NativeCurrency: "USD",
		Command: 0, Symbol: "EURUSD", EventTimeWall: job1.Coverage.StartWall + 1,
		OpenTimeWall: job1.Coverage.StartWall, CloseTimeWall: job1.Coverage.StartWall + 1,
	}
	otherRunID := storage.NewID()
	if err := f.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		if err := tx.Create(&order1).Error; err != nil {
			return err
		}
		otherRun := storage.HistoryRun{
			ID: otherRunID, AccountID: account.ID, ServerID: account.ServerID, EndpointID: job1.Run.EndpointID,
			CoverageID: job1.Coverage.ID, ConfigVersion: account.ConfigVersion, UnitRevision: account.UnitRevision,
			NativeCurrency: "USD", State: "failed", StartedAtMS: now.UnixMilli() - 1000,
		}
		if err := tx.Create(&otherRun).Error; err != nil {
			return err
		}
		order2 := order1
		order2.Ticket = 90002
		order2.SourceRunID = otherRunID
		return tx.Create(&order2).Error
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.Accounts.FailHistory(ctx, job1, accounts.Failure{Code: "timeout", Operation: "history"}, false); err != nil {
		t.Fatal(err)
	}

	// job1's unpublished row must be removed, while otherRunID's row and published rows remain untouched.
	var countJob1, countOther, countPublished int64
	if err := f.Store.Read.Model(&storage.HistoryOrder{}).Where("source_run_id=?", job1.Run.ID).Count(&countJob1).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.Model(&storage.HistoryOrder{}).Where("source_run_id=?", otherRunID).Count(&countOther).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.Model(&storage.HistoryOrderHead{}).Where("account_id=?", account.ID).Count(&countPublished).Error; err != nil {
		t.Fatal(err)
	}
	if countJob1 != 0 || countOther != 1 || countPublished == 0 {
		t.Fatalf("unexpected row counts: job1=%d other=%d published=%d", countJob1, countOther, countPublished)
	}

	// Full recovery cleanup still removes otherRunID's unpublished row.
	if err := f.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		return storage.DiscardUnpublishedHistory(tx)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.Model(&storage.HistoryOrder{}).Where("source_run_id=?", otherRunID).Count(&countOther).Error; err != nil {
		t.Fatal(err)
	}
	if countOther != 0 {
		t.Fatalf("expected full recovery cleanup to remove otherRunID row, remaining=%d", countOther)
	}
}

func TestStageHistoryLargeBatchPublishesAllOrders(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	f, account := dailyFixture(t, &now, "UTC")
	ctx := t.Context()
	job, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	const total = 2305
	trades := make([]mt4.Trade, 0, total)
	for i := 0; i < total; i++ {
		wall := job.Coverage.StartWall + uint32(i+1)
		trades = append(trades, mt4.Trade{
			Ticket: int32(10000 + i), Command: int32(i % 2), Symbol: "EURUSD",
			OpenTime: wall - 10, CloseTime: wall, Profit: 1.25,
		})
	}
	publishHistory(t, f, job, trades, now)
	var heads int64
	if err := f.Store.Read.Model(&storage.HistoryOrderHead{}).Where("account_id=?", account.ID).Count(&heads).Error; err != nil {
		t.Fatal(err)
	}
	if heads != total {
		t.Fatalf("expected %d published orders, got %d", total, heads)
	}
}

func TestFundsEliminatesNPlusOneAndPreservesClassifications(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	f, account := dailyFixture(t, &now, "UTC")
	ctx := t.Context()
	job, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	trades := make([]mt4.Trade, 0, 60)
	for i := 0; i < 60; i++ {
		cmd := int32(6)
		comment := ""
		if i%5 == 0 {
			comment = "Deposit wire"
		} else if i%7 == 0 {
			cmd = 7
		}
		trades = append(trades, mt4.Trade{
			Ticket: int32(2000 + i), Command: cmd, OpenTime: job.Coverage.StartWall + uint32(i+1),
			Profit: float64(10 + i), Comment: comment,
		})
	}
	publishHistory(t, f, job, trades, now)
	classify(t, f, account.ID, 2001, 1, 0, "deposit")
	classify(t, f, account.ID, 2001, 1, 1, "rebate")

	var queryCount atomic.Int64
	const cbName = "test_funds_query_counter"
	if err := f.Store.Read.Callback().Query().Before("gorm:query").Register(cbName, func(*gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	defer f.Store.Read.Callback().Query().Remove(cbName)

	page, err := f.Accounts.Funds(ctx, account.ID, "", 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 50 || page.NextCursor == "" {
		t.Fatalf("unexpected page len=%d cursor=%q", len(page.Items), page.NextCursor)
	}
	// Previously 50 items caused 50+ extra SELECT queries on cash_flow_classifications.
	if got := queryCount.Load(); got > 10 {
		t.Fatalf("expected bounded queries without N+1, got %d queries for 50 items", got)
	}
	// Verify second page continues cleanly and manual revision 2 is preserved.
	page2, err := f.Accounts.Funds(ctx, account.ID, page.NextCursor, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 10 || page2.NextCursor != "" {
		t.Fatalf("unexpected second page len=%d cursor=%q", len(page2.Items), page2.NextCursor)
	}
	foundManual := false
	for _, item := range append(page.Items, page2.Items...) {
		if item.Ticket == 2001 {
			foundManual = true
			if item.Classification == nil || item.Classification.Source != "manual" || item.Classification.Category != "rebate" || item.Classification.Revision != 2 {
				t.Fatalf("unexpected manual classification for ticket 2001: %+v", item.Classification)
			}
		}
	}
	if !foundManual {
		t.Fatal("ticket 2001 missing from paginated funds")
	}
}

func TestOrderHistoryMT5TicketLookupByDealAndOrderTicket(t *testing.T) {
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	f, account := mt5HistoryFixture(t, &now, 0)
	ctx := t.Context()
	job, err := f.Accounts.ClaimHistory(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	wall := job.Coverage.StartWall + 60
	wallMS := int64(wall) * 1000
	dealBuy := mt5.DealBuy
	entryOut := mt5.EntryOut
	orderTicket := int64(888001)
	lots := decimal.RequireFromString("0.50")
	fee := decimal.Zero
	orders := []storage.HistoryOrder{{
		AccountID: account.ID, Ticket: 777001, Revision: 1, SourceRunID: job.Run.ID,
		SourceHash: make([]byte, 32), UnitRevision: account.UnitRevision, NativeCurrency: "USD",
		Command: 0, Symbol: "EURUSD", Digits: 5, VolumeHundredths: 50,
		OpenTimeWall: wall - 30, CloseTimeWall: wall, EventTimeWall: wall,
		OpenPrice: decimal.RequireFromString("1.10000"), ClosePrice: decimal.RequireFromString("1.10500"),
		SL: decimal.Zero, TP: decimal.Zero, Profit: decimal.RequireFromString("25.00"),
		Commission: decimal.Zero, Swap: decimal.Zero, Taxes: decimal.Zero,
		NetProfit:   decimal.RequireFromString("25.00"),
		MT5DealType: &dealBuy, MT5Entry: &entryOut, MT5OrderTicket: &orderTicket,
		MT5WallTimeMS: &wallMS, ExactLots: &lots, Fee: &fee,
	}}
	if err := f.Accounts.PublishHistory(ctx, job, orders, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	byDeal, err := f.Accounts.OrderHistory(ctx, account.ID, accounts.OrderHistoryFilter{Ticket: 777001, Page: 1})
	if err != nil || byDeal.Total != 1 || byDeal.Items[0].DealTicket != "777001" || byDeal.Items[0].OrderTicket != "888001" {
		t.Fatalf("MT5 lookup by deal ticket failed: %+v err=%v", byDeal, err)
	}
	byOrder, err := f.Accounts.OrderHistory(ctx, account.ID, accounts.OrderHistoryFilter{Ticket: 888001, Page: 1})
	if err != nil || byOrder.Total != 1 || byOrder.Items[0].DealTicket != "777001" || byOrder.Items[0].OrderTicket != "888001" {
		t.Fatalf("MT5 lookup by order ticket failed: %+v err=%v", byOrder, err)
	}
	miss, err := f.Accounts.OrderHistory(ctx, account.ID, accounts.OrderHistoryFilter{Ticket: 999999, Page: 1})
	if err != nil || miss.Total != 0 {
		t.Fatalf("expected 0 matches for unknown MT5 ticket, got %+v err=%v", miss, err)
	}
	_ = fmt.Sprintf("verified %d", byOrder.Total)
}

func TestPortfolioTrendEarlyWindowRespectsMinuteBoundaryUpperBound(t *testing.T) {
	from := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	now := from
	f := testutil.New(t, false)
	f.Accounts.Now = func() time.Time { return now }
	server, endpoint := f.Server(t, "Synthetic-Trend-Upper-Bound")
	account := f.Account(t, server, endpoint, 9711, "USD")
	// Seed 4 hours of 30-second snapshots (480 rows), then query only the first 10 minutes.
	seedTrendSamples(t, f, account, from, 480)
	if err := f.Store.Write(t.Context(), storage.Low, func(tx *gorm.DB) error {
		return tx.Model(&account).Update("included_at_ms", from.UnixMilli()).Error
	}); err != nil {
		t.Fatal(err)
	}
	now = from.Add(4 * time.Hour)
	// Exact minute boundary: [00:00:00, 00:10:00) -> 10 minute buckets.
	exact, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(from, from.Add(10*time.Minute), "USD"))
	if err != nil {
		t.Fatal(err)
	}
	if exact.ValidPoints != 10 {
		t.Fatalf("expected 10 valid minute points for exact 10m window, got %d", exact.ValidPoints)
	}
	// Sub-minute upper bound: [00:00:00, 00:10:31) -> includes 00:10:30 sample (11th bucket).
	partial, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(from, from.Add(10*time.Minute+31*time.Second), "USD"))
	if err != nil {
		t.Fatal(err)
	}
	if partial.ValidPoints != 11 {
		t.Fatalf("expected 11 valid minute points for 10m31s window, got %d", partial.ValidPoints)
	}
}
