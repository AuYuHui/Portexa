package app_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"portexa/internal/accounts"
	"portexa/internal/analytics"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/tests/testutil"
)

func TestAnalyticsConcurrentBackgroundWritesNeverFalse409(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	for i := 0; i <= 5; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		analyticsSnapshot(t, f, a, *now, 1000, float64(i)*10)
	}
	*now = start.Add(6 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	var cov storage.HistoryCoverage
	if err := f.Store.Read.Where("account_id=?", a.ID).Order("start_wall DESC").First(&cov).Error; err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var bgWrites atomic.Int64
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		tick := int64(1)
		for {
			select {
			case <-stop:
				return
			default:
				checkedAt := now.UnixMilli() + tick
				tick++
				_ = f.Store.Write(context.Background(), storage.Low, func(tx *gorm.DB) error {
					return tx.Model(&storage.HistoryCoverage{}).Where("id=?", cov.ID).Update("checked_at_ms", checkedAt).Error
				})
				bgWrites.Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()

	req := accounts.AnalyticsRequest{AccountID: a.ID, Unit: "USD", FromMS: start.UnixMilli(), ToMS: start.Add(5 * time.Minute).UnixMilli()}
	var readerWG sync.WaitGroup
	errs := make(chan error, 12)
	for g := 0; g < 3; g++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for i := 0; i < 4; i++ {
				report, err := f.Accounts.Analytics(t.Context(), req)
				if err != nil {
					errs <- err
					return
				}
				if report.Result.Metrics.NetProfit.Value == nil || !report.Result.Metrics.NetProfit.Value.Equal(decimal.NewFromInt(50)) {
					errs <- errors.New("unexpected net profit under concurrent writes")
					return
				}
				if report.Result.Metrics.ReturnPct.Value == nil || !report.Result.Metrics.ReturnPct.Value.Equal(decimal.NewFromInt(5)) {
					errs <- errors.New("unexpected return pct under concurrent writes")
					return
				}
			}
		}()
	}
	readerWG.Wait()
	close(stop)
	writerWG.Wait()
	close(errs)

	for err := range errs {
		if errors.Is(err, accounts.ErrAnalyticsChanged) {
			t.Fatalf("unexpected 409 ErrAnalyticsChanged under concurrent background writes: %v", err)
		}
		t.Fatalf("Analytics failed under concurrent writes: %v", err)
	}
	if bgWrites.Load() == 0 {
		t.Fatal("background writer did not run")
	}
}

func TestAnalyticsCacheHitRefreshesMetadataAndInvalidatesOnChange(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	for i := 0; i <= 3; i++ {
		*now = start.Add(time.Duration(i) * time.Minute)
		analyticsSnapshot(t, f, a, *now, 1000, float64(i)*10)
	}
	*now = start.Add(4 * time.Minute)
	analyticsHistory(t, f, a, *now, nil)

	req := accounts.AnalyticsRequest{AccountID: a.ID, Unit: "USD", FromMS: start.UnixMilli(), ToMS: start.Add(3 * time.Minute).UnixMilli()}
	first, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assertMetric(t, first.Result.Metrics.NetProfit, "30")

	// Same minute-aligned window and revision: cache hit should refresh GeneratedAtMS and RequestedFromMS.
	*now = start.Add(4*time.Minute + 20*time.Second)
	req2 := accounts.AnalyticsRequest{AccountID: a.ID, Unit: "USD", FromMS: start.UnixMilli() - 500, ToMS: start.Add(3 * time.Minute).UnixMilli()}
	second, err := f.Accounts.Analytics(t.Context(), req2)
	if err != nil {
		t.Fatal(err)
	}
	if second.Result.EvidenceID != first.Result.EvidenceID || second.GeneratedAtMS != now.UnixMilli() || second.RequestedFromMS != req2.FromMS {
		t.Fatalf("cache hit metadata mismatch: first=%+v second=%+v", first.GeneratedAtMS, second.GeneratedAtMS)
	}

	// Advancing clock far enough must mark Stale even on cache hit.
	*now = start.Add(25 * time.Minute)
	staleView, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !staleView.Stale {
		t.Fatal("cached report failed to refresh Stale flag")
	}

	// Updating account label bumps analytics_revision and invalidates cache.
	newLabel := "更新后合成账户"
	if err := f.Accounts.UpdateAccount(t.Context(), a.ID, accounts.AccountPatch{Label: &newLabel}); err != nil {
		t.Fatal(err)
	}
	third, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if third.Result.Label != newLabel || third.SourceRevision <= first.SourceRevision {
		t.Fatalf("cache did not invalidate on revision bump: label=%q rev=%d", third.Result.Label, third.SourceRevision)
	}
}

