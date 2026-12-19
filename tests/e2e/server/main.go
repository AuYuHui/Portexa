// Synthetic browser fixture. This executable never calls the production SDK.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/auth"
	"portexa/internal/discovery"
	"portexa/internal/httpapi"
	"portexa/internal/storage"
	"portexa/internal/syncer"
	"portexa/internal/vault"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	listen := flag.String("listen", "127.0.0.1:18080", "synthetic browser fixture listen address")
	webDir := flag.String("web", ".local/web", "synthetic browser fixture static files")
	automaticTime := flag.Bool("automatic-time", false, "use a synthetic server matching a published calendar")
	tradeClock := flag.Bool("trade-clock", false, "calibrate an unknown synthetic server using newly closed trades")
	assetTrends := flag.Bool("asset-trends", false, "seed synthetic asset history and membership changes")
	analyticsMode := flag.Bool("analytics", false, "seed reconciled synthetic performance evidence without starting collection")
	marketRestMode := flag.Bool("market-rest", false, "seed verified synthetic weekend sampling without starting collection")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	dir, err := os.MkdirTemp("", "portexa-e2e-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	store, err := storage.Open(filepath.Join(dir, "db", "portexa.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	key, err := vault.New([]byte(strings.Repeat("e", 32)))
	if err != nil {
		return err
	}
	service := accounts.New(store, key, func(ip string) bool { return ip == "203.0.113.9" || ip == "203.0.113.10" })
	service.Prober = func(_ context.Context, target accounts.EndpointProbeTarget) accounts.EndpointProbeOutcome {
		if target.IPAddress == "203.0.113.10" {
			return accounts.EndpointProbeOutcome{LatencyMS: 12, ErrorCode: "conn_refused"}
		}
		return accounts.EndpointProbeOutcome{OK: true, LatencyMS: 7}
	}
	authService := auth.New(store, auth.Options{})
	if err = authService.Initialize(ctx, testutil.Password); err != nil {
		return err
	}
	fetch := func(ctx context.Context, config mt4.Config, options mt4.Options) (mt4.Result, error) {
		select {
		case <-time.After(120 * time.Millisecond):
		case <-ctx.Done():
			return mt4.Result{}, ctx.Err()
		}
		var account storage.Account
		if err := store.Read.WithContext(ctx).First(&account, "login = ?", config.Login).Error; err != nil {
			return mt4.Result{}, err
		}
		currency := "USD"
		if account.Currency != nil {
			currency = *account.Currency
		}
		result := testutil.Result(currency)
		result.Account.Margin, result.Account.MarginAvailable = 250, true
		if options.History != nil {
			result.HistoryRead, result.HistoryComplete = true, true
			result.HistoryCovered = []mt4.HistoryRange{*options.History}
			result.History = syntheticHistory(*options.History)
		}
		return result, nil
	}
	brokerName, serverName := "Synthetic Markets", "Synthetic-Live01"
	if *automaticTime {
		brokerName, serverName = "D Prime Vanuatu Limited", "DPrimeVU-Demo 999"
	}
	server, endpoint, err := service.CreateServer(ctx, accounts.ServerInput{BrokerName: brokerName, ServerName: serverName, IPAddress: "203.0.113.9", Port: 443, TimeZone: "Europe/Helsinki"})
	if err != nil {
		return err
	}
	endpoint, err = service.Review(ctx, endpoint.ID, accounts.ReviewInput{EvidenceRef: "synthetic-fixture", EvidenceSHA256: strings.Repeat("ab", 32), AcceptRisk: true})
	if err != nil {
		return err
	}
	for i, label := range []string{"稳健策略 · 美元", "美分账户 · 多策略", "欧元观察账户", "备用账户 · 已暂停", "新接入 · 等待采集"} {
		currency := []string{"USD", "USC", "EUR", "USD", "USD"}[i]
		account, err := service.CreateAccount(ctx, accounts.AccountInput{ServerID: server.ID, EndpointID: endpoint.ID, Login: uint64(100101 + i), Label: label, Password: testutil.InvestorPassword, ConfirmedCurrency: currency, ConfirmUnit: true, SyncEnabled: true})
		if err != nil {
			return err
		}
		if i < 4 {
			job, err := service.Claim(ctx, account.ID)
			if err != nil {
				return err
			}
			result := testutil.Result(currency)
			result.Account.Balance = []float64{12450.5, 824500, 3500, 6200}[i]
			result.Account.Credit = 0
			result.Account.Margin, result.Account.MarginAvailable = []float64{250, 80000, 500, 0}[i], true
			result.Trades[0].Profit = []float64{122.32, 3150.75, 55.42, 0.22}[i]
			result.Account.Equity = result.Account.Balance + result.Trades[0].NetProfit()
			stamp := time.Now().UnixMilli() - int64(i*1300)
			if i == 3 {
				stamp -= 5 * 60 * 1000
			}
			snapshot, positions, err := syncer.Convert(job, result, stamp-450, stamp)
			if err != nil {
				return err
			}
			if err = service.Publish(ctx, job, snapshot, positions, time.Now().Add(time.Hour).UnixMilli()); err != nil {
				return err
			}
		}
		if i >= 3 {
			enabled := false
			if err = service.UpdateAccount(ctx, account.ID, accounts.AccountPatch{SyncEnabled: &enabled}); err != nil {
				return err
			}
		}
	}
	if *assetTrends {
		if err := seedAssetTrends(ctx, service); err != nil {
			return err
		}
	}
	if *analyticsMode {
		if err := seedAnalytics(ctx, service); err != nil {
			return err
		}
	}
	if *marketRestMode {
		if err := seedMarketRest(ctx, service); err != nil {
			return err
		}
	}
	if *tradeClock {
		if err := seedTradeClock(ctx, service); err != nil {
			return err
		}
	}
	mt5Deals := testutil.MT5Deals(time.Now().UTC().Truncate(24 * time.Hour))
	engine := syncer.New(service, fetch, syncer.Options{
		Interval: time.Hour,
		FetchMT5: func(context.Context, mt5.Config) (mt5.Result, error) {
			return testutil.MT5Snapshot(), nil
		},
		FetchMT5History: func(_ context.Context, _ mt5.Config, window mt5.HistoryRange) (mt5.HistoryResult, error) {
			return testutil.MT5History(window, mt5Deals), nil
		},
	})
	directory := discovery.New(discovery.Options{AllowTarget: service.AllowTarget, Fetch: func(ctx context.Context, query string) ([]byte, error) {
		result := []map[string]any{}
		if strings.Contains(strings.ToLower(query), "directory") {
			result = append(result, map[string]any{"company": "Synthetic Directory Broker", "results": []map[string]any{{"name": "Synthetic-DirectoryLive", "access": []string{"203.0.113.9:443", "203.0.113.10:443"}, "is_demo": false}}})
		}
		return json.Marshal(map[string]any{"result": result})
	}, FetchMT5: func(_ context.Context, query string) ([]byte, error) {
		if strings.Contains(strings.ToLower(query), "directory") {
			return []byte(`[{"companyName":"Synthetic MT5 Directory","results":[{"name":"Synthetic-MT5DirectoryLive","access":["203.0.113.9:2085"]}]}]`), nil
		}
		return []byte(`[]`), nil
	}})
	handler, err := httpapi.New(authService, service, engine, httpapi.Config{Origin: "http://" + *listen, DevelopmentHTTP: true, Static: os.DirFS(*webDir), Directory: directory})
	if err != nil {
		return err
	}
	httpServer := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() {
		if *analyticsMode || *marketRestMode {
			<-ctx.Done()
			done <- nil
		} else {
			done <- engine.Run(ctx)
		}
	}()
	go func() { <-ctx.Done(); _ = httpServer.Close() }()
	fmt.Println("Synthetic browser fixture on", *listen)
	err = httpServer.ListenAndServe()
	cancel()
	engineErr := <-done
	if err == http.ErrServerClosed {
		err = nil
	}
	if err != nil {
		return err
	}
	return engineErr
}
