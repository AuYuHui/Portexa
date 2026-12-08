package app_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
	"portexa/tests/testutil"
)

func trendSampleExact(t testing.TB, f testutil.Fixture, account storage.Account, stamp time.Time, balance, credit, equity float64, trades []mt4.Trade) storage.Snapshot {
	t.Helper()
	if err := f.Accounts.RequestSync(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	job, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	currency := "USD"
	if job.Account.Currency != nil {
		currency = *job.Account.Currency
	}
	result := mt4.Result{
		SessionConfirmed: true,
		AccountRead:      true,
		Account: mt4.Account{
			Currency: currency,
			Balance:  balance,
			Credit:   credit,
			Equity:   equity,
			Margin:   0,
			Leverage: 500,
		},
		Trades: trades,
	}
	snapshot, positions, err := syncer.Convert(job, result, stamp.UnixMilli()-500, stamp.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.PublishScheduled(t.Context(), job, snapshot, positions); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestAssetTrendDynamicMaxAgeByCollectionInterval(t *testing.T) {
	t.Run("60s_jitter_tolerated_and_long_gap_rejected", func(t *testing.T) {
		now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
		start := now
		f := testutil.New(t, false)
		f.Accounts.Now = func() time.Time { return now }
		server, endpoint := f.Server(t, "Synthetic-Dynamic-Age-60")
		a := f.Account(t, server, endpoint, 9601, "USD")
		b := f.Account(t, server, endpoint, 9602, "USD")

		now = start.Add(5 * time.Second)
		trendSample(t, f, a, now, 1000)
		now = start.Add(10 * time.Second)
		trendSample(t, f, b, now, 2000)

		// Simulate ~110s jitter retry on account A (normal 60s cadence allows up to 150s).
		now = start.Add(70 * time.Second)
		trendSample(t, f, b, now, 2001)
		now = start.Add(115 * time.Second)
		trendSample(t, f, a, now, 1001)
		now = start.Add(130 * time.Second)
		trendSample(t, f, b, now, 2002)

		now = start.Add(3 * time.Minute)
		view, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start.Add(time.Minute), now, "USD"))
		if err != nil {
			t.Fatal(err)
		}
		if view.GapPoints != 0 || view.ValidPoints != 2 || view.MaxSampleAgeMS != 150_000 || view.Stale {
			t.Fatalf("60s jitter should stay continuous: %+v", view)
		}

		// Advancing beyond 150s past the last snapshot (115s -> 300s slot = 185s) must gap and turn stale.
		now = start.Add(6 * time.Minute)
		view, err = f.Accounts.PortfolioTrend(t.Context(), trendRange(start.Add(time.Minute), now, "USD"))
		if err != nil {
			t.Fatal(err)
		}
		if view.GapPoints == 0 || !view.Stale {
			t.Fatalf("outage past 150s must gap and turn stale: %+v", view)
		}
	})

	for _, interval := range []int{120, 300} {
		t.Run(fmt.Sprintf("%ds_cadence_stays_continuous", interval), func(t *testing.T) {
			now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
			start := now
			f := testutil.New(t, false)
			f.Accounts.Now = func() time.Time { return now }
			if _, err := f.Accounts.UpdateCollectionSettings(t.Context(), accounts.CollectionInput{SnapshotIntervalSeconds: interval}); err != nil {
				t.Fatal(err)
			}
			server, endpoint := f.Server(t, fmt.Sprintf("Synthetic-Dynamic-Age-%d", interval))
			a := f.Account(t, server, endpoint, uint32(9610+interval), "USD")
			step := time.Duration(interval) * time.Second
			for i := 0; i < 3; i++ {
				now = start.Add(time.Duration(i) * step)
				trendSample(t, f, a, now, 1000+float64(i))
			}
			end := start.Add(2*step + time.Minute)
			now = end
			view, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start, end, "USD"))
			if err != nil {
				t.Fatal(err)
			}
			wantMaxAge := int64(interval)*1000 + 90_000
			if view.GapPoints != 0 || view.Stale || view.MaxSampleAgeMS != wantMaxAge {
				t.Fatalf("interval=%ds unexpected gaps or max age: gap=%d stale=%v maxAge=%d want=%d",
					interval, view.GapPoints, view.Stale, view.MaxSampleAgeMS, wantMaxAge)
			}
		})
	}
}