func TestAnalyticsCalendarMatchesDirectPerDayCalculationBitForBit(t *testing.T) {
	// Span 3 Beijing days with trades, deposits, withdrawals, fees, rebates,
	// unclassified items, interior gaps, rest-carried points, boundary events,
	// scoped reasons and per-day unresolved times.
	from := time.Date(2026, 11, 1, 15, 50, 0, 0, time.UTC).UnixMilli() // 2026-11-01 23:50 Beijing
	totalMinutes := 2*24*60 + 20                                       // crosses 2 Beijing midnights (3 calendar days)
	to := from + int64(totalMinutes)*analytics.Minute

	input := analytics.Input{
		AccountID:            "synthetic-cal",
		Label:                "Synthetic Calendar",
		Currency:             "USD",
		FromMS:               from,
		ToMS:                 to,
		Fingerprint:          "synthetic-cal-v1",
		Samples:              make([]analytics.Sample, totalMinutes+1),
		Coverage:             make([]bool, totalMinutes),
		Events:               []analytics.Event{},
		UnresolvedTimesByDay: map[string]int{"2026-11-03": 1},
		ScopedReasons: []analytics.ScopedReason{
			{FromMS: from + 25*60*analytics.Minute, ToMS: from + 25*60*analytics.Minute + 1, Reason: "membership_unresolved", Capital: true},
		},
	}

	balance := decimal.NewFromInt(1000)
	floating := decimal.Zero
	for i := 0; i <= totalMinutes; i++ {
		at := from + int64(i)*analytics.Minute
		switch i {
		case 3:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 30_000, AccountID: "synthetic-cal", Ticket: 1, Kind: "trade", Amount: decimal.NewFromInt(25)})
			balance = balance.Add(decimal.NewFromInt(25))
		case 5:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 20_000, AccountID: "synthetic-cal", Ticket: 2, Kind: "deposit", Amount: decimal.NewFromInt(500)})
			balance = balance.Add(decimal.NewFromInt(500))
		case 15:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 15_000, AccountID: "synthetic-cal", Ticket: 3, Kind: "fee", Amount: decimal.NewFromInt(-5)})
			balance = balance.Add(decimal.NewFromInt(-5))
		case 20:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 10_000, AccountID: "synthetic-cal", Ticket: 4, Kind: "rebate", Amount: decimal.NewFromInt(12)})
			balance = balance.Add(decimal.NewFromInt(12))
		case 40:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 25_000, AccountID: "synthetic-cal", Ticket: 5, Kind: "withdrawal", Amount: decimal.NewFromInt(-200)})
			balance = balance.Add(decimal.NewFromInt(-200))
		case 1455:
			input.Events = append(input.Events, analytics.Event{TimeMS: at - 10_000, AccountID: "synthetic-cal", Ticket: 6, Kind: "trade", Amount: decimal.NewFromInt(-15)})
			balance = balance.Add(decimal.NewFromInt(-15))
		}
		if i%7 == 0 {
			floating = decimal.NewFromInt(int64(i % 23))
		}
		sample := analytics.Sample{
			TimeMS:         at,
			ObservedFromMS: at - 400,
			ObservedToMS:   at,
			ID:             "s",
			Balance:        balance,
			Credit:         decimal.Zero,
			Equity:         balance.Add(floating),
			Floating:       floating,
			Tolerance:      analytics.Tolerance,
			RestCarried:    i >= 100 && i <= 110,
		}
		if i == 50 {
			sample.Reason = "missing_samples"
		}
		input.Samples[i] = sample
		if i > 0 {
			input.Coverage[i-1] = i != 500
		}
	}

	got, err := analytics.Calculate(t.Context(), input, true)
	if err != nil {
		t.Fatal(err)
	}
	days := analytics.CalendarDays(from, to)
	if len(got.Days) != len(days) || len(got.Days) != 4 {
		t.Fatalf("unexpected day count: %d", len(got.Days))
	}

	for i, d := range days {
		aIdx := int((d.FromMS - from) / analytics.Minute)
		bIdx := int((d.ToMS-from)/analytics.Minute) + 1
		part := input
		part.FromMS, part.ToMS = d.FromMS, d.ToMS
		part.Samples = input.Samples[aIdx:bIdx]
		part.Coverage = input.Coverage[aIdx : bIdx-1]
		part.UnresolvedTimes = input.UnresolvedTimesByDay[d.Date]
		part.Unclassified = 0
		part.RawSamples = 0
		ref, err := analytics.Calculate(t.Context(), part, false)
		if err != nil {
			t.Fatal(err)
		}
		var refTrades *int
		if ref.Metrics.Realized.Value != nil {
			cnt := 0
			for _, ev := range input.Events {
				if ev.TimeMS >= d.FromMS && ev.TimeMS < d.ToMS && ev.Kind == "trade" {
					cnt++
				}
			}
			refTrades = &cnt
		}
		want := analytics.Day{
			Date:              d.Date,
			FromMS:            d.FromMS,
			ToMS:              d.ToMS,
			Partial:           d.Partial,
			NetProfit:         ref.Metrics.NetProfit,
			Realized:          ref.Metrics.Realized,
			FloatingChange:    ref.Metrics.FloatingChange,
			OtherIncome:       ref.Metrics.OtherIncome,
			Costs:             ref.Metrics.Costs,
			Trades:            refTrades,
			BoundaryOffsetMS:  ref.Quality.BoundaryOffsetMS,
			LaterBoundary:     ref.Quality.LaterBoundary,
			RestCarriedPoints: ref.Quality.RestCarriedPoints,
		}
		if !reflect.DeepEqual(got.Days[i], want) {
			t.Fatalf("day %s mismatch:\ngot:  %+v\nwant: %+v", d.Date, got.Days[i], want)
		}
	}
}

