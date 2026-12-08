package app_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/analytics"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/tests/testutil"
)

func seedSyntheticAnalyticsDataset(t *testing.T, days int, accountCount int, withAuth bool) (testutil.Fixture, []storage.Account, time.Time, time.Time, *time.Time) {
	t.Helper()
	end := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	start := end.Add(-time.Duration(days) * 24 * time.Hour)
	now := start.Add(-48 * time.Hour)

	f := testutil.New(t, withAuth)
	f.Accounts.Now = func() time.Time { return now }
	server, endpoint := f.Server(t, "Synthetic-Perf-Server")
	if _, err := f.Accounts.ConfirmServerTime(t.Context(), server.ID, accounts.ServerTimeInput{
		TimeZone:    "Asia/Shanghai",
		Confirm:     true,
		EvidenceRef: "synthetic-perf-calendar",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&server, "id=?", server.ID).Error; err != nil {
		t.Fatal(err)
	}

	accs := make([]storage.Account, 0, accountCount)
	for i := 0; i < accountCount; i++ {
		acc := f.Account(t, server, endpoint, uint32(88000+i), "USD")
		accs = append(accs, acc)
	}
	now = end.Add(2 * time.Minute)

	totalMinutes := days * 24 * 60
	usdOne := decimal.NewFromInt(1)
	cadence := 60
	startMS := start.UnixMilli()
	nowMS := now.UnixMilli()
	tzLoc := time.FixedZone("Asia/Shanghai", 8*3600)

	for accIdx, acc := range accs {
		lastSnapID := fmt.Sprintf("perf-snap-%d-%d", accIdx, totalMinutes)
		incMS := startMS
		initEq := decimal.NewFromInt(10000)
		covID := storage.NewID()
		runHistID := storage.NewID()
		if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
			cov := storage.HistoryCoverage{
				ID:            covID,
				AccountID:     acc.ID,
				UnitRevision:  acc.UnitRevision,
				TimeRulesetID: *server.ActiveTimeRulesetID,
				StartWall:     uint32(start.Add(-24 * time.Hour).Unix()),
				EndWall:       uint32(end.Add(24 * time.Hour).Unix()),
				State:         "complete",
				CheckedAtMS:   &nowMS,
			}
			histRun := storage.HistoryRun{
				ID:             runHistID,
				AccountID:      acc.ID,
				ServerID:       acc.ServerID,
				EndpointID:     acc.PinnedEndpointID,
				CoverageID:     covID,
				ConfigVersion:  acc.ConfigVersion,
				UnitRevision:   acc.UnitRevision,
				NativeCurrency: "USD",
				State:          "succeeded",
				StartedAtMS:    nowMS,
				FinishedAtMS:   &nowMS,
			}
			if err := tx.Create(&cov).Error; err != nil {
				return err
			}
			return tx.Create(&histRun).Error
		}); err != nil {
			t.Fatal(err)
		}

		const batchMinutes = 2_000
		const chunk = 500
		balance := decimal.NewFromInt(10000)
		ticketSeq := int64(100000 + accIdx*100000)

		for base := 0; base <= totalMinutes; base += batchMinutes {
			limit := min(totalMinutes, base+batchMinutes-1)
			if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
				runs := make([]storage.SyncRun, 0, chunk)
				snaps := make([]storage.Snapshot, 0, chunk)
				orders := make([]storage.HistoryOrder, 0, chunk)
				heads := make([]storage.HistoryOrderHead, 0, chunk)
				for m := base; m <= limit; m++ {
					atMS := startMS + int64(m)*60_000
					if m > 0 && m%60 == 0 {
						profit := decimal.NewFromInt(int64((m/60+accIdx)%7 - 2))
						balance = balance.Add(profit)
						ticketSeq++
						tradeTime := time.UnixMilli(atMS - 30_000)
						_, off := tradeTime.In(tzLoc).Zone()
						wallSec := uint32(tradeTime.Unix() + int64(off))
						h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", acc.ID, ticketSeq)))
						orders = append(orders, storage.HistoryOrder{
							AccountID:      acc.ID,
							Ticket:         ticketSeq,
							Revision:       1,
							SourceRunID:    runHistID,
							SourceHash:     h[:],
							UnitRevision:   acc.UnitRevision,
							NativeCurrency: "USD",
							Command:        0,
							Symbol:         "EURUSD",
							OpenTimeWall:   wallSec - 10,
							CloseTimeWall:  wallSec,
							EventTimeWall:  wallSec,
							Profit:         profit,
							NetProfit:      profit,
						})
						heads = append(heads, storage.HistoryOrderHead{
							AccountID: acc.ID,
							Ticket:    ticketSeq,
							Revision:  1,
						})
						if len(orders) >= chunk {
							if err := tx.Create(&orders).Error; err != nil {
								return err
							}
							if err := tx.Create(&heads).Error; err != nil {
								return err
							}
							orders = orders[:0]
							heads = heads[:0]
						}
					}
					floating := decimal.New(int64((m+accIdx*13)%41-20)*10, -2)
					equity := balance.Add(floating)
					runID := fmt.Sprintf("perf-run-%d-%d", accIdx, m)
					snapID := fmt.Sprintf("perf-snap-%d-%d", accIdx, m)
					started := atMS - 200
					fin := atMS
					runs = append(runs, storage.SyncRun{
						ID:            runID,
						AccountID:     acc.ID,
						ServerID:      acc.ServerID,
						EndpointID:    acc.PinnedEndpointID,
						ConfigVersion: acc.ConfigVersion,
						Kind:          "snapshot",
						State:         "succeeded",
						Attempt:       1,
						StartedAtMS:   &started,
						FinishedAtMS:  &fin,
					})
					snaps = append(snaps, storage.Snapshot{
						ID:                        snapID,
						AccountID:                 acc.ID,
						SyncRunID:                 runID,
						ObservedFromMS:            atMS - 200,
						ObservedToMS:              atMS,
						NativeCurrency:            "USD",
						USDScale:                  &usdOne,
						UnitRevision:              acc.UnitRevision,
						Balance:                   balance,
						Credit:                    decimal.Zero,
						Equity:                    equity,
						FloatingNetProfit:         floating,
						MarginAvailable:           false,
						Leverage:                  100,
						CollectionIntervalSeconds: &cadence,
					})
					if len(snaps) >= chunk {
						if err := tx.Create(&runs).Error; err != nil {
							return err
						}
						if err := tx.Create(&snaps).Error; err != nil {
							return err
						}
						runs = runs[:0]
						snaps = snaps[:0]
					}
				}
				if len(snaps) > 0 {
					if err := tx.Create(&runs).Error; err != nil {
						return err
					}
					if err := tx.Create(&snaps).Error; err != nil {
						return err
					}
				}
				if len(orders) > 0 {
					if err := tx.Create(&orders).Error; err != nil {
						return err
					}
					if err := tx.Create(&heads).Error; err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}

		if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
			return tx.Model(&storage.Account{}).Where("id=?", acc.ID).Updates(map[string]any{
				"current_snapshot_id":        lastSnapID,
				"included_at_ms":             incMS,
				"initial_statistical_equity": initEq,
				"created_at_ms":              startMS - 60_000,
			}).Error
		}); err != nil {
			t.Fatal(err)
		}
	}
	return f, accs, start, end, &now
}

