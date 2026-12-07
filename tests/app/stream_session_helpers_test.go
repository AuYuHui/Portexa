package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
	"portexa/tests/testutil"
)

type fakeMT4Session struct {
	mu            sync.Mutex
	snapshot      mt4.Result
	conversionMap map[string][]string
	subscribed    [][]string
	events        chan mt4.StreamEvent
	closed        bool
	closeCount    int
	err           error
	openedAt      time.Time
	ticksReceived uint64
	tradeUpdates  uint64
	onSubscribe   func(symbols []string)
}

func newFakeMT4Session(initial mt4.Result) *fakeMT4Session {
	return &fakeMT4Session{
		snapshot:      initial,
		conversionMap: map[string][]string{},
		events:        make(chan mt4.StreamEvent, 32),
		openedAt:      time.Now(),
	}
}

func (f *fakeMT4Session) Subscribe(_ context.Context, symbols []string) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return errors.New("session closed")
	}
	cp := slices.Clone(symbols)
	f.subscribed = append(f.subscribed, cp)
	cb := f.onSubscribe
	f.mu.Unlock()
	if cb != nil {
		cb(cp)
	}
	return nil
}

func (f *fakeMT4Session) ConversionSymbols(symbols []string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range symbols {
		out = append(out, s)
		out = append(out, f.conversionMap[s]...)
	}
	return out
}

func (f *fakeMT4Session) Snapshot() mt4.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.snapshot
	cp.Trades = slices.Clone(f.snapshot.Trades)
	return cp
}

func (f *fakeMT4Session) Events() <-chan mt4.StreamEvent { return f.events }

func (f *fakeMT4Session) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fakeMT4Session) Health() mt4.SessionHealth {
	f.mu.Lock()
	defer f.mu.Unlock()
	return mt4.SessionHealth{
		Connected:     !f.closed,
		OpenedAt:      f.openedAt,
		Uptime:        time.Since(f.openedAt),
		TicksReceived: f.ticksReceived,
		TradeUpdates:  f.tradeUpdates,
	}
}

func (f *fakeMT4Session) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCount++
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	return nil
}

func (f *fakeMT4Session) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeMT4Session) subscribeHistory() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.subscribed))
	for i, s := range f.subscribed {
		out[i] = slices.Clone(s)
	}
	return out
}

func (f *fakeMT4Session) pushTick(next mt4.Result, symbol string, bid, ask float64) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.snapshot = next
	f.ticksReceived++
	ch := f.events
	f.mu.Unlock()
	ch <- mt4.StreamEvent{
		Type:       mt4.EventTick,
		ReceivedAt: time.Now(),
		Ticks:      []mt4.Quote{{Symbol: symbol, Bid: bid, Ask: ask}},
	}
}

func (f *fakeMT4Session) pushTrade(next mt4.Result, trade mt4.Trade) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.snapshot = next
	f.tradeUpdates++
	ch := f.events
	f.mu.Unlock()
	ch <- mt4.StreamEvent{
		Type:         mt4.EventTrade,
		ReceivedAt:   time.Now(),
		TradeUpdates: []mt4.TradeUpdate{{Action: 0, Trade: trade}},
	}
}

func (f *fakeMT4Session) disconnect(err error, netClass mt4.NetErrClass) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.err = err
	ch := f.events
	f.mu.Unlock()
	ch <- mt4.StreamEvent{
		Type:        mt4.EventDisconnected,
		ReceivedAt:  time.Now(),
		NetErrClass: netClass,
		Err:         err,
	}
}

type fakeMT5Session struct {
	mu           sync.Mutex
	snapshot     mt5.Result
	subscribed   [][]string
	events       chan mt5.StreamEvent
	closed       bool
	closeCount   int
	err          error
	openedAt     time.Time
	fetchHistory func(ctx context.Context, window mt5.HistoryRange) (mt5.HistoryResult, error)
}

func newFakeMT5Session(initial mt5.Result) *fakeMT5Session {
	return &fakeMT5Session{
		snapshot: initial,
		events:   make(chan mt5.StreamEvent, 32),
		openedAt: time.Now(),
	}
}

func (f *fakeMT5Session) Subscribe(_ context.Context, symbols []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("session closed")
	}
	f.subscribed = append(f.subscribed, slices.Clone(symbols))
	return nil
}

func (f *fakeMT5Session) Snapshot() mt5.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.snapshot
	cp.Positions = slices.Clone(f.snapshot.Positions)
	cp.Orders = slices.Clone(f.snapshot.Orders)
	return cp
}

func (f *fakeMT5Session) Events() <-chan mt5.StreamEvent { return f.events }