func TestAssetTrendShortStableBridgeAndNoFabrication(t *testing.T) {
	t.Run("unchanged_short_outage_bridges_with_rest_carried", func(t *testing.T) {
		now := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
		start := now
		f := testutil.New(t, false)
		f.Accounts.Now = func() time.Time { return now }
		server, endpoint := f.Server(t, "Synthetic-Short-Bridge-OK")
		a := f.Account(t, server, endpoint, 9621, "USD")

		// Empty account (flat balance=1000, credit=0, equity=1000, floating=0), 4-minute gap (>150s and <=5m).
		trendSampleExact(t, f, a, start, 1000, 0, 1000, nil)
		now = start.Add(4 * time.Minute)
		trendSampleExact(t, f, a, now, 1000, 0, 1000, nil)

		portfolio, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start, now.Add(time.Second), "USD"))
		if err != nil {
			t.Fatal(err)
		}
		if portfolio.GapPoints != 0 || portfolio.RestCarriedPoints != 1 || portfolio.ValidPoints != 5 {
			t.Fatalf("expected 3m slot safely bridged as rest_carried: %+v", portfolio)
		}
		byTime := map[int64]accounts.TrendPoint{}
		for _, pt := range portfolio.Points {
			byTime[pt.TimeMS] = pt
		}
		if !byTime[start.Add(3*time.Minute).UnixMilli()].RestCarried {
			t.Fatalf("3m slot should be marked rest_carried: %+v", byTime[start.Add(3*time.Minute).UnixMilli()])
		}

		accountTrend, err := f.Accounts.AccountTrend(t.Context(), a.ID, trendRange(start, now.Add(time.Second), "native"))
		if err != nil {
			t.Fatal(err)
		}
		if accountTrend.BreakCount != 0 || accountTrend.RestCarriedPoints != 1 || len(accountTrend.Points) != 2 ||
			accountTrend.Points[0].Segment != accountTrend.Points[1].Segment || !accountTrend.Points[1].RestCarried {
			t.Fatalf("account trend should safely bridge unchanged 4m gap: %+v", accountTrend)
		}
	})

	t.Run("changed_equity_never_bridges", func(t *testing.T) {
		now := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
		start := now
		f := testutil.New(t, false)
		f.Accounts.Now = func() time.Time { return now }
		server, endpoint := f.Server(t, "Synthetic-Short-Bridge-Changed")
		a := f.Account(t, server, endpoint, 9622, "USD")

		trendSampleExact(t, f, a, start, 1000, 0, 1000, nil)
		now = start.Add(4 * time.Minute)
		trendSampleExact(t, f, a, now, 1000, 0, 1005, []mt4.Trade{
			{Ticket: 1001, Command: 0, Symbol: "EURUSD", VolumeHundredths: 10, Profit: 5, OpenPrice: 1.1, ClosePrice: 1.105},
		})

		portfolio, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start, now.Add(time.Second), "USD"))
		if err != nil {
			t.Fatal(err)
		}
		if portfolio.RestCarriedPoints != 0 || portfolio.GapPoints != 1 {
			t.Fatalf("changed equity must not be bridged: %+v", portfolio)
		}
		accountTrend, err := f.Accounts.AccountTrend(t.Context(), a.ID, trendRange(start, now.Add(time.Second), "native"))
		if err != nil {
			t.Fatal(err)
		}
		if accountTrend.BreakCount != 1 || accountTrend.RestCarriedPoints != 0 {
			t.Fatalf("changed equity must break segment in account trend: %+v", accountTrend)
		}
	})

	t.Run("gap_over_5m_never_bridges", func(t *testing.T) {
		now := time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC)
		start := now
		f := testutil.New(t, false)
		f.Accounts.Now = func() time.Time { return now }
		server, endpoint := f.Server(t, "Synthetic-Short-Bridge-TooLong")
		a := f.Account(t, server, endpoint, 9623, "USD")

		trendSampleExact(t, f, a, start, 1000, 0, 1000, nil)
		now = start.Add(6 * time.Minute)
		trendSampleExact(t, f, a, now, 1000, 0, 1000, nil)

		portfolio, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start, now.Add(time.Second), "USD"))
		if err != nil {
			t.Fatal(err)
		}
		if portfolio.RestCarriedPoints != 0 || portfolio.GapPoints == 0 {
			t.Fatalf("6m outage must not use short bridge: %+v", portfolio)
		}
		accountTrend, err := f.Accounts.AccountTrend(t.Context(), a.ID, trendRange(start, now.Add(time.Second), "native"))
		if err != nil {
			t.Fatal(err)
		}
		if accountTrend.BreakCount != 1 || accountTrend.RestCarriedPoints != 0 {
			t.Fatalf("6m outage must break account trend: %+v", accountTrend)
		}
	})
}

