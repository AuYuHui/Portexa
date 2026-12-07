package app_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

func TestCrossModuleMT4TableCachePhaseTelemetryAndNetErrHealth(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()
	server, endpoint := f.Server(t, "Synthetic-MT4-Wiring")
	account := f.Account(t, server, endpoint, 8301, "USD")

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))

	var phaseMu sync.Mutex
	var observedPhases []syncer.PhaseEvent
	var calls atomic.Int32
	var cacheHitOnSecond atomic.Bool

	symbolBytes := make([]byte, 1936)
	groupBytes := make([]byte, 80)

	var engine *syncer.Engine
	engine = syncer.New(f.Accounts, func(ctx context.Context, cfg mt4.Config, opts mt4.Options) (mt4.Result, error) {
		n := calls.Add(1)
		if opts.TableCache == nil {
			t.Error("expected syncer to inject per-(server_id, endpoint_id) mt4.TableCache")
		} else if opts.TableCache != engine.MT4TableCache(server.ID, endpoint.ID) {
			t.Error("expected TableCache to be reused across fetches for the same (server_id, endpoint_id)")
		}
		if opts.OnPhase == nil {
			t.Error("expected syncer to inject mt4.Options.OnPhase")
		}
		switch n {
		case 1:
			if err := opts.TableCache.SetSymbols(symbolBytes); err != nil {
				t.Errorf("SetSymbols: %v", err)
			}
			if err := opts.TableCache.SetGroups(groupBytes); err != nil {
				t.Errorf("SetGroups: %v", err)
			}
			opts.OnPhase(mt4.PhaseEvent{Phase: mt4.PhaseConnect, Duration: 8 * time.Millisecond})
			opts.OnPhase(mt4.PhaseEvent{Phase: mt4.PhaseTables, Duration: 14 * time.Millisecond, CacheHit: false, PayloadBytes: len(symbolBytes) + len(groupBytes)})
			return testutil.Result("USD"), nil
		case 2:
			_, symOK := opts.TableCache.SymbolsDigest()
			_, grpOK := opts.TableCache.GroupsDigest()
			if symOK && grpOK {
				cacheHitOnSecond.Store(true)
			}
			opts.OnPhase(mt4.PhaseEvent{Phase: mt4.PhaseConnect, Duration: 5 * time.Millisecond})
			opts.OnPhase(mt4.PhaseEvent{Phase: mt4.PhaseTables, Duration: 2 * time.Millisecond, CacheHit: symOK && grpOK, PayloadBytes: 32})
			res := testutil.Result("USD")
			res.Symbols.CacheHit = symOK
			res.Groups.CacheHit = grpOK
			return res, nil
		default:
			err := &mt4.Error{Code: mt4.Timeout, Operation: "account", NetClass: mt4.NetErrReadTimeout}
			opts.OnPhase(mt4.PhaseEvent{Phase: mt4.PhaseAccount, Duration: 35 * time.Millisecond, NetErrClass: mt4.NetErrReadTimeout, Err: err})
			return mt4.Result{}, err
		}
	}, syncer.Options{
		Interval: time.Hour,
		Logger:   logger,
		PhaseObserver: func(ev syncer.PhaseEvent) {
			phaseMu.Lock()
			observedPhases = append(observedPhases, ev)
			phaseMu.Unlock()
		},
	})

	startEngine(t, engine)

	// 1st snapshot: populates TableCache (cache_hit=false).
	eventually(t, func() bool {
		return calls.Load() >= 1 && strings.Count(output.String(), `"msg":"sync_completed"`) >= 1
	})

	// Trigger 2nd snapshot: observes cached digests (cache_hit=true).
	if err := f.Accounts.RequestSync(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return calls.Load() >= 2 && strings.Count(output.String(), `"msg":"sync_completed"`) >= 2
	})
	if !cacheHitOnSecond.Load() {
		t.Fatal("expected 2nd fetch to observe populated MT4 TableCache digests")
	}

	// Trigger 3rd snapshot: fails with mt4.NetErrReadTimeout, recorded in logs and health stats.
	if err := f.Accounts.RequestSync(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return calls.Load() >= 3 && strings.Contains(output.String(), `"msg":"sync_failed"`)
	})

	records := decodeLogs(t, output.Bytes())
	var completedRecords []map[string]any
	var failedRecord map[string]any
	for _, rec := range records {
		switch rec["msg"] {
		case "sync_completed":
			completedRecords = append(completedRecords, rec)
		case "sync_failed":
			failedRecord = rec
		}
	}
	if len(completedRecords) < 2 {
		t.Fatalf("expected >=2 sync_completed records, got %d", len(completedRecords))
	}
	if hit, ok := completedRecords[0]["cache_hit"].(bool); !ok || hit {
		t.Fatalf("expected 1st sync_completed cache_hit=false, got %+v", completedRecords[0])
	}
	if hit, ok := completedRecords[1]["cache_hit"].(bool); !ok || !hit {
		t.Fatalf("expected 2nd sync_completed cache_hit=true, got %+v", completedRecords[1])
	}
	phases1, ok := completedRecords[1]["phases_ms"].(map[string]any)
	if !ok || phases1["tables"] == nil {
		t.Fatalf("expected phases_ms on sync_completed, got %+v", completedRecords[1])
	}
	if completedRecords[0]["payload_bytes"] != float64(len(symbolBytes)+len(groupBytes)) {
		t.Fatalf("expected payload_bytes=%d, got %+v", len(symbolBytes)+len(groupBytes), completedRecords[0]["payload_bytes"])
	}
	if failedRecord == nil || failedRecord["net_err_class"] != "read_timeout" {
		t.Fatalf("expected sync_failed with net_err_class=read_timeout, got %+v", failedRecord)
	}

	counts := engine.Health().NetErrorCounts(account.ID, endpoint.ID)
	if counts["read_timeout"] < 1 {
		t.Fatalf("expected health tracker to record read_timeout count, got %+v", counts)
	}
	ranked := engine.Health().RankCandidates(account.ID, []string{endpoint.ID})
	if len(ranked) != 1 || ranked[0].LastNetErrClass != "read_timeout" {
		t.Fatalf("expected RankedEndpoint.LastNetErrClass=read_timeout, got %+v", ranked)
	}

	phaseMu.Lock()
	phaseCount := len(observedPhases)
	phaseMu.Unlock()
	if phaseCount < 5 {
		t.Fatalf("expected PhaseObserver to receive >=5 events, got %d", phaseCount)
	}
}