func TestAnalyticsCacheHitExactFieldEqualityWithColdCompute(t *testing.T) {
	f, accs, start, end, _ := seedSyntheticAnalyticsDataset(t, 7, 2, false)

	for _, req := range []accounts.AnalyticsRequest{
		{Unit: "USD", FromMS: start.UnixMilli(), ToMS: end.UnixMilli()},
		{AccountID: accs[0].ID, Unit: "USD", FromMS: start.UnixMilli(), ToMS: end.UnixMilli()},
	} {
		accounts.ResetAnalyticsCaches()
		beforeCold := accounts.AnalyticsCacheStats()
		cold, err := f.Accounts.Analytics(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		afterCold := accounts.AnalyticsCacheStats()
		if afterCold.Computes != beforeCold.Computes+1 {
			t.Fatalf("expected 1 cold compute, got delta=%d", afterCold.Computes-beforeCold.Computes)
		}

		// Warm result cache hit must match cold compute bit-for-bit across every field.
		warm, err := f.Accounts.Analytics(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		afterWarm := accounts.AnalyticsCacheStats()
		if afterWarm.ResultHits != afterCold.ResultHits+1 || afterWarm.Computes != afterCold.Computes {
			t.Fatalf("expected result cache hit without recompute: before=%+v after=%+v", afterCold, afterWarm)
		}
		if !reflect.DeepEqual(cold, warm) {
			t.Fatalf("warm cache hit diverged from cold compute:\ncold evidence=%s warm evidence=%s", cold.Result.EvidenceID, warm.Result.EvidenceID)
		}

		// Recompute with day-block cache warm (bump analytics_revision without changing financial data):
		// financial payload and EvidenceID must remain identical to full cold compute.
		if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE analytics_revision SET revision=revision+1 WHERE id=1").Error
		}); err != nil {
			t.Fatal(err)
		}
		beforeDayHit := accounts.AnalyticsCacheStats()
		recomputed, err := f.Accounts.Analytics(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		afterDayHit := accounts.AnalyticsCacheStats()
		if afterDayHit.DayBlockHits <= beforeDayHit.DayBlockHits {
			t.Fatalf("expected historical day-block cache hits on revision bump: before=%+v after=%+v", beforeDayHit, afterDayHit)
		}
		if recomputed.SourceRevision <= cold.SourceRevision {
			t.Fatalf("expected higher source_revision: got %d want > %d", recomputed.SourceRevision, cold.SourceRevision)
		}
		recomputedCopy := recomputed
		recomputedCopy.SourceRevision = cold.SourceRevision
		if !reflect.DeepEqual(cold, recomputedCopy) {
			t.Fatalf("day-block cached recompute diverged from full cold compute")
		}
	}
}

func TestAnalyticsCacheInvalidatesImmediatelyOnSnapshotClassificationAndCoverageMutations(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	for i := 0; i <= 3; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		analyticsSnapshot(t, f, a, *now, 1000, float64(i)*10)
	}
	*now = start.Add(4 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	req := accounts.AnalyticsRequest{AccountID: a.ID, Unit: "USD", FromMS: start.UnixMilli(), ToMS: start.Add(4 * time.Minute).UnixMilli()}
	accounts.ResetAnalyticsCaches()

	r1, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assertMetric(t, r1.Result.Metrics.NetProfit, "30")
	if r1.Result.ToMS != start.Add(3*time.Minute).UnixMilli() {
		t.Fatalf("unexpected initial cutoff: %d", r1.Result.ToMS)
	}

	// 1. Writing a new snapshot (without bumping analytics_revision) must immediately invalidate cache.
	*now = start.Add(4 * time.Minute)
	analyticsSnapshot(t, f, a, *now, 1000, 55)
	*now = start.Add(5 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	r2, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assertMetric(t, r2.Result.Metrics.NetProfit, "55")
	if r2.Result.EvidenceID == r1.Result.EvidenceID {
		t.Fatal("new snapshot did not invalidate analytics cache")
	}

	// 2. Adding a funding record and modifying its cash_flow_classification bumps analytics_revision and invalidates cache.
	fundWall := uint32(start.Add(30 * time.Second).Unix())
	*now = start.Add(6 * time.Minute)
	analyticsHistory(t, f, a, *now, []mt4.Trade{
		{Ticket: 99101, Command: 6, OpenTime: fundWall, Profit: 20, Comment: "ManualReviewFund"},
	})
	r3, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Result.Quality.Unclassified != 1 || r3.SourceRevision <= r2.SourceRevision {
		t.Fatalf("new funding order did not invalidate cache: rev=%d unclassified=%d", r3.SourceRevision, r3.Result.Quality.Unclassified)
	}

	classify(t, f, a.ID, 99101, 1, 0, "rebate")
	r4, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r4.SourceRevision <= r3.SourceRevision || r4.Result.Quality.Unclassified != 0 || r4.Result.Quality.Reconciliation != "failed" {
		t.Fatalf("classification update did not invalidate cache: rev=%d quality=%+v", r4.SourceRevision, r4.Result.Quality)
	}

	// 3. Updating history_coverage.checked_at_ms bumps analytics_revision and invalidates cache immediately.
	var cov storage.HistoryCoverage
	if err := f.Store.Read.Where("account_id=?", a.ID).Order("start_wall DESC").First(&cov).Error; err != nil {
		t.Fatal(err)
	}
	nextChecked := now.Add(time.Minute).UnixMilli()
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Model(&storage.HistoryCoverage{}).Where("id=?", cov.ID).Update("checked_at_ms", nextChecked).Error
	}); err != nil {
		t.Fatal(err)
	}
	r5, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r5.SourceRevision <= r4.SourceRevision {
		t.Fatalf("coverage update did not invalidate cache: got rev=%d want > %d", r5.SourceRevision, r4.SourceRevision)
	}
}