func TestClockStableCalibrationThrottlesNextSyncAndRecoversOnConflict(t *testing.T) {
	now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	f := testutil.New(t, false)
	f.Accounts.Now = func() time.Time { return now }
	server, endpoint := f.Server(t, "Synthetic-Clock-Throttle")
	account := f.Account(t, server, endpoint, 7991, "USC")

	// Publish 6 consistent observations across 4 distinct windows.
	for round := 0; round < 4; round++ {
		t1 := clockTrade(int32(9500 + round*2))
		t2 := clockTrade(int32(9501 + round*2))
		clockSnapshot(t, f, account, now, []mt4.Trade{t1, t2})
		now = now.Add(time.Minute)
		clockSnapshot(t, f, account, now, nil)
		publishClock(t, f, account, now, closedClock(t1, now, 120), closedClock(t2, now, 120))
		now = now.Add(time.Minute)
	}
	var current storage.Account
	if err := f.Store.Read.First(&current, "id=?", account.ID).Error; err != nil {
		t.Fatal(err)
	}
	lastPublished := now.Add(-time.Minute).UnixMilli()
	delay := time.Duration(current.NextClockSyncAtMS-lastPublished) * time.Millisecond
	if delay < 15*time.Minute {
		t.Fatalf("stable calibrated clock did not throttle: delay=%v", delay)
	}

	// After the throttled cooldown, a conflicting offset must immediately reset back to 30s.
	now = time.UnixMilli(current.NextClockSyncAtMS)
	conflictTrade := clockTrade(9600)
	clockSnapshot(t, f, account, now, []mt4.Trade{conflictTrade})
	now = now.Add(time.Minute)
	clockSnapshot(t, f, account, now, nil)
	publishClock(t, f, account, now, closedClock(conflictTrade, now, 180))

	if err := f.Store.Read.First(&current, "id=?", account.ID).Error; err != nil {
		t.Fatal(err)
	}
	conflictDelay := time.Duration(current.NextClockSyncAtMS-now.UnixMilli()) * time.Millisecond
	if conflictDelay != 30*time.Second {
		t.Fatalf("conflicting clock did not restore 30s cadence: delay=%v", conflictDelay)
	}
}

