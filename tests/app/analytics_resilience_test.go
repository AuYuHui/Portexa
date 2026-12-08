package app_test

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/analytics"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
)

func analyticsSnapshotFull(t *testing.T, f struct {
	Accounts *accounts.Service
}, a storage.Account, at time.Time, balance, credit, floating float64) {
	t.Helper()
	if err := f.Accounts.RequestSync(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	job, err := f.Accounts.Claim(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	result := mt4.Result{
		SessionConfirmed: true,
		AccountRead:      true,
		Account: mt4.Account{
			Currency: *a.Currency,
			Balance:  balance,
			Credit:   credit,
			Equity:   balance + credit + floating,
		},
	}
	if floating != 0 {
		result.Trades = []mt4.Trade{{Ticket: 200000 + int32(a.Login), Command: 0, Symbol: "EURUSD", VolumeHundredths: 10, Profit: floating}}
	}
	sample, positions, err := syncer.Convert(job, result, at.UnixMilli()-250, at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), job, sample, positions, at.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func TestAnalyticsRemovedAccountSmoothExitWithCreditAndFloating(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	var server storage.Server
	var endpoint storage.Endpoint
	if err := f.Store.Read.First(&server, "id=?", a.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&endpoint, "id=?", a.PinnedEndpointID).Error; err != nil {
		t.Fatal(err)
	}
	b := f.Account(t, server, endpoint, 9871, "USC")
	svc := struct{ Accounts *accounts.Service }{Accounts: f.Accounts}

	// Minute 0..2: both a (USD, with credit+floating) and b (USC) are active.
	// Minute 1: a closes a +25 USD trade; b gains +1000 USC (+10 USD) floating.
	*now = start
	analyticsSnapshotFull(t, svc, a, *now, 1000, 100, 20)
	analyticsSnapshotFull(t, svc, b, *now, 200000, 0, 0)

	*now = start.Add(time.Minute)
	analyticsSnapshotFull(t, svc, a, *now, 1025, 100, 15)
	analyticsSnapshotFull(t, svc, b, *now, 200000, 0, 1000)

	*now = start.Add(2 * time.Minute)
	analyticsSnapshotFull(t, svc, a, *now, 1025, 100, 30)
	analyticsSnapshotFull(t, svc, b, *now, 200000, 0, 2000)

	// History for a covers through minute 3 so minute [2, 3) is complete.
	*now = start.Add(3 * time.Minute)
	analyticsHistory(t, f, a, *now, []mt4.Trade{
		{Ticket: 91001, Command: 0, Symbol: "EURUSD", OpenTime: uint32(start.Unix()), CloseTime: uint32(start.Add(30 * time.Second).Unix()), Profit: 25},
	})

	// Delete a at start + 2m30s (non-minute boundary).
	*now = start.Add(2*time.Minute + 30*time.Second)
	if err := f.Accounts.DeleteAccount(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}

	// Minute 3..4: only b remains active.
	*now = start.Add(3 * time.Minute)
	analyticsSnapshotFull(t, svc, b, *now, 200000, 0, 3000)
	*now = start.Add(4 * time.Minute)
	analyticsSnapshotFull(t, svc, b, *now, 200000, 0, 4000)

	*now = start.Add(5 * time.Minute)
	analyticsHistory(t, f, b, *now, nil)

	report, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		Unit:   "USD",
		FromMS: start.UnixMilli(),
		ToMS:   start.Add(4 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res := report.Result
	if res.Quality.Reconciliation != "passed" || slices.Contains(res.Quality.Reasons, "membership_unresolved") {
		t.Fatalf("removed account did not exit cleanly: quality=%+v", res.Quality)
	}
	// a gained: +25 realized + (30 - 20) floating = +35; b gained: +40 floating; total net profit = 75.
	assertMetric(t, res.Metrics.Realized, "25")
	assertMetric(t, res.Metrics.FloatingChange, "50")
	assertMetric(t, res.Metrics.NetProfit, "75")
	// CapitalNet reflects a's exit equity excluding credit: -(1025 + 30) = -1055.
	assertMetric(t, res.Metrics.CapitalNet, "-1055")
	if res.Metrics.ReturnPct.Value == nil || res.Metrics.MaxDrawdownPct.Value == nil {
		t.Fatalf("expected continuous return and drawdown across account exit: %+v", res.Metrics)
	}
	if !res.Metrics.MaxDrawdownPct.Value.IsZero() {
		t.Fatalf("account exit created false drawdown: %s", res.Metrics.MaxDrawdownPct.Value)
	}
}

func TestAnalyticsRemovedAccountExactMinuteBoundaryAndUnresolvedFallback(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	var server storage.Server
	var endpoint storage.Endpoint
	if err := f.Store.Read.First(&server, "id=?", a.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Read.First(&endpoint, "id=?", a.PinnedEndpointID).Error; err != nil {
		t.Fatal(err)
	}
	b := f.Account(t, server, endpoint, 9872, "USD")

	for i := 0; i <= 2; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		if i < 2 {
			analyticsSnapshot(t, f, a, *now, 1000, float64(i)*5)
		}
		analyticsSnapshot(t, f, b, *now, 2000, float64(i)*10)
	}
	*now = start.Add(3 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)
	analyticsHistory(t, f, b, *now, nil)

	// Delete a on exact minute boundary start + 2m.
	*now = start.Add(2 * time.Minute)
	if err := f.Accounts.DeleteAccount(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	*now = start.Add(3 * time.Minute)

	report, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		Unit:   "USD",
		FromMS: start.UnixMilli(),
		ToMS:   start.Add(2 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// a gained +5 floating before exiting at T2, b gained +20 floating -> total +25.
	assertMetric(t, report.Result.Metrics.NetProfit, "25")
	assertMetric(t, report.Result.Metrics.FloatingChange, "25")
	if report.Result.Metrics.ReturnPct.Value == nil || report.Result.Quality.Reconciliation != "passed" {
		t.Fatalf("exact minute removal failed reconciliation: %+v", report.Result.Quality)
	}

	// Corrupt a's exit snapshot unit_revision so no valid exit snapshot matches -> must fall back to membership_unresolved.
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		if err := tx.Model(&storage.Snapshot{}).Where("account_id=?", a.ID).Update("unit_revision", a.UnitRevision+10).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE analytics_revision SET revision=revision+1 WHERE id=1").Error
	}); err != nil {
		t.Fatal(err)
	}
	fallback, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		Unit:   "USD",
		FromMS: start.UnixMilli(),
		ToMS:   start.Add(2 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if fallback.Result.Metrics.NetProfit.Value != nil || !slices.Contains(fallback.Result.Quality.Reasons, "membership_unresolved") {
		t.Fatalf("missing valid exit snapshot should fall back to membership_unresolved: %+v", fallback.Result.Quality)
	}
}

func TestAnalyticsLeadingNoMembersAlignsStartAndPreservesStrictMissingStart(t *testing.T) {
	for _, exactMinute := range []bool{false, true} {
		name := "non_minute_join"
		if exactMinute {
			name = "exact_minute_join"
		}
		t.Run(name, func(t *testing.T) {
			f, a, now, start := analyticsFixture(t)
			joinBase := start.Add(10 * time.Minute)
			firstSnapAt := joinBase.Add(20 * time.Second)
			if exactMinute {
				firstSnapAt = joinBase
			}
			*now = firstSnapAt
			analyticsSnapshot(t, f, a, *now, 1000, 0)
			for i := 1; i <= 3; i++ {
				*now = joinBase.Add(time.Duration(i) * time.Minute)
				analyticsSnapshot(t, f, a, *now, 1000, float64(i)*10)
			}
			*now = joinBase.Add(4 * time.Minute)
			analyticsHistory(t, f, a, *now, nil)

			// Request starts 10 minutes before account existed (leading no_members).
			report, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
				Unit:   "USD",
				FromMS: start.UnixMilli(),
				ToMS:   joinBase.Add(3 * time.Minute).UnixMilli(),
			})
			if err != nil {
				t.Fatal(err)
			}
			res := report.Result
			if !res.Quality.AlignedStart || res.Quality.EffectiveFromMS <= start.UnixMilli() || res.Quality.ObservedFromMS == 0 || res.Quality.ObservedToMS == 0 {
				t.Fatalf("expected aligned start metadata: %+v", res.Quality)
			}
			if res.Quality.Reconciliation != "passed" || !res.Quality.HistoryComplete {
				t.Fatalf("expected clean reconciliation after skipping leading no_members: %+v", res.Quality)
			}
			if exactMinute {
				assertMetric(t, res.Metrics.NetProfit, "30")
				assertMetric(t, res.Metrics.FloatingChange, "30")
				assertMetric(t, res.Metrics.ReturnPct, "3")
			} else {
				// First member minute is joinBase+1m (floating=10) to joinBase+3m (floating=30) -> +20.
				assertMetric(t, res.Metrics.NetProfit, "20")
				assertMetric(t, res.Metrics.FloatingChange, "20")
			}
			if res.Metrics.ReturnPct.Value == nil || res.Metrics.MaxDrawdownPct.Value == nil {
				t.Fatalf("expected valid path metrics after leading no_members skip: %+v", res.Metrics)
			}
		})
	}

	t.Run("real missing start sample still rejected", func(t *testing.T) {
		input := performanceInput("1000", "1010", "1020")
		input.Samples[0].Reason = "missing_samples"
		res := calculatePerformance(t, input)
		if res.Metrics.NetProfit.Value != nil || res.Metrics.FloatingChange.Value != nil {
			t.Fatalf("real missing start sample must not be skipped: %+v", res.Metrics)
		}
		if !slices.Contains(res.Metrics.NetProfit.Reasons, "missing_start") || res.Quality.AlignedStart {
			t.Fatalf("unexpected reasons or aligned_start: %+v", res.Quality)
		}
	})
}

func TestAnalyticsLocalHistoryGapIsolatesSegmentsAndPopulatesVerifiedSummary(t *testing.T) {
	// 6 points (5 intervals): interval 2 (index 2->3) lacks history coverage.
	// Segment 1 (0->2): +20 trade +10 floating = +30 net.
	// Gap (2->3): history_incomplete.
	// Segment 2 (3->5): +40 trade +10 floating = +50 net.
	input := performanceInput("1000", "1020", "1030", "1030", "1070", "1080")
	balances := []int64{1000, 1020, 1020, 1020, 1060, 1060}
	for i := range input.Samples {
		input.Samples[i].Balance = decimal.NewFromInt(balances[i])
		input.Samples[i].Floating = input.Samples[i].Equity.Sub(input.Samples[i].Balance)
	}
	input.Events = []analytics.Event{
		{TimeMS: input.FromMS + 30_000, Kind: "trade", Amount: decimal.NewFromInt(20)},
		{TimeMS: input.FromMS + 3*analytics.Minute + 30_000, Kind: "trade", Amount: decimal.NewFromInt(40)},
	}
	input.Coverage[2] = false

	res := calculatePerformance(t, input)

	// Strict range-wide metrics must remain unavailable when any minute lacks history.
	if res.Quality.HistoryComplete {
		t.Fatal("expected HistoryComplete=false")
	}
	if !slices.Contains(res.Quality.Reasons, "history_incomplete") {
		t.Fatalf("expected history_incomplete in quality reasons: %v", res.Quality.Reasons)
	}
	if res.Metrics.NetProfit.Value != nil || res.Metrics.Realized.Value != nil || res.Metrics.ReturnPct.Value != nil {
		t.Fatalf("strict metrics must not claim full-range completeness: %+v", res.Metrics)
	}
	if res.Quality.CoveredIntervals != 4 || res.Quality.ExpectedIntervals != 5 || res.Quality.ValidIntervals != 4 {
		t.Fatalf("unexpected interval counts: %+v", res.Quality)
	}

	// Curve points must render both verified segments and break cleanly at the gap.
	if len(res.Points) != 6 {
		t.Fatalf("expected 6 points, got %d", len(res.Points))
	}
	if res.Points[0].NetProfit == nil || !res.Points[0].NetProfit.IsZero() ||
		res.Points[1].NetProfit == nil || !res.Points[1].NetProfit.Equal(decimal.NewFromInt(20)) ||
		res.Points[2].NetProfit == nil || !res.Points[2].NetProfit.Equal(decimal.NewFromInt(30)) {
		t.Fatalf("segment 1 curve missing or wrong: %+v", res.Points[:3])
	}
	if res.Points[3].Reason != "history_incomplete" || res.Points[3].Segment == res.Points[2].Segment {
		t.Fatalf("gap point did not isolate history_incomplete into new segment: p2=%+v p3=%+v", res.Points[2], res.Points[3])
	}
	if res.Points[4].NetProfit == nil || !res.Points[4].NetProfit.Equal(decimal.NewFromInt(40)) ||
		res.Points[5].NetProfit == nil || !res.Points[5].NetProfit.Equal(decimal.NewFromInt(50)) {
		t.Fatalf("segment 2 curve missing or wrong: %+v", res.Points[3:])
	}

	// VerifiedSummary aggregates strictly over reconciled covered intervals.
	if res.VerifiedSummary == nil {
		t.Fatal("expected non-nil VerifiedSummary")
	}
	vs := res.VerifiedSummary
	if vs.Intervals != 4 || vs.ExpectedIntervals != 5 || vs.Segments != 2 {
		t.Fatalf("unexpected verified summary coverage: %+v", vs)
	}
	if vs.NetProfit == nil || !vs.NetProfit.Equal(decimal.NewFromInt(80)) {
		t.Fatalf("verified NetProfit = %v, want 80", vs.NetProfit)
	}
	if vs.Realized == nil || !vs.Realized.Equal(decimal.NewFromInt(60)) {
		t.Fatalf("verified Realized = %v, want 60", vs.Realized)
	}
	if vs.FloatingChange == nil || !vs.FloatingChange.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("verified FloatingChange = %v, want 20", vs.FloatingChange)
	}
	if vs.ReturnPct == nil || vs.MaxDrawdownPct == nil {
		t.Fatalf("expected verified return and drawdown: %+v", vs)
	}
}

func TestAnalyticsDynamicMaxAgeFollowsCollectionInterval(t *testing.T) {
	if analytics.EffectiveMaxAgeMS(nil) != 90_000 {
		t.Fatalf("nil interval should default to 90s")
	}
	s60, s120, s300 := 60, 120, 300
	if analytics.EffectiveMaxAgeMS(&s60) != 150_000 || analytics.EffectiveMaxAgeMS(&s120) != 210_000 || analytics.EffectiveMaxAgeMS(&s300) != 390_000 {
		t.Fatalf("unexpected EffectiveMaxAgeMS values")
	}

	f, a, now, start := analyticsFixture(t)
	// Configure 60s collection interval (maxAge = 150s).
	if _, err := f.Accounts.UpdateCollectionSettings(t.Context(), accounts.CollectionInput{SnapshotIntervalSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	// Snapshots at T0 and T0+2m (120s gap): under 60s cadence (150s window), T0+1m uses T0 (60s old) and T0+2m uses T0+2m.
	// Also test T0+0s and T0+115s: T0+1m is 60s old, T0+2m is 120s old if T0+125s hasn't arrived yet!
	*now = start
	analyticsSnapshot(t, f, a, *now, 1000, 0)
	*now = start.Add(2*time.Minute + 5*time.Second)
	analyticsSnapshot(t, f, a, *now, 1000, 10)
	*now = start.Add(3 * time.Minute)
	analyticsSnapshot(t, f, a, *now, 1000, 20)
	*now = start.Add(4 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	report, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		AccountID: a.ID,
		Unit:      "USD",
		FromMS:    start.UnixMilli(),
		ToMS:      start.Add(3 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// At T0+2m, previous snapshot T0 is 120s old <= 150s (60s + 90s), so no false gap!
	assertMetric(t, report.Result.Metrics.NetProfit, "20")
	assertMetric(t, report.Result.Metrics.ReturnPct, "2")
	if report.Result.Quality.ValidPoints != 4 {
		t.Fatalf("60s cadence jitter (120s) caused false gap: %+v", report.Result.Quality)
	}

	// Now test 300s cadence (maxAge = 390s) with snapshots 5 minutes apart.
	f2, a2, now2, start2 := analyticsFixture(t)
	if _, err := f2.Accounts.UpdateCollectionSettings(t.Context(), accounts.CollectionInput{SnapshotIntervalSeconds: 300}); err != nil {
		t.Fatal(err)
	}
	*now2 = start2
	analyticsSnapshot(t, f2, a2, *now2, 1000, 0)
	*now2 = start2.Add(5 * time.Minute)
	analyticsSnapshot(t, f2, a2, *now2, 1000, 25)
	*now2 = start2.Add(6 * time.Minute)
	analyticsHistory(t, f2, a2, *now2, nil)

	report2, err := f2.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		AccountID: a2.ID,
		Unit:      "USD",
		FromMS:    start2.UnixMilli(),
		ToMS:      start2.Add(5 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertMetric(t, report2.Result.Metrics.NetProfit, "25")
	assertMetric(t, report2.Result.Metrics.ReturnPct, "2.5")
	if report2.Result.Quality.ValidPoints != 6 {
		t.Fatalf("300s cadence caused false gaps: %+v", report2.Result.Quality)
	}
}

func TestAnalyticsOnlyAccountRemovedAlignsTrailingNoMembers(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	for i := 0; i <= 2; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		analyticsSnapshot(t, f, a, *now, 1000, float64(i)*15)
	}
	*now = start.Add(3 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	*now = start.Add(2*time.Minute + 30*time.Second)
	if err := f.Accounts.DeleteAccount(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	*now = start.Add(6 * time.Minute)

	report, err := f.Accounts.Analytics(t.Context(), accounts.AnalyticsRequest{
		Unit:   "USD",
		FromMS: start.UnixMilli(),
		ToMS:   start.Add(5 * time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res := report.Result
	assertMetric(t, res.Metrics.NetProfit, "30")
	assertMetric(t, res.Metrics.FloatingChange, "30")
	assertMetric(t, res.Metrics.ReturnPct, "3")
	if res.Quality.EffectiveFromMS != start.UnixMilli() || res.Quality.EffectiveToMS != start.Add(2*time.Minute).UnixMilli() {
		t.Fatalf("unexpected effective bounds for trailing no_members: %+v", res.Quality)
	}
}