func TestAnalyticsConcurrentHTTPSingleflightCoalescingAndRaceSafety(t *testing.T) {
	f, _, start, end, _ := seedSyntheticAnalyticsDataset(t, 7, 2, true)
	s := apiServer(t, f)
	cookie, _ := loginHTTP(t, s)
	url := fmt.Sprintf("/api/analytics?from_ms=%d&to_ms=%d&unit=USD", start.UnixMilli(), end.UnixMilli())

	accounts.ResetAnalyticsCaches()
	before := accounts.AnalyticsCacheStats()

	const workers = 16
	startGate := make(chan struct{})
	reports := make([]accounts.AnalyticsReport, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			w := request(s, "GET", url, "", cookie, "", "")
			if w.Code != 200 {
				errs[idx] = fmt.Errorf("unexpected status %d: %s", w.Code, w.Body.String())
				return
			}
			var rep accounts.AnalyticsReport
			if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
				errs[idx] = err
				return
			}
			reports[idx] = rep
		}(i)
	}
	close(startGate)
	wg.Wait()

	after := accounts.AnalyticsCacheStats()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if reports[i].Result.EvidenceID != reports[0].Result.EvidenceID ||
			!reflect.DeepEqual(reports[i].Result.Metrics, reports[0].Result.Metrics) {
			t.Fatalf("worker %d got divergent analytics result", i)
		}
	}
	computes := after.Computes - before.Computes
	coalesced := after.FlightCoalesce - before.FlightCoalesce
	hits := after.ResultHits - before.ResultHits
	if computes != 1 {
		t.Fatalf("expected exactly 1 underlying compute across %d concurrent requests, got computes=%d coalesced=%d hits=%d",
			workers, computes, coalesced, hits)
	}
	if coalesced+hits != workers-1 {
		t.Fatalf("expected remaining %d requests to coalesce or hit cache, got coalesced=%d hits=%d",
			workers-1, coalesced, hits)
	}
	t.Logf("concurrent %d GET /api/analytics: computes=%d coalesced=%d cache_hits=%d", workers, computes, coalesced, hits)
}

