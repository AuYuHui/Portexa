package app_test

import (
	"testing"
	"time"

	"portexa/internal/accounts"
	"portexa/mt4"
	"portexa/tests/testutil"
)

func TestAnalyticsOfficialCalendarAcrossRemovedCalibration(t *testing.T) {
	for _, scenario := range []string{"matching", "disagrees", "later conflict", "dst transition"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
			if scenario == "dst transition" {
				now = time.Date(2026, 3, 8, 6, 50, 0, 0, time.UTC)
			}
			f := testutil.New(t, false)
			f.Accounts.Now = func() time.Time { return now }
			server, endpoint := automaticServer(t, f, "D Prime Vanuatu Limited", "DPrimeVU-Demo 999")
			a := f.Account(t, server, endpoint, 9859, "USC")
			offset := 120
			if scenario == "disagrees" {
				offset = 180
			}
			learnClock(t, f, a, &now, 85101, offset)
			start := now.Add(time.Minute)
			for i := 0; i <= 2; i++ {
				now = start.Add(time.Duration(i) * time.Minute)
				analyticsSnapshot(t, f, a, now, 100000, float64(i)*100)
			}
			now = now.Add(time.Minute)
			analyticsHistory(t, f, a, now, nil)
			if scenario == "later conflict" {
				trade := clockTrade(85201)
				now = now.Add(time.Minute)
				clockSnapshot(t, f, a, now, []mt4.Trade{trade})
				now = now.Add(time.Minute)
				clockSnapshot(t, f, a, now, nil)
				publishClock(t, f, a, now, closedClock(trade, now, 180))
			}
			now = now.Add(3 * 24 * time.Hour)
			if err := f.Accounts.DeleteAccount(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{a.ID, ""} {
				req := accounts.AnalyticsRequest{AccountID: id, Unit: "USD", FromMS: start.UnixMilli(), ToMS: start.Add(2 * time.Minute).UnixMilli()}
				v, err := f.Accounts.Analytics(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "matching" {
					assertMetric(t, v.Result.Metrics.ReturnPct, "0.2")
					assertMetric(t, v.Result.Days[0].Realized, "0")
				} else if v.Result.Quality.HistoryComplete || v.Result.Days[0].Realized.Value != nil {
					t.Fatal("unverified period was filled", v.Result.Quality)
				}
			}
		})
	}
}

func TestAnalyticsPreMembershipWallDoesNotBlockMembers(t *testing.T) {
	f, a, now, start := analyticsFixture(t)
	*now = start.Add(-time.Minute)
	server, endpoint := f.Server(t, "Synthetic-Join")
	if _, err := f.Accounts.ConfirmServerTime(t.Context(), server.ID, accounts.ServerTimeInput{TimeZone: "UTC", Confirm: true, EvidenceRef: "synthetic-join"}); err != nil {
		t.Fatal(err)
	}
	b := f.Account(t, server, endpoint, 9878, "USD")
	for i := 0; i <= 6; i++ {
		*now = start.Add(time.Duration(i-3) * time.Minute)
		analyticsSnapshot(t, f, a, *now, 1000, 0)
		if i >= 3 {
			analyticsSnapshot(t, f, b, *now, 1000, 0)
		}
	}
	*now = now.Add(time.Minute)
	analyticsHistory(t, f, a, *now, nil)
	req := accounts.AnalyticsRequest{Unit: "USD", FromMS: start.Add(-3 * time.Minute).UnixMilli(), ToMS: start.Add(3 * time.Minute).UnixMilli()}
	pending, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	gaps := pending.Result.Days[0].HistoryGaps
	if len(gaps) != 1 || gaps[0].AccountID != b.ID || gaps[0].FromMS != start.UnixMilli() || gaps[0].ToMS != req.ToMS {
		t.Fatal("expected one gap bounded by membership", gaps)
	}
	analyticsHistory(t, f, b, *now, []mt4.Trade{{Ticket: 85301, Command: 0, Symbol: "EURUSD", OpenTime: uint32(start.Add(-time.Hour).Unix()), CloseTime: uint32(start.Add(-2 * time.Minute).Unix()), Profit: 5}})
	view, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assertMetric(t, view.Result.Days[0].Realized, "0")
	if view.Result.Quality.UnresolvedTimes != 0 {
		t.Fatal("order before inclusion leaked into portfolio")
	}
	found := false
	for _, row := range view.Accounts {
		if row.AccountID == b.ID {
			found = true
			if row.VerifiedSummary == nil || row.VerifiedSummary.Intervals != 3 || row.Metrics.NetProfit.Value != nil {
				t.Fatal("contribution must preserve only the three verified member intervals", row.Quality)
			}
		}
	}
	if !found {
		t.Fatal("member missing from contributions")
	}
	req.AccountID = b.ID
	single, err := f.Accounts.Analytics(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if single.Result.Quality.UnresolvedTimes == 0 || single.Result.Metrics.Realized.Value != nil {
		t.Fatal("account-level unknown time was hidden")
	}
}