func TestAssetTrendPortfolioMissingAccountsMetadata(t *testing.T) {
	now := time.Date(2026, 11, 4, 8, 0, 0, 0, time.UTC)
	start := now
	f := testutil.New(t, true)
	f.Accounts.Now = func() time.Time { return now }
	server, endpoint := f.Server(t, "Synthetic-Missing-Accounts")
	alpha := f.Account(t, server, endpoint, 9631, "USD")
	beta := f.Account(t, server, endpoint, 9632, "USD")
	gamma := f.Account(t, server, endpoint, 9633, "USD")
	unnamed := f.Account(t, server, endpoint, 9634, "USD")

	if err := f.Store.Write(t.Context(), storage.High, func(tx *gorm.DB) error {
		for _, upd := range []struct {
			id    string
			label string
		}{
			{alpha.ID, "EC-Alpha"},
			{beta.ID, "EC-Beta"},
			{gamma.ID, "EC-Alpha"}, // duplicate label should be deduplicated
			{unnamed.ID, "   "},    // blank label should fall back to login
		} {
			if err := tx.Model(&storage.Account{}).Where("id=?", upd.id).Update("label", upd.label).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	trendSample(t, f, alpha, start, 1000)
	trendSample(t, f, beta, start, 1000)
	trendSample(t, f, gamma, start, 1000)
	trendSample(t, f, unnamed, start, 1000)

	// At 3m, only beta sampled recently; alpha, gamma, and unnamed are >150s stale.
	now = start.Add(3 * time.Minute)
	trendSample(t, f, beta, now, 1005)
	now = start.Add(3*time.Minute + time.Second)

	view, err := f.Accounts.PortfolioTrend(t.Context(), trendRange(start, now, "USD"))
	if err != nil {
		t.Fatal(err)
	}
	byTime := map[int64]accounts.TrendPoint{}
	for _, pt := range view.Points {
		byTime[pt.TimeMS] = pt
	}
	validPoint := byTime[start.UnixMilli()]
	if len(validPoint.MissingAccounts) != 0 {
		t.Fatalf("valid point must not report missing accounts: %+v", validPoint)
	}
	gapPoint := byTime[start.Add(3*time.Minute).UnixMilli()]
	wantMissing := []string{"9634", "EC-Alpha"}
	if gapPoint.Reason != "missing_samples" || gapPoint.ExpectedAccounts != 4 || gapPoint.IncludedAccounts != 1 ||
		!slices.Equal(gapPoint.MissingAccounts, wantMissing) {
		t.Fatalf("unexpected missing_accounts: got=%v want=%v point=%+v", gapPoint.MissingAccounts, wantMissing, gapPoint)
	}

	// Verify HTTP JSON contract: valid point omits missing_accounts, gap point serializes it.
	handler := apiServer(t, f)
	cookie, _ := loginHTTP(t, handler)
	query := fmt.Sprintf("?from_ms=%d&to_ms=%d&unit=USD", start.UnixMilli(), now.UnixMilli())
	w := request(handler, "GET", "/api/portfolio/equity-history"+query, "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("http portfolio trend failed: %d %s", w.Code, w.Body.String())
	}
	var payload struct {
		Points []json.RawMessage `json:"points"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Points) < 4 {
		t.Fatalf("unexpected point count: %d", len(payload.Points))
	}
	if strings.Contains(string(payload.Points[0]), `"missing_accounts"`) {
		t.Fatalf("valid point should omit missing_accounts: %s", string(payload.Points[0]))
	}
	lastRaw := string(payload.Points[len(payload.Points)-1])
	if !strings.Contains(lastRaw, `"missing_accounts":["9634","EC-Alpha"]`) {
		t.Fatalf("gap point missing_accounts JSON mismatch: %s", lastRaw)
	}
}

func TestAccountViewOpenPositionsCountDistinguishesHedgedZeroMargin(t *testing.T) {
	now := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	f := testutil.New(t, true)
	f.Accounts.Now = func() time.Time { return now }
	server, endpoint := f.Server(t, "Synthetic-Open-Positions-Count")
	hedged := f.Account(t, server, endpoint, 9641, "USD")
	flat := f.Account(t, server, endpoint, 9642, "USD")
	noSnap := f.Account(t, server, endpoint, 9643, "USD")

	// Hedged account: 1 BUY (cmd=0) + 1 SELL (cmd=1) with 0 margin + 1 pending BuyLimit (cmd=2).
	trendSampleExact(t, f, hedged, now, 1000, 0, 995, []mt4.Trade{
		{Ticket: 2001, Command: 0, Symbol: "XAUUSD", VolumeHundredths: 10, Profit: 12, OpenPrice: 2600, ClosePrice: 2601},
		{Ticket: 2002, Command: 1, Symbol: "XAUUSD", VolumeHundredths: 10, Profit: -17, OpenPrice: 2600, ClosePrice: 2601},
		{Ticket: 2003, Command: 2, Symbol: "XAUUSD", VolumeHundredths: 10, Profit: 0, OpenPrice: 2550, ClosePrice: 2601},
	})
	trendSampleExact(t, f, flat, now, 1000, 0, 1000, nil)

	overview, err := f.Accounts.Overview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, acct := range overview.Accounts {
		counts[acct.ID] = acct.OpenPositionsCount
	}
	if counts[hedged.ID] != 2 || counts[flat.ID] != 0 || counts[noSnap.ID] != 0 {
		t.Fatalf("unexpected open_positions_count in overview: %+v", counts)
	}

	detail, err := f.Accounts.Detail(t.Context(), hedged.ID, "")
	if err != nil || detail.Account.OpenPositionsCount != 2 {
		t.Fatalf("unexpected open_positions_count in detail: %+v err=%v", detail.Account.OpenPositionsCount, err)
	}

	handler := apiServer(t, f)
	cookie, _ := loginHTTP(t, handler)
	w := request(handler, "GET", "/api/overview", "", cookie, "", "")
	if w.Code != 200 {
		t.Fatalf("overview HTTP failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Accounts []struct {
			ID                 string `json:"id"`
			OpenPositionsCount int    `json:"open_positions_count"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	httpCounts := map[string]int{}
	for _, acct := range resp.Accounts {
		httpCounts[acct.ID] = acct.OpenPositionsCount
	}
	if httpCounts[hedged.ID] != 2 || httpCounts[flat.ID] != 0 || httpCounts[noSnap.ID] != 0 {
		t.Fatalf("unexpected HTTP open_positions_count: %+v", httpCounts)
	}
}
