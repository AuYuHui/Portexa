package app_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"portexa/internal/accounts"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
	"portexa/tests/testutil"
)

func TestWriteCoalescerPersistsOnlyOnRequiredTriggers(t *testing.T) {
	c := accounts.NewWriteCoalescer()
	snapID := "snap-1"
	account := storage.Account{
		ID:                "acc-1",
		ConfigVersion:     1,
		UnitRevision:      1,
		CurrentSnapshotID: &snapID,
	}
	baseTime := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	makeSnap := func(at time.Time, bal, cred float64) storage.Snapshot {
		return storage.Snapshot{
			ID:             storage.NewID(),
			AccountID:      account.ID,
			ObservedFromMS: at.UnixMilli() - 50,
			ObservedToMS:   at.UnixMilli(),
			NativeCurrency: "USD",
			UnitRevision:   1,
			Balance:        decimal.NewFromFloat(bal),
			Credit:         decimal.NewFromFloat(cred),
		}
	}
	makePos := func(ticket int64, vol int32, sl, tp, profit float64) storage.Position {
		return storage.Position{
			AccountID:        account.ID,
			Ticket:           ticket,
			Command:          0,
			Symbol:           "EURUSD",
			OpenTimeWall:     1700000000,
			VolumeHundredths: vol,
			SL:               decimal.NewFromFloat(sl),
			TP:               decimal.NewFromFloat(tp),
			Profit:           decimal.NewFromFloat(profit),
		}
	}

	// 1. Initial sample without baseline must persist.
	s0 := makeSnap(baseTime, 1000, 0)
	p0 := []storage.Position{makePos(101, 10, 1.05, 1.15, 5.0)}
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: s0, Positions: p0, PersistInterval: time.Minute, Now: baseTime,
	}); !ok || reason != "initial" {
		t.Fatalf("expected initial persist, got ok=%v reason=%q", ok, reason)
	}
	c.RecordPersisted(account, "ep-1", s0, p0, false)

	// Record a wider known excursion range [2.0, 10.0].
	sLow := makeSnap(baseTime.Add(2*time.Second), 1000, 0)
	pLow := []storage.Position{makePos(101, 10, 1.05, 1.15, 2.0)}
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sLow, Positions: pLow, PersistInterval: time.Minute, Now: baseTime.Add(2 * time.Second),
	}); !ok || reason != "excursion_new_extreme" {
		t.Fatalf("expected new low excursion persist, got ok=%v reason=%q", ok, reason)
	}
	c.RecordPersisted(account, "ep-1", sLow, pLow, false)

	sHigh := makeSnap(baseTime.Add(4*time.Second), 1000, 0)
	pHigh := []storage.Position{makePos(101, 10, 1.05, 1.15, 10.0)}
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sHigh, Positions: pHigh, PersistInterval: time.Minute, Now: baseTime.Add(4 * time.Second),
	}); !ok || reason != "excursion_new_extreme" {
		t.Fatalf("expected new high excursion persist, got ok=%v reason=%q", ok, reason)
	}
	c.RecordPersisted(account, "ep-1", sHigh, pHigh, false)

	// 2. Profit oscillating strictly within [2.0, 10.0] before interval elapses -> coalesced (skip SQLite).
	sMid := makeSnap(baseTime.Add(10*time.Second), 1000, 0)
	pMid := []storage.Position{makePos(101, 10, 1.05, 1.15, 6.5)}
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sMid, Positions: pMid, PersistInterval: time.Minute, Now: baseTime.Add(10 * time.Second),
	}); ok || reason != "coalesced" {
		t.Fatalf("expected coalesced skip, got ok=%v reason=%q", ok, reason)
	}

	// 3. SL/TP/volume/position set change -> positions_changed.
	pSL := []storage.Position{makePos(101, 10, 1.06, 1.15, 6.5)}
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sMid, Positions: pSL, PersistInterval: time.Minute, Now: baseTime.Add(12 * time.Second),
	}); !ok || reason != "positions_changed" {
		t.Fatalf("expected positions_changed on SL update, got ok=%v reason=%q", ok, reason)
	}

	// 4. Balance or credit change -> funds_changed.
	sBal := makeSnap(baseTime.Add(12*time.Second), 1200, 0)
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sBal, Positions: pMid, PersistInterval: time.Minute, Now: baseTime.Add(12 * time.Second),
	}); !ok || reason != "funds_changed" {
		t.Fatalf("expected funds_changed, got ok=%v reason=%q", ok, reason)
	}

	// 5. Endpoint change -> endpoint_changed.
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-2", Snapshot: sMid, Positions: pMid, PersistInterval: time.Minute, Now: baseTime.Add(12 * time.Second),
	}); !ok || reason != "endpoint_changed" {
		t.Fatalf("expected endpoint_changed, got ok=%v reason=%q", ok, reason)
	}

	// 6. Interval elapsed -> interval_elapsed.
	sLater := makeSnap(baseTime.Add(70*time.Second), 1000, 0)
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sLater, Positions: pMid, PersistInterval: time.Minute, Now: baseTime.Add(70 * time.Second),
	}); !ok || reason != "interval_elapsed" {
		t.Fatalf("expected interval_elapsed, got ok=%v reason=%q", ok, reason)
	}

	// 7. Recovery after failure -> recovered.
	c.RecordFailure(account.ID)
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sMid, Positions: pMid, PersistInterval: time.Minute, Now: baseTime.Add(14 * time.Second),
	}); !ok || reason != "recovered" {
		t.Fatalf("expected recovered persist, got ok=%v reason=%q", ok, reason)
	}
	c.RecordPersisted(account, "ep-1", sHigh, pHigh, false)

	// 8. Crossing Beijing midnight (16:00 UTC) triggers daily_boundary.
	beforeMidnight := time.Date(2026, 12, 7, 15, 59, 50, 0, time.UTC)
	afterMidnight := time.Date(2026, 12, 7, 16, 0, 5, 0, time.UTC)
	sPreMid := makeSnap(beforeMidnight, 1000, 0)
	c.RecordPersisted(account, "ep-1", sPreMid, pHigh, false)
	sPostMid := makeSnap(afterMidnight, 1000, 0)
	if ok, reason := c.ShouldPersist(accounts.CoalesceInput{
		Account: account, EndpointID: "ep-1", Snapshot: sPostMid, Positions: pHigh, PersistInterval: 5 * time.Minute, Now: afterMidnight,
	}); !ok || reason != "daily_boundary" {
		t.Fatalf("expected daily_boundary persist across Beijing midnight, got ok=%v reason=%q", ok, reason)
	}
}