func (f *fakeMT5Session) FetchHistory(ctx context.Context, window mt5.HistoryRange) (mt5.HistoryResult, error) {
	f.mu.Lock()
	fn := f.fetchHistory
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return mt5.HistoryResult{}, mt5.ErrConnection
	}
	if fn != nil {
		return fn(ctx, window)
	}
	return mt5.HistoryResult{}, errors.New("no history handler")
}

func (f *fakeMT5Session) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fakeMT5Session) Health() mt5.SessionHealth {
	f.mu.Lock()
	defer f.mu.Unlock()
	return mt5.SessionHealth{
		Connected: !f.closed,
		OpenedAt:  f.openedAt,
		Uptime:    time.Since(f.openedAt),
	}
}

func (f *fakeMT5Session) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCount++
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	return nil
}

func (f *fakeMT5Session) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeMT5Session) pushTick(next mt5.Result, symbol string, bid, ask float64, needsResync bool) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.snapshot = next
	ch := f.events
	f.mu.Unlock()
	ch <- mt5.StreamEvent{
		Type:        mt5.EventTick,
		ReceivedAt:  time.Now(),
		Ticks:       []mt5.Tick{{Symbol: symbol, Bid: bid, Ask: ask, HasBid: true, HasAsk: true}},
		NeedsResync: needsResync,
	}
}

func (f *fakeMT5Session) disconnect(err error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.err = err
	ch := f.events
	f.mu.Unlock()
	ch <- mt5.StreamEvent{
		Type:        mt5.EventDisconnected,
		ReceivedAt:  time.Now(),
		NetErrClass: mt5.NetErrConnReset,
		Err:         err,
	}
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedLogBuffer) Records() []map[string]any {
	raw := b.String()
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err == nil {
			out = append(out, rec)
		}
	}
	return out
}

func createSyntheticMT5Account(t *testing.T, f testutil.Fixture, login uint64) (storage.Server, storage.Endpoint, storage.Account) {
	t.Helper()
	ctx := t.Context()
	server, endpoint, err := f.Accounts.CreateServer(ctx, accounts.ServerInput{
		Protocol:   "mt5",
		BrokerName: "Synthetic Broker",
		ServerName: "Synthetic-MT5-Stream",
		IPAddress:  "203.0.113.9",
		Port:       2085,
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Accounts.Review(ctx, endpoint.ID, accounts.ReviewInput{
		EvidenceRef:    "synthetic stream verification",
		EvidenceSHA256: strings.Repeat("cd", 32),
		AcceptRisk:     true,
	}); err != nil {
		t.Fatal(err)
	}
	acc, err := f.Accounts.CreateAccount(ctx, accounts.AccountInput{
		ServerID:          server.ID,
		EndpointID:        endpoint.ID,
		Login:             login,
		Label:             "Synthetic MT5 Stream",
		Password:          "synthetic-stream-secret-pw",
		ConfirmedCurrency: "USD",
		ConfirmUnit:       true,
		SyncEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server, endpoint, acc
}

func seedMT5Snapshot(t *testing.T, f testutil.Fixture, accountID string, balance float64) {
	t.Helper()
	now := time.Now()
	job, err := f.Accounts.Claim(t.Context(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	res := makeMT5ResultWithPositions(balance, nil)
	snap := storage.Snapshot{
		ID:             storage.NewID(),
		AccountID:      accountID,
		SyncRunID:      job.Run.ID,
		ObservedFromMS: now.UnixMilli() - 20,
		ObservedToMS:   now.UnixMilli(),
		NativeCurrency: res.Account.Currency,
		UnitRevision:   job.Account.UnitRevision,
		Balance:        decimal.NewFromFloat(balance),
		Equity:         decimal.NewFromFloat(balance),
		Leverage:       res.Account.Leverage,
	}
	if err := f.Accounts.Publish(t.Context(), job, snap, nil, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func makeMT4ResultWithTrades(balance float64, trades []mt4.Trade) mt4.Result {
	res := testutil.Result("USD")
	res.Account.Balance = balance
	res.Account.Credit = 0
	floating := 0.0
	for _, tr := range trades {
		if tr.Command <= 1 {
			floating += tr.Profit + tr.Commission + tr.Swap + tr.Taxes
		}
	}
	res.Account.Equity = balance + floating
	res.Trades = trades
	return res
}

func makeMT5ResultWithPositions(balance float64, positions []mt5.Position) mt5.Result {
	res := testutil.MT5Snapshot()
	res.Account.Balance = balance
	res.Account.Credit = 0
	res.Account.Margin = 50
	res.Account.MarginAvailable = true
	res.Orders = nil
	res.Positions = positions
	return res
}
