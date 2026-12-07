package accounts

import (
	"runtime"
	"slices"
	"sort"
	"sync"
	"time"
	"weak"

	"github.com/shopspring/decimal"
	"portexa/internal/storage"
)

const (
	StreamModeRealtime   = "realtime"
	StreamModeMarketRest = "market_rest"
	StreamModePaused     = "paused"
	StreamModeDegraded   = "degraded"
)

// LiveState holds the latest in-memory snapshot and metadata for one account.
// It never stores credentials or network endpoint addresses.
type LiveState struct {
	AccountID        string
	Protocol         string
	ConfigVersion    int64
	EndpointID       string
	EndpointRevision int64
	Currency         string
	ObservedFromMS   int64
	ObservedToMS     int64
	HasSnapshot      bool
	SyncEnabled      bool
	SyncState        string
	Stale            bool
	StaleAfter       time.Duration
	MarketRest       bool
	Balance          *decimal.Decimal
	Credit           *decimal.Decimal
	Equity           *decimal.Decimal
	Margin           *decimal.Decimal
	FloatingProfit   *decimal.Decimal
	Positions        []PositionView
	StreamMode       string
	CadenceMS        int64
	Persisted        bool
	Seq              uint64
	UpdatedAt        time.Time
}

// LiveStatusEvent describes a stream mode or account state transition without a new snapshot.
type LiveStatusEvent struct {
	AccountID    string `json:"account_id"`
	StreamMode   string `json:"stream_mode"`
	SyncEnabled  bool   `json:"sync_enabled"`
	SyncState    string `json:"sync_state"`
	MarketRest   bool   `json:"market_rest"`
	Stale        bool   `json:"stale"`
	CadenceMS    int64  `json:"cadence_ms"`
	ServerTimeMS int64  `json:"server_time_ms"`
}

// LiveStreamError is sent as a terminal event before closing an SSE connection.
type LiveStreamError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// LiveEvent is delivered to SSE subscribers through LiveHub.
type LiveEvent struct {
	Kind        string
	Seq         uint64
	State       *LiveState
	Status      *LiveStatusEvent
	StreamError *LiveStreamError
}

type liveSubscriber struct {
	id uint64
	ch chan LiveEvent
}

// LiveHub tracks active account stream subscribers and broadcasts in-memory snapshots.
type LiveHub struct {
	mu                 sync.RWMutex
	nextSubID          uint64
	nextSeq            uint64
	subscribers        map[string]map[uint64]*liveSubscriber
	states             map[string]LiveState
	onSubscriberChange func(accountID string, count int)
}

func NewLiveHub() *LiveHub {
	return &LiveHub{
		subscribers: make(map[string]map[uint64]*liveSubscriber),
		states:      make(map[string]LiveState),
	}
}

var serviceLiveHubs sync.Map

// LiveHub returns the lazily-initialized in-memory real-time hub bound to this Service.
func (s *Service) LiveHub() *LiveHub {
	key := weak.Make(s)
	if hub, ok := serviceLiveHubs.Load(key); ok {
		return hub.(*LiveHub)
	}
	created := NewLiveHub()
	actual, loaded := serviceLiveHubs.LoadOrStore(key, created)
	if !loaded {
		runtime.AddCleanup(s, func(k weak.Pointer[Service]) {
			serviceLiveHubs.Delete(k)
		}, key)
	}
	return actual.(*LiveHub)
}

// SetOnSubscriberChange registers a callback invoked whenever an account's
// subscriber count changes (e.g. 0->1 wakes high-frequency collection).
func (h *LiveHub) SetOnSubscriberChange(fn func(accountID string, count int)) {
	h.mu.Lock()
	h.onSubscriberChange = fn
	h.mu.Unlock()
}