func TestStrategyUsesCurrentHistoryHeadsAndCachesClosedTrades(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	*now = start
	analyticsSnapshot(t, f, a, *now, 1000, 0)
	*now = start.Add(2 * time.Minute)
	wall := uint32(start.Add(time.Minute).Unix())

	// Seed ticket 501 with BOTH revision 1 and revision 2, while head points only to revision 2.
	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		var server storage.Server
		if err := tx.First(&server, "id=?", a.ServerID).Error; err != nil {
			return err
		}
		cov := storage.HistoryCoverage{ID: storage.NewID(), AccountID: a.ID, UnitRevision: a.UnitRevision, TimeRulesetID: *server.ActiveTimeRulesetID, StartWall: wall - 60, EndWall: wall + 60, State: "complete", CheckedAtMS: new(now.UnixMilli())}
		run := storage.HistoryRun{ID: storage.NewID(), AccountID: a.ID, ServerID: a.ServerID, EndpointID: a.PinnedEndpointID, CoverageID: cov.ID, ConfigVersion: a.ConfigVersion, UnitRevision: a.UnitRevision, NativeCurrency: "USD", State: "succeeded", StartedAtMS: now.UnixMilli(), FinishedAtMS: new(now.UnixMilli())}
		if err := tx.Create(&cov).Error; err != nil {
			return err
		}
		if err := tx.Create(&run).Error; err != nil {
			return err
		}
		h1 := sha256.Sum256([]byte("rev1"))
		h2 := sha256.Sum256([]byte("rev2"))
		rev1 := storage.HistoryOrder{AccountID: a.ID, Ticket: 501, Revision: 1, SourceRunID: run.ID, SourceHash: h1[:], UnitRevision: a.UnitRevision, NativeCurrency: "USD", Command: 0, Symbol: "EURUSD", OpenTimeWall: wall - 10, CloseTimeWall: wall, EventTimeWall: wall, Profit: decimal.NewFromInt(10), NetProfit: decimal.NewFromInt(10)}
		rev2 := storage.HistoryOrder{AccountID: a.ID, Ticket: 501, Revision: 2, SourceRunID: run.ID, SourceHash: h2[:], UnitRevision: a.UnitRevision, NativeCurrency: "USD", Command: 0, Symbol: "EURUSD", OpenTimeWall: wall - 10, CloseTimeWall: wall, EventTimeWall: wall, Profit: decimal.NewFromInt(25), NetProfit: decimal.NewFromInt(25)}
		if err := tx.Create(&rev1).Error; err != nil {
			return err
		}
		if err := tx.Create(&rev2).Error; err != nil {
			return err
		}
		return tx.Create(&storage.HistoryOrderHead{AccountID: a.ID, Ticket: 501, Revision: 2}).Error
	}); err != nil {
		t.Fatal(err)
	}

	view1, err := f.Accounts.Strategy(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view1.Metrics.TotalTrades != 1 || !view1.Metrics.NetProfit.Equal(decimal.NewFromInt(25)) {
		t.Fatalf("Strategy double-counted old revisions: trades=%d net=%s", view1.Metrics.TotalTrades, view1.Metrics.NetProfit)
	}

	// Second call should hit cache without scanning history_order_revisions, while ActiveGrid updates live.
	*now = start.Add(3 * time.Minute)
	analyticsSnapshot(t, f, a, *now, 1025, 15)
	view2, err := f.Accounts.Strategy(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !view2.ActiveGrid.HasActive || view2.ActiveGrid.Layers != 1 || !view2.ActiveGrid.TotalProfit.Equal(decimal.NewFromInt(15)) {
		t.Fatalf("ActiveGrid did not update live on cached history: %+v", view2.ActiveGrid)
	}
	if view2.Metrics.TotalTrades != 1 || !view2.Metrics.NetProfit.Equal(decimal.NewFromInt(25)) {
		t.Fatalf("cached Strategy metrics corrupted: %+v", view2.Metrics)
	}

	// Adding a new closed trade refreshes cached Strategy metrics immediately.
	*now = start.Add(4 * time.Minute)
	analyticsHistory(t, f, a, *now, []mt4.Trade{{Ticket: 502, Command: 1, Symbol: "EURUSD", OpenTime: wall + 10, CloseTime: wall + 20, Profit: -5}})
	view3, err := f.Accounts.Strategy(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view3.Metrics.TotalTrades != 2 || !view3.Metrics.NetProfit.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("Strategy cache did not invalidate on new closed trade: trades=%d net=%s", view3.Metrics.TotalTrades, view3.Metrics.NetProfit)
	}
}

type sqlCounterLogger struct {
	logger.Interface
	classificationQueries int
	snapshotScaleQueries  int
}

func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	if strings.Contains(sql, "FROM `cash_flow_classifications`") || strings.Contains(sql, "FROM cash_flow_classifications") {
		l.classificationQueries++
	}
	if strings.Contains(sql, "SELECT `usd_scale`") || strings.Contains(sql, "SELECT usd_scale") {
		l.snapshotScaleQueries++
	}
}

func TestTrendFundEventsBatchClassificationsAndCachesUSDScale(t *testing.T) {
	now := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	start := now
	f, account := dailyFixture(t, &now, "UTC")
	now = now.Add(25 * time.Minute)
	job, err := f.Accounts.ClaimHistory(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	var trades []mt4.Trade
	for i := int32(0); i < 20; i++ {
		wall := uint32(start.Add(time.Duration(i+1) * time.Minute).Unix())
		trades = append(trades, mt4.Trade{Ticket: 99000 + i, Command: 6, OpenTime: wall, Profit: 100, Comment: "Deposit"})
	}
	publishHistory(t, f, job, trades, now)

	counter := &sqlCounterLogger{Interface: logger.Default.LogMode(logger.Silent)}
	origRead := f.Store.Read
	f.Store.Read = f.Store.Read.Session(&gorm.Session{Logger: counter})
	defer func() { f.Store.Read = origRead }()

	view, err := f.Accounts.AccountTrend(t.Context(), account.ID, trendRange(start, now, "USD"))
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Events) != 20 {
		t.Fatalf("expected 20 deposit markers, got %d", len(view.Events))
	}
	if counter.classificationQueries != 1 {
		t.Fatalf("expected 1 batched query with classifications for 20 events (no N+1), got %d", counter.classificationQueries)
	}
	if counter.snapshotScaleQueries != 1 {
		t.Fatalf("expected 1 cached usd_scale lookup for 20 events, got %d", counter.snapshotScaleQueries)
	}
}