type sseFrame struct {
	ID    string
	Event string
	Data  string
	Retry string
}

func readSSEFrame(reader *bufio.Reader) (sseFrame, error) {
	var frame sseFrame
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return frame, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.Event != "" || frame.Data != "" || frame.Retry != "" {
				return frame, nil
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "id:"):
			frame.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			frame.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			frame.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		case strings.HasPrefix(line, "retry:"):
			frame.Retry = strings.TrimSpace(strings.TrimPrefix(line, "retry:"))
		}
	}
}

func TestSSELiveStreamAuthOriginFilterHeartbeatAndRealtimePush(t *testing.T) {
	f := testutil.New(t, true)
	serverRec, endpoint := f.Server(t, "Synthetic-SSE")
	account := f.Account(t, serverRec, endpoint, 8301, "USD")

	// Seed an initial snapshot with profit bounds [2.0, 10.0] so intermediate
	// fluctuations stay in memory (coalesced) while SSE pushes every tick.
	now := time.Now()
	job, err := f.Accounts.Claim(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	initRes := testutil.Result("USD")
	initRes.Trades = []mt4.Trade{
		{Ticket: 901, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: uint32(now.Unix()), Profit: 10.0},
		{Ticket: 902, Symbol: "XAUUSD", Command: 1, VolumeHundredths: 20, OpenTime: uint32(now.Unix()), Profit: -4.0},
	}
	initSnap, initPos, err := syncer.Convert(job, initRes, now.UnixMilli()-20, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Accounts.Publish(t.Context(), job, initSnap, initPos, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var tick atomic.Int32
	// First live tick sets low bound 2.0 (persisted), subsequent ticks oscillate inside [2.0, 10.0] (coalesced!).
	profits := []float64{2.0, 5.5, 6.0, 4.5, 7.2, 3.8}
	engine := syncer.New(f.Accounts, func(ctx context.Context, _ mt4.Config, _ mt4.Options) (mt4.Result, error) {
		idx := int(tick.Add(1) - 1)
		p := profits[min(idx, len(profits)-1)]
		res := testutil.Result("USD")
		res.Trades = []mt4.Trade{
			{Ticket: 901, Symbol: "EURUSD", Command: 0, VolumeHundredths: 10, OpenTime: uint32(now.Unix()), Profit: p},
			{Ticket: 902, Symbol: "XAUUSD", Command: 1, VolumeHundredths: 20, OpenTime: uint32(now.Unix()), Profit: -4.0},
		}
		return res, nil
	}, syncer.Options{
		Interval:     time.Hour,
		LiveInterval: 60 * time.Millisecond,
	})
	startEngine(t, engine)

	ts := httptest.NewUnstartedServer(nil)
	ts.Start()
	defer ts.Close()

	apiSrv, err := httpapi.New(f.Auth, f.Accounts, engine, httpapi.Config{
		Origin:                  ts.URL,
		DevelopmentHTTP:         true,
		StreamHeartbeatInterval: 90 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = apiSrv

	client := ts.Client()
	// 1. Unauthenticated stream request returns 401.
	resp, err := client.Get(ts.URL + "/api/accounts/" + account.ID + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stream status = %d, want 401", resp.StatusCode)
	}

	// Log in to obtain session cookie.
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", strings.NewReader(`{"password":"`+testutil.Password+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", ts.URL)
	loginResp, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || len(loginResp.Cookies()) == 0 {
		t.Fatalf("login failed: %d", loginResp.StatusCode)
	}
	cookie := loginResp.Cookies()[0]

	// 2. Cross-origin stream request returns 403.
	badOriginReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/accounts/"+account.ID+"/stream", nil)
	badOriginReq.AddCookie(cookie)
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badResp, err := client.Do(badOriginReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin stream status = %d, want 403", badResp.StatusCode)
	}

	// 3. Invalid filter parameter returns 400; missing account returns 404.
	badQueryReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/accounts/"+account.ID+"/stream?side=invalid", nil)
	badQueryReq.AddCookie(cookie)
	badQueryResp, err := client.Do(badQueryReq)
	if err != nil {
		t.Fatal(err)
	}
	badQueryResp.Body.Close()
	if badQueryResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid query status = %d, want 400", badQueryResp.StatusCode)
	}

	notFoundReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/accounts/nonexistent-id/stream", nil)
	notFoundReq.AddCookie(cookie)
	notFoundResp, err := client.Do(notFoundReq)
	if err != nil {
		t.Fatal(err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing account status = %d, want 404", notFoundResp.StatusCode)
	}

	// 4. Valid SSE connection with symbol filter receives retry, initial positions, live updates, and heartbeat.
	streamCtx, streamCancel := context.WithCancel(context.Background())
	streamReq, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/accounts/"+account.ID+"/stream?symbol=EURUSD", nil)
	streamReq.AddCookie(cookie)
	streamReq.Header.Set("Origin", ts.URL)
	streamResp, err := client.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()

	if streamResp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", streamResp.StatusCode)
	}
	if ct := streamResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected content-type: %q", ct)
	}

	reader := bufio.NewReader(streamResp.Body)
	retryFrame, err := readSSEFrame(reader)
	if err != nil || retryFrame.Retry != "3000" {
		t.Fatalf("expected retry: 3000 frame, got %+v err=%v", retryFrame, err)
	}

	var sawPositions, sawCoalescedPush, sawHeartbeat bool
	var lastObserved int64
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !(sawPositions && sawCoalescedPush && sawHeartbeat) {
		frame, err := readSSEFrame(reader)
		if err != nil {
			t.Fatalf("error reading SSE frame: %v", err)
		}
		switch frame.Event {
		case "positions":
			var view accounts.LivePositions
			if err := json.Unmarshal([]byte(frame.Data), &view); err != nil {
				t.Fatalf("invalid positions JSON: %v", err)
			}
			if view.AccountID != account.ID || view.Balance == nil || view.Equity == nil || view.StreamMode == "" {
				t.Fatalf("positions event missing required contract fields: %+v", view)
			}
			// Symbol filter must limit items to EURUSD while keeping TotalCount == 2.
			if len(view.Items) != 1 || view.Items[0].Symbol != "EURUSD" || view.TotalCount == nil || *view.TotalCount != 2 {
				t.Fatalf("server-side SSE filter mismatch: %+v", view)
			}
			sawPositions = true
			if view.ObservedToMS != nil {
				lastObserved = *view.ObservedToMS
			}
			if !view.Persisted {
				sawCoalescedPush = true
			}
		case "heartbeat":
			var beat struct {
				TS         int64  `json:"ts"`
				StreamMode string `json:"stream_mode"`
			}
			if err := json.Unmarshal([]byte(frame.Data), &beat); err != nil || beat.TS <= 0 || beat.StreamMode == "" {
				t.Fatalf("invalid heartbeat payload: %s (%v)", frame.Data, err)
			}
			sawHeartbeat = true
		}
	}
	if !sawPositions || !sawCoalescedPush || !sawHeartbeat {
		t.Fatalf("missing SSE events: positions=%t coalesced=%t heartbeat=%t", sawPositions, sawCoalescedPush, sawHeartbeat)
	}

	// Verify GET /api/accounts/{id}/positions reflects the latest in-memory snapshot.
	posReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/accounts/"+account.ID+"/positions", nil)
	posReq.AddCookie(cookie)
	posResp, err := client.Do(posReq)
	if err != nil {
		t.Fatal(err)
	}
	var posView accounts.LivePositions
	if err := json.NewDecoder(posResp.Body).Decode(&posView); err != nil {
		t.Fatal(err)
	}
	posResp.Body.Close()
	if posView.ObservedToMS == nil || *posView.ObservedToMS < lastObserved {
		t.Fatalf("GET /positions did not reflect fresher in-memory snapshot: got %v, want >= %d", posView.ObservedToMS, lastObserved)
	}

	// Verify write coalescing prevented SQLite write explosion despite multiple live ticks.
	var persistedCount int64
	f.Store.Read.Model(&storage.Snapshot{}).Where("account_id = ?", account.ID).Count(&persistedCount)
	if persistedCount >= int64(tick.Load())+1 {
		t.Fatalf("write coalescing failed to reduce SQLite writes: persisted=%d ticks=%d", persistedCount, tick.Load())
	}

	// 5. Disconnecting SSE client drops subscriber count back to zero.
	streamCancel()
	streamResp.Body.Close()
	eventually(t, func() bool {
		return f.Accounts.LiveHub().SubscriberCount(account.ID) == 0
	})
}