// Subscribe registers a listener for accountID and returns a buffered event
// channel plus an idempotent unsubscribe function.
func (h *LiveHub) Subscribe(accountID string) (<-chan LiveEvent, func()) {
	h.mu.Lock()
	h.nextSubID++
	subID := h.nextSubID
	sub := &liveSubscriber{id: subID, ch: make(chan LiveEvent, 8)}
	group := h.subscribers[accountID]
	if group == nil {
		group = make(map[uint64]*liveSubscriber)
		h.subscribers[accountID] = group
	}
	group[subID] = sub
	count := len(group)
	cb := h.onSubscriberChange
	h.mu.Unlock()

	if cb != nil {
		cb(accountID, count)
	}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			var remaining int
			if g := h.subscribers[accountID]; g != nil {
				delete(g, subID)
				remaining = len(g)
				if remaining == 0 {
					delete(h.subscribers, accountID)
				}
			}
			cb := h.onSubscriberChange
			h.mu.Unlock()
			if cb != nil {
				cb(accountID, remaining)
			}
		})
	}
	return sub.ch, unsubscribe
}

func (h *LiveHub) SubscriberCount(accountID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subscribers[accountID])
}

func (h *LiveHub) TotalSubscribers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	total := 0
	for _, group := range h.subscribers {
		total += len(group)
	}
	return total
}

func (h *LiveHub) WatchedAccountIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ids := make([]string, 0, len(h.subscribers))
	for id, group := range h.subscribers {
		if len(group) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Latest returns a shallow copy of the latest cached in-memory state for accountID.
func (h *LiveHub) Latest(accountID string) (LiveState, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	state, ok := h.states[accountID]
	if !ok {
		return LiveState{}, false
	}
	state.Positions = slices.Clone(state.Positions)
	return state, true
}

// Publish stores the latest in-memory state and broadcasts a positions event to active subscribers.
func (h *LiveHub) Publish(state LiveState) uint64 {
	h.mu.Lock()
	h.nextSeq++
	state.Seq = h.nextSeq
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now()
	}
	stored := state
	stored.Positions = slices.Clone(state.Positions)
	h.states[state.AccountID] = stored

	targets := make([]*liveSubscriber, 0, len(h.subscribers[state.AccountID]))
	for _, sub := range h.subscribers[state.AccountID] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()

	if len(targets) == 0 {
		return state.Seq
	}
	ev := LiveEvent{Kind: "positions", Seq: state.Seq, State: &stored}
	for _, sub := range targets {
		deliverLatest(sub.ch, ev)
	}
	return state.Seq
}

// PublishStatus updates cached stream metadata and broadcasts a status transition event.
func (h *LiveHub) PublishStatus(status LiveStatusEvent) uint64 {
	h.mu.Lock()
	h.nextSeq++
	seq := h.nextSeq
	if existing, ok := h.states[status.AccountID]; ok {
		existing.StreamMode = status.StreamMode
		existing.SyncEnabled = status.SyncEnabled
		existing.SyncState = status.SyncState
		existing.MarketRest = status.MarketRest
		existing.Stale = status.Stale
		existing.CadenceMS = status.CadenceMS
		existing.Seq = seq
		h.states[status.AccountID] = existing
	}
	targets := make([]*liveSubscriber, 0, len(h.subscribers[status.AccountID]))
	for _, sub := range h.subscribers[status.AccountID] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()

	if len(targets) == 0 {
		return seq
	}
	copyStatus := status
	ev := LiveEvent{Kind: "status", Seq: seq, Status: &copyStatus}
	for _, sub := range targets {
		deliverLatest(sub.ch, ev)
	}
	return seq
}

// CloseAccount drops cached state and notifies subscribers with a terminal stream_error event.
func (h *LiveHub) CloseAccount(accountID, code, message string) {
	h.mu.Lock()
	delete(h.states, accountID)
	targets := make([]*liveSubscriber, 0, len(h.subscribers[accountID]))
	for _, sub := range h.subscribers[accountID] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	ev := LiveEvent{
		Kind:        "stream_error",
		StreamError: &LiveStreamError{Code: code, Message: message},
	}
	for _, sub := range targets {
		deliverLatest(sub.ch, ev)
	}
}

// ClearAccount removes in-memory cached state for an account (e.g. after config change).
func (h *LiveHub) ClearAccount(accountID string) {
	h.mu.Lock()
	delete(h.states, accountID)
	h.mu.Unlock()
}