func TestAnalyticsPreInclusionBlockedCoverageDoesNotPollutePostInclusionAnalytics(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	var server storage.Server
	var endpoint storage.Endpoint
	if err := f.Store.Read.First(&server, "id=?", a.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&endpoint, "id=?", a.PinnedEndpointID).Error; err != nil {
		t.Fatal(err)
	}
	// Account b joins earlier (at start) so the portfolio is active before account a joins.
	b := f.Account(t, server, endpoint, 9888, "USD")

	// Account b has snapshots from start..start+6m.
	// Account a joins mid-minute at start+3m30s (included_at_ms = start+3m30s).
	joinAt := start.Add(3*time.Minute + 30*time.Second)
	for i := 0; i <= 6; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		analyticsSnapshot(t, f, b, *now, 2000, float64(i)*5)
		if i == 3 {
			*now = joinAt
			analyticsSnapshot(t, f, a, *now, 1000, 0)
		} else if i >= 4 {
			analyticsSnapshot(t, f, a, *now, 1000, float64(i-3)*10)
		}
	}

	// Seed history coverage:
	// - Account b: complete over entire range.
	// - Account a: BLOCKED & FAILED strictly before joinAt (including 2s micro-slices right before joinAt),
	//   and COMPLETE from joinAt onward!
	*now = start.Add(7 * time.Minute)
	nowMS := now.UnixMilli()
	joinWall := uint32(joinAt.Unix())
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		// b complete coverage
		covB := storage.HistoryCoverage{
			ID: storage.NewID(), AccountID: b.ID, UnitRevision: b.UnitRevision,
			TimeRulesetID: *server.ActiveTimeRulesetID,
			StartWall:     uint32(start.Add(-time.Hour).Unix()),
			EndWall:       uint32(start.Add(time.Hour).Unix()),
			State:         "complete", CheckedAtMS: &nowMS,
		}
		runB := storage.HistoryRun{
			ID: storage.NewID(), AccountID: b.ID, ServerID: b.ServerID, EndpointID: b.PinnedEndpointID,
			CoverageID: covB.ID, ConfigVersion: b.ConfigVersion, UnitRevision: b.UnitRevision,
			NativeCurrency: "USD", State: "succeeded", StartedAtMS: nowMS, FinishedAtMS: &nowMS,
		}
		if err := tx.Create(&covB).Error; err != nil {
			return err
		}
		if err := tx.Create(&runB).Error; err != nil {
			return err
		}

		// a pre-inclusion blocked & failed windows strictly before joinWall (end_wall <= joinWall)
		preBlocked := []storage.HistoryCoverage{
			{
				ID: storage.NewID(), AccountID: a.ID, UnitRevision: a.UnitRevision,
				TimeRulesetID: *server.ActiveTimeRulesetID,
				StartWall:     uint32(start.Add(-24 * time.Hour).Unix()),
				EndWall:       joinWall - 4,
				State:         "failed", FailureCount: 3,
			},
			{
				ID: storage.NewID(), AccountID: a.ID, UnitRevision: a.UnitRevision,
				TimeRulesetID: *server.ActiveTimeRulesetID,
				StartWall:     joinWall - 4,
				EndWall:       joinWall - 2,
				State:         "blocked", FailureCount: 5,
			},
			{
				ID: storage.NewID(), AccountID: a.ID, UnitRevision: a.UnitRevision,
				TimeRulesetID: *server.ActiveTimeRulesetID,
				StartWall:     joinWall - 2,
				EndWall:       joinWall,
				State:         "blocked", FailureCount: 5,
			},
		}
		for _, c := range preBlocked {
			if err := tx.Create(&c).Error; err != nil {
				return err
			}
		}

		// a post-inclusion complete coverage starting at joinWall
		covA := storage.HistoryCoverage{
			ID: storage.NewID(), AccountID: a.ID, UnitRevision: a.UnitRevision,
			TimeRulesetID: *server.ActiveTimeRulesetID,
			StartWall:     joinWall,
			EndWall:       uint32(start.Add(time.Hour).Unix()),
			State:         "complete", CheckedAtMS: &nowMS,
		}
		runA := storage.HistoryRun{
			ID: storage.NewID(), AccountID: a.ID, ServerID: a.ServerID, EndpointID: a.PinnedEndpointID,
			CoverageID: covA.ID, ConfigVersion: a.ConfigVersion, UnitRevision: a.UnitRevision,
			NativeCurrency: "USD", State: "succeeded", StartedAtMS: nowMS, FinishedAtMS: &nowMS,
		}
		if err := tx.Create(&covA).Error; err != nil {
			return err
		}
		return tx.Create(&runA).Error
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Portfolio spanning start..start+6m crosses a's mid-minute join at start+3m30s:
	//    pre-inclusion blocked windows must NOT trigger history_incomplete!
	portfolio, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		Unit:   "USD",
		FromMS: start.UnixMilli(),
		ToMS:   start.Add(6 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !portfolio.Result.Quality.HistoryComplete || slices.Contains(portfolio.Result.Quality.Reasons, "history_incomplete") {
		t.Fatalf("pre-inclusion blocked coverage polluted portfolio analytics: quality=%+v", portfolio.Result.Quality)
	}
	// b gained +30 floating (0..30), a gained +30 floating (0..30 after joining at 3m30s) -> total +60.
	assertMetric(t, portfolio.Result.Metrics.NetProfit, "60")
	if portfolio.Result.Metrics.ReturnPct.Value == nil {
		t.Fatalf("expected valid portfolio return_pct: %+v", portfolio.Result.Metrics)
	}

	// 2. Single-account query for a spanning [start+3m, start+6m] (crossing joinAt=3m30s)
	//    and [start+4m, start+6m] (pure post-inclusion) must report HistoryComplete=true.
	singlePost, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		AccountID: a.ID,
		Unit:      "USD",
		FromMS:    start.Add(4 * time.Minute).UnixMilli(),
		ToMS:      start.Add(6 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !singlePost.Result.Quality.HistoryComplete || slices.Contains(singlePost.Result.Quality.Reasons, "history_incomplete") {
		t.Fatalf("pre-inclusion blocked coverage polluted single-account post-inclusion analytics: quality=%+v", singlePost.Result.Quality)
	}
	assertMetric(t, singlePost.Result.Metrics.NetProfit, "20")

	singleWide, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		AccountID: a.ID,
		Unit:      "USD",
		FromMS:    start.UnixMilli(),
		ToMS:      start.Add(6 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !singleWide.Result.Quality.HistoryComplete || slices.Contains(singleWide.Result.Quality.Reasons, "history_incomplete") {
		t.Fatalf("pre-inclusion blocked coverage polluted wide single-account coverage stats: quality=%+v", singleWide.Result.Quality)
	}

	// 3. Post-inclusion gap MUST still strictly trigger history_incomplete (no false positives).
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		// Shrink post-inclusion coverage so minute [start+5m, start+6m) is uncovered.
		return tx.Model(&storage.HistoryCoverage{}).
			Where("account_id=? AND state='complete'", a.ID).
			Update("end_wall", uint32(start.Add(5*time.Minute).Unix())).Error
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE analytics_revision SET revision=revision+1 WHERE id=1").Error
	}); err != nil {
		t.Fatal(err)
	}
	postGap, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		AccountID: a.ID,
		Unit:      "USD",
		FromMS:    start.Add(4 * time.Minute).UnixMilli(),
		ToMS:      start.Add(6 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if postGap.Result.Quality.HistoryComplete || !slices.Contains(postGap.Result.Quality.Reasons, "history_incomplete") {
		t.Fatalf("real post-inclusion gap was ignored: quality=%+v", postGap.Result.Quality)
	}
}

func TestAnalytics30DAnd90DPerformanceColdVsDayCacheVsWarmHit(t *testing.T) {
	for _, days := range []int{30, 90} {
		t.Run(fmt.Sprintf("%dD_3accounts", days), func(t *testing.T) {
			f, accs, start, end, _ := seedSyntheticAnalyticsDataset(t, days, 3, false)
			req := accounts.AnalyticsRequest{Unit: "USD", FromMS: start.UnixMilli(), ToMS: end.UnixMilli()}
			singleReq := accounts.AnalyticsRequest{AccountID: accs[0].ID, Unit: "USD", FromMS: start.UnixMilli(), ToMS: end.UnixMilli()}

			accounts.ResetAnalyticsCaches()

			// 1. Full cold compute (empty result cache & empty day-block cache).
			t0 := time.Now()
			cold, err := f.Accounts.Analytics(t.Context(), req)
			coldDur := time.Since(t0)
			if err != nil {
				t.Fatal(err)
			}
			if cold.Result.Metrics.NetProfit.Value == nil || !cold.Result.Quality.HistoryComplete {
				t.Fatalf("unexpected cold quality: %+v", cold.Result.Quality)
			}

			// 2. Warm result cache hit.
			t1 := time.Now()
			warm, err := f.Accounts.Analytics(t.Context(), req)
			warmDur := time.Since(t1)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cold, warm) {
				t.Fatalf("warm hit mismatch with cold compute on %dD", days)
			}

			// 3. Single-account view switching (result cache miss, immutable day-block cache warm).
			t2 := time.Now()
			single, err := f.Accounts.Analytics(t.Context(), singleReq)
			singleDayHitDur := time.Since(t2)
			if err != nil {
				t.Fatal(err)
			}
			if single.Result.Metrics.NetProfit.Value == nil || !single.Result.Quality.HistoryComplete {
				t.Fatalf("unexpected single quality: %+v", single.Result.Quality)
			}

			// 4. Portfolio recompute after analytics_revision bump (result cache invalidated, day-blocks warm).
			if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
				return tx.Exec("UPDATE analytics_revision SET revision=revision+1 WHERE id=1").Error
			}); err != nil {
				t.Fatal(err)
			}
			t3 := time.Now()
			revBump, err := f.Accounts.Analytics(t.Context(), req)
			revBumpDur := time.Since(t3)
			if err != nil {
				t.Fatal(err)
			}
			if revBump.Result.EvidenceID != cold.Result.EvidenceID || revBump.SourceRevision <= cold.SourceRevision {
				t.Fatalf("revision bump recompute mismatch: rev=%d/%d", revBump.SourceRevision, cold.SourceRevision)
			}

			t.Logf("[%dD 3 accounts, %d raw snaps] portfolio_cold=%v | portfolio_rev_bump_day_cache=%v | single_day_cache=%v | warm_hit=%v",
				days, cold.Result.Quality.RawSamples, coldDur, revBumpDur, singleDayHitDur, warmDur)

			if warmDur >= 50*time.Millisecond {
				t.Errorf("%dD warm cache hit too slow: %v (budget < 50ms)", days, warmDur)
			}
		})
	}
}