func TestCrossModuleMT5MarketCacheHistoryPhaseAndErrorDetail(t *testing.T) {
	f := testutil.New(t, false)
	ctx := t.Context()
	server, endpoint, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol: "mt5", BrokerName: "Synthetic MT5 Broker", ServerName: "Synthetic-MT5-Wiring",
		IPAddress: "203.0.113.9", Port: 2085, TimeZone: "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Accounts.Review(ctx, endpoint.ID, accounts.ReviewInput{
		EvidenceRef: "synthetic mt5 wiring", EvidenceSHA256: strings.Repeat("cd", 32), AcceptRisk: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Accounts.ConfirmServerTime(ctx, server.ID, accounts.ServerTimeInput{
		TimeZone: "UTC", Confirm: true, EvidenceRef: "synthetic-mt5-wiring",
	}); err != nil {
		t.Fatal(err)
	}
	account, err := f.Accounts.CreateAccount(ctx, accounts.AccountInput{
		ServerID: server.ID, EndpointID: endpoint.ID, Login: 7_000_000_123,
		Label: "Synthetic MT5 Wiring", Password: "synthetic-investor-password",
		ConfirmedCurrency: "USD", ConfirmUnit: true, SyncEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	var snapCalls atomic.Int32
	var histCalls atomic.Int32
	var sawCachedDescriptor atomic.Bool

	var engine *syncer.Engine
	engine = syncer.New(f.Accounts, nil, syncer.Options{
		Interval: time.Hour,
		Logger:   logger,
		FetchMT5WithOptions: func(ctx context.Context, cfg mt5.Config, opts mt5.SnapshotOptions) (mt5.Result, error) {
			n := snapCalls.Add(1)
			if opts.Cache == nil || opts.Cache != engine.MT5MarketCache(server.ID, endpoint.ID) {
				t.Error("expected per-(server_id, endpoint_id) mt5.MarketCache")
			}
			if opts.OnPhase == nil {
				t.Error("expected mt5.SnapshotOptions.OnPhase")
			}
			res := testutil.MT5Snapshot()
			if n == 1 {
				opts.Cache.SetDescriptor([]byte{1, 2, 3, 4})
				opts.OnPhase(mt5.SnapshotPhaseEvent{
					Phase: mt5.SnapshotAccountSync, Duration: 18 * time.Millisecond,
					CatalogMode: mt5.CatalogModeFull, PayloadBytes: 4096, PositionsCount: len(res.Positions),
				})
				res.CatalogMode = mt5.CatalogModeFull
				res.PayloadBytes = 4096
				return res, nil
			}
			if len(opts.Cache.Descriptor()) > 0 {
				sawCachedDescriptor.Store(true)
			}
			opts.OnPhase(mt5.SnapshotPhaseEvent{
				Phase: mt5.SnapshotAccountSync, Duration: 4 * time.Millisecond,
				CatalogMode: mt5.CatalogModeCached, PayloadBytes: 256, PositionsCount: len(res.Positions),
			})
			res.CatalogMode = mt5.CatalogModeCached
			res.PayloadBytes = 256
			return res, nil
		},
		FetchMT5HistoryWithOpts: func(ctx context.Context, cfg mt5.Config, window mt5.HistoryRange, opts mt5.HistoryOptions) (mt5.HistoryResult, error) {
			histCalls.Add(1)
			histErr := &mt5.HistoryError{
				Phase:       mt5.HistoryDeals,
				NetErrClass: mt5.NetErrProtocolMismatch,
				Detail:      "deals_cache_only_mode",
				Err:         mt5.ErrProtocol,
			}
			if opts.OnPhaseEvent != nil {
				opts.OnPhaseEvent(mt5.HistoryPhaseEvent{
					Phase:        mt5.HistoryDeals,
					Duration:     22 * time.Millisecond,
					PayloadBytes: 512,
					NetErrClass:  mt5.NetErrProtocolMismatch,
					Detail:       "deals_cache_only_mode",
					Err:          histErr,
				})
			}
			return mt5.HistoryResult{}, histErr
		},
	})

	startEngine(t, engine)

	// Wait for 1st MT5 snapshot (full catalog) then request 2nd (cached catalog).
	eventually(t, func() bool {
		return snapCalls.Load() >= 1 && strings.Count(output.String(), `"msg":"sync_completed"`) >= 1
	})
	if err := f.Accounts.RequestSync(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return snapCalls.Load() >= 2 && strings.Count(output.String(), `"msg":"sync_completed"`) >= 2
	})
	if !sawCachedDescriptor.Load() {
		t.Fatal("expected 2nd MT5 snapshot to reuse MarketCache descriptor")
	}

	// Trigger MT5 history sync to verify OnPhaseEvent + ErrorDetail logging.
	if err := f.Accounts.RequestHistory(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	engine.Wake()
	eventually(t, func() bool {
		return histCalls.Load() >= 1 && strings.Contains(output.String(), `"msg":"history_sync_failed"`)
	})

	records := decodeLogs(t, output.Bytes())
	var syncCompleted []map[string]any
	var histPhase, histFailed map[string]any
	for _, rec := range records {
		switch rec["msg"] {
		case "sync_completed":
			syncCompleted = append(syncCompleted, rec)
		case "mt5_history_phase":
			histPhase = rec
		case "history_sync_failed":
			histFailed = rec
		}
	}
	if len(syncCompleted) < 2 {
		t.Fatalf("expected >=2 MT5 sync_completed logs, got %d", len(syncCompleted))
	}
	if syncCompleted[0]["catalog_mode"] != "full" || syncCompleted[1]["catalog_mode"] != "cached" {
		t.Fatalf("unexpected catalog_mode sequence: %+v vs %+v", syncCompleted[0], syncCompleted[1])
	}
	if syncCompleted[1]["cache_hit"] != true {
		t.Fatalf("expected 2nd MT5 snapshot cache_hit=true, got %+v", syncCompleted[1])
	}
	if histPhase == nil || histPhase["net_err_class"] != "protocol_mismatch" || histPhase["detail"] != "deals_cache_only_mode" {
		t.Fatalf("expected mt5_history_phase with net_err_class and detail, got %+v", histPhase)
	}
	if histFailed == nil || histFailed["net_err_class"] != "protocol_mismatch" || histFailed["detail"] != "deals_cache_only_mode" {
		t.Fatalf("expected history_sync_failed with net_err_class and detail, got %+v", histFailed)
	}
}

func TestCrossModuleDefaultStorageClassifierWiring(t *testing.T) {
	// Verify syncer's default storage error classifier delegates directly to storage.ClassifyError/IsTransientError.
	cases := []struct {
		err       error
		wantClass string
		transient bool
	}{
		{errors.New("SQLITE_BUSY: database is locked"), storage.ErrClassSQLiteBusy, true},
		{context.DeadlineExceeded, storage.ErrClassDeadlineExceeded, true},
		{context.Canceled, storage.ErrClassCanceled, false},
		{storage.ErrClosed, storage.ErrClassClosed, false},
		{errors.New("database or disk is full"), storage.ErrClassDiskFull, false},
		{errors.New("database disk image is malformed"), storage.ErrClassCorrupt, false},
	}
	for _, tc := range cases {
		gotClass := syncer.DefaultClassifyStorageError(tc.err)
		if gotClass != tc.wantClass || gotClass != storage.ClassifyError(tc.err) {
			t.Fatalf("DefaultClassifyStorageError(%v) = %q, storage = %q, want %q",
				tc.err, gotClass, storage.ClassifyError(tc.err), tc.wantClass)
		}
		gotTransient := syncer.DefaultIsTransientStorageError(tc.err)
		if gotTransient != tc.transient || gotTransient != storage.IsTransientError(tc.err) {
			t.Fatalf("DefaultIsTransientStorageError(%v) = %v, storage = %v, want %v",
				tc.err, gotTransient, storage.IsTransientError(tc.err), tc.transient)
		}
	}
}

func TestCrossModuleSSEWithServerWriteTimeoutAndResponseLogUnwrap(t *testing.T) {
	f := testutil.New(t, true)
	ctx := t.Context()
	server, endpoint := f.Server(t, "Synthetic-SSE-WriteTimeout")
	account := f.Account(t, server, endpoint, 8302, "USD")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	origin := fmt.Sprintf("http://%s", listener.Addr().String())

	var output syncBuffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	apiHandler, err := httpapi.New(f.Auth, f.Accounts, noopScheduler{}, httpapi.Config{
		Origin:                  origin,
		DevelopmentHTTP:         true,
		Logger:                  logger,
		StreamHeartbeatInterval: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Intentionally configure a short WriteTimeout (150ms) matching production http.Server structure.
	// The SSE handler must clear the write deadline through responseLog.Unwrap() so streams survive.
	httpSrv := &http.Server{
		Handler:           apiHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      150 * time.Millisecond,
		IdleTimeout:       60 * time.Second,
	}
	go func() { _ = httpSrv.Serve(listener) }()
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	})

	token, _, err := f.Auth.Login(ctx, testutil.Password)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{}

	streamCtx, cancelStream := context.WithTimeout(ctx, 2*time.Second)
	defer cancelStream()
	streamReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, origin+"/api/accounts/"+account.ID+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamReq.Header.Set("Origin", origin)
	streamReq.AddCookie(&http.Cookie{Name: "portexa_dev", Value: token})
	streamResp, err := client.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", streamResp.StatusCode)
	}

	// Publish a live update well AFTER WriteTimeout (150ms) has elapsed.
	postTimeoutPublished := make(chan struct{})
	go func() {
		time.Sleep(240 * time.Millisecond)
		now := time.Now()
		snap, pos, convErr := syncer.Convert(accounts.Job{
			Account: account,
			Run:     storage.SyncRun{ID: storage.NewID(), AccountID: account.ID, EndpointID: endpoint.ID},
		}, testutil.Result("USD"), now.UnixMilli()-10, now.UnixMilli())
		if convErr == nil {
			state := accounts.BuildLiveState(account, "mt4", endpoint.ID, 1, snap, pos, false, 60*time.Second, 2500, false)
			f.Accounts.LiveHub().Publish(state)
		}
		close(postTimeoutPublished)
	}()

	reader := bufio.NewReader(streamResp.Body)
	var positionsEvents, heartbeatEvents int
	var gotPostTimeoutPosition bool
	started := time.Now()
	var currentEvent string
	for time.Since(started) < 1500*time.Millisecond {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("SSE stream broke prematurely after %v: %v (positions=%d, heartbeats=%d)",
				time.Since(started), readErr, positionsEvents, heartbeatEvents)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "event: ") {
			currentEvent = strings.TrimPrefix(line, "event: ")
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			switch currentEvent {
			case "positions":
				positionsEvents++
				var decoded map[string]any
				if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
					t.Fatalf("invalid positions SSE payload: %v", err)
				}
				if time.Since(started) >= 220*time.Millisecond {
					gotPostTimeoutPosition = true
				}
			case "heartbeat":
				heartbeatEvents++
			}
			currentEvent = ""
			if gotPostTimeoutPosition && heartbeatEvents >= 2 {
				break
			}
		}
	}
	<-postTimeoutPublished
	if !gotPostTimeoutPosition || heartbeatEvents < 2 {
		t.Fatalf("SSE did not survive past WriteTimeout (150ms): postTimeout=%v positions=%d heartbeats=%d",
			gotPostTimeoutPosition, positionsEvents, heartbeatEvents)
	}

	cancelStream()
	streamResp.Body.Close()

	// Verify responseLog recorded the SSE request cleanly upon disconnect.
	eventually(t, func() bool {
		return strings.Contains(output.String(), `"route":"GET /api/accounts/{id}/stream"`)
	})
	records := decodeLogs(t, output.Bytes())
	var sseLog map[string]any
	for _, rec := range records {
		if rec["route"] == "GET /api/accounts/{id}/stream" {
			sseLog = rec
			break
		}
	}
	if sseLog == nil || sseLog["status"] != float64(http.StatusOK) || sseLog["level"] != "INFO" {
		t.Fatalf("unexpected SSE http_request log: %+v", sseLog)
	}
}