// MaxFreshnessLagMS returns the worst observed freshness lag across watched realtime accounts.
func (h *LiveHub) MaxFreshnessLagMS(now time.Time) int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	nowMS := now.UnixMilli()
	var worst int64
	for accountID, group := range h.subscribers {
		if len(group) == 0 {
			continue
		}
		state, ok := h.states[accountID]
		if !ok || !state.HasSnapshot || !state.SyncEnabled || state.MarketRest {
			continue
		}
		lag := nowMS - state.ObservedToMS
		if lag > worst {
			worst = lag
		}
	}
	return worst
}

func deliverLatest(ch chan LiveEvent, ev LiveEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	// Channel full: drop oldest unread event so slow clients never stall collectors.
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- ev:
	default:
	}
}

// BuildPositionViews converts storage positions into sorted PositionView items.
func BuildPositionViews(positions []storage.Position) []PositionView {
	views := make([]PositionView, 0, len(positions))
	for _, p := range positions {
		views = append(views, PositionView{
			Position:  p,
			NetProfit: p.NetProfit(),
			Lots:      p.Lots(),
		})
	}
	return views
}

// ProjectLivePositions formats an in-memory LiveState into a filtered LivePositions payload.
func ProjectLivePositions(state LiveState, filter PositionFilter, now time.Time) LivePositions {
	stale := state.Stale
	if state.HasSnapshot && state.StaleAfter > 0 && !state.MarketRest {
		if now.UnixMilli()-state.ObservedToMS > state.StaleAfter.Milliseconds() {
			stale = true
		}
	}
	view := LivePositions{
		AccountID:   state.AccountID,
		Protocol:    state.Protocol,
		SyncEnabled: state.SyncEnabled,
		SyncState:   state.SyncState,
		Stale:       stale,
		MarketRest:  state.MarketRest,
		Symbols:     []string{},
		Items:       []PositionView{},
		StreamMode:  state.StreamMode,
		CadenceMS:   state.CadenceMS,
		Persisted:   state.Persisted,
	}
	if !state.HasSnapshot {
		return view
	}
	observed := state.ObservedToMS
	view.Currency = state.Currency
	view.ObservedToMS = &observed
	if state.FloatingProfit != nil {
		fp := *state.FloatingProfit
		view.FloatingNetProfit = &fp
	}
	if state.Balance != nil {
		b := *state.Balance
		view.Balance = &b
	}
	if state.Credit != nil {
		c := *state.Credit
		view.Credit = &c
	}
	if state.Equity != nil {
		e := *state.Equity
		view.Equity = &e
	}
	if state.Margin != nil {
		m := *state.Margin
		view.Margin = &m
	}
	applyPositionFilter(&view, state.Positions, filter)
	return view
}

func applyPositionFilter(view *LivePositions, positions []PositionView, filter PositionFilter) {
	total, subtotal := 0, decimal.Zero
	symbols := make(map[string]bool)
	for _, position := range positions {
		if position.Command != 0 && position.Command != 1 {
			continue
		}
		total++
		symbols[position.Symbol] = true
		if filter.Symbol != "" && filter.Symbol != position.Symbol ||
			filter.Side == "buy" && position.Command != 0 || filter.Side == "sell" && position.Command != 1 ||
			filter.LossOnly && !position.NetProfit.IsNegative() {
			continue
		}
		subtotal = subtotal.Add(position.NetProfit)
		view.Items = append(view.Items, position)
	}
	view.TotalCount, view.FilteredNetProfit = &total, &subtotal
	for symbol := range symbols {
		view.Symbols = append(view.Symbols, symbol)
	}
	sort.Strings(view.Symbols)
	sort.Slice(view.Items, func(i, j int) bool {
		a, b := view.Items[i], view.Items[j]
		if cmp := a.NetProfit.Cmp(b.NetProfit); cmp != 0 {
			return cmp < 0
		}
		return a.Ticket < b.Ticket
	})
}

func decimalPtr(value decimal.Decimal) *decimal.Decimal {
	v := value
	return &v
}

// DeriveStreamMode determines the frontend stream mode from account state.
func DeriveStreamMode(syncEnabled, marketRest, degraded bool) string {
	switch {
	case !syncEnabled:
		return StreamModePaused
	case marketRest:
		return StreamModeMarketRest
	case degraded:
		return StreamModeDegraded
	default:
		return StreamModeRealtime
	}
}