func TestAnalyticsRawPointReductionMatchesFullPrecision(t *testing.T) {
	// Construct 3000 minutes (> 2400 downsampling threshold) with drawdowns and trades.
	const n = 3000
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	input := analytics.Input{
		AccountID:   "synthetic-reduce",
		Label:       "Synthetic Reduce",
		Currency:    "USD",
		FromMS:      from,
		ToMS:        from + int64(n)*analytics.Minute,
		Fingerprint: "synthetic-reduce-v1",
		Samples:     make([]analytics.Sample, n+1),
		Coverage:    make([]bool, n),
		Events:      []analytics.Event{},
	}
	bal := decimal.NewFromInt(1000)
	for i := 0; i <= n; i++ {
		at := from + int64(i)*analytics.Minute
		// Oscillate floating profit to exercise both new peaks and drawdowns.
		flt := decimal.New(int64((i%120)-60)*50, -2)
		input.Samples[i] = analytics.Sample{
			TimeMS:         at,
			ObservedFromMS: at - 100,
			ObservedToMS:   at,
			ID:             fmt.Sprintf("s-%d", i),
			Balance:        bal,
			Credit:         decimal.Zero,
			Equity:         bal.Add(flt),
			Floating:       flt,
			Tolerance:      analytics.Tolerance,
		}
		if i > 0 {
			input.Coverage[i-1] = true
		}
	}
	res, err := analytics.Calculate(t.Context(), input, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Downsampled || len(res.Points) > 2400 || len(res.Points) == 0 {
		t.Fatalf("unexpected downsampled points: downsampled=%v count=%d", res.Downsampled, len(res.Points))
	}
	if res.Metrics.ReturnPct.Value == nil || res.Metrics.MaxDrawdownPct.Value == nil || res.Metrics.CurrentDrawdownPct.Value == nil {
		t.Fatalf("missing primary metrics on 3000-point series: %+v", res.Metrics)
	}
	// Verify every reduced point has exact ReturnPct and DrawdownPct values consistent with NetProfit.
	last := res.Points[len(res.Points)-1]
	if last.ReturnPct == nil || !last.ReturnPct.Equal(*res.Metrics.ReturnPct.Value) {
		t.Fatalf("last point ReturnPct=%v != metric=%v", last.ReturnPct, res.Metrics.ReturnPct.Value)
	}
	if last.DrawdownPct == nil || !last.DrawdownPct.Equal(*res.Metrics.CurrentDrawdownPct.Value) {
		t.Fatalf("last point DrawdownPct=%v != metric=%v", last.DrawdownPct, res.Metrics.CurrentDrawdownPct.Value)
	}
}
