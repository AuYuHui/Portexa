package accounts

import (
	"runtime"
	"sync"
	"time"
	"weak"

	"github.com/shopspring/decimal"
	"portexa/internal/storage"
)

type positionSignature struct {
	Command          int32
	Symbol           string
	OpenTimeWall     uint32
	VolumeHundredths int32
	ExactLots        string
	SL               string
	TP               string
}

type excursionBounds struct {
	Lowest  decimal.Decimal
	Highest decimal.Decimal
}

type persistedBaseline struct {
	ConfigVersion  int64
	UnitRevision   int64
	NativeCurrency string
	EndpointID     string
	ObservedToMS   int64
	Balance        decimal.Decimal
	Credit         decimal.Decimal
	Positions      map[int64]positionSignature
	Excursions     map[excursionKey]excursionBounds
	LastFailed     bool
}

// CoalesceInput captures the candidate real-time snapshot to decide whether it
// must be persisted to SQLite or can stay in-memory only.
type CoalesceInput struct {
	Account         storage.Account
	EndpointID      string
	Snapshot        storage.Snapshot
	Positions       []storage.Position
	IsMT5           bool
	PersistInterval time.Duration
	Now             time.Time
}

// WriteCoalescer tracks per-account persisted snapshot baselines and decides
// whether a high-frequency real-time sample needs a SQLite write.
type WriteCoalescer struct {
	mu        sync.Mutex
	baselines map[string]*persistedBaseline
}

func NewWriteCoalescer() *WriteCoalescer {
	return &WriteCoalescer{
		baselines: make(map[string]*persistedBaseline),
	}
}

var serviceCoalescers sync.Map

// Coalescer returns the lazily-initialized WriteCoalescer bound to this Service.
func (s *Service) Coalescer() *WriteCoalescer {
	key := weak.Make(s)
	if c, ok := serviceCoalescers.Load(key); ok {
		return c.(*WriteCoalescer)
	}
	created := NewWriteCoalescer()
	actual, loaded := serviceCoalescers.LoadOrStore(key, created)
	if !loaded {
		runtime.AddCleanup(s, func(k weak.Pointer[Service]) {
			serviceCoalescers.Delete(k)
		}, key)
	}
	return actual.(*WriteCoalescer)
}

// ShouldPersist evaluates whether the incoming sample must be written to SQLite.
// It returns (true, reason) when persistence is required or (false, "coalesced")
// when memory-only LiveHub broadcast is sufficient.
func (c *WriteCoalescer) ShouldPersist(in CoalesceInput) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if in.Account.CurrentSnapshotID == nil {
		return true, "initial"
	}
	base, ok := c.baselines[in.Account.ID]
	if !ok {
		return true, "initial"
	}
	if base.LastFailed || in.Account.FailureCount > 0 {
		return true, "recovered"
	}
	if base.ConfigVersion != in.Account.ConfigVersion || base.UnitRevision != in.Snapshot.UnitRevision {
		return true, "initial"
	}
	if in.EndpointID != "" && base.EndpointID != "" && in.EndpointID != base.EndpointID {
		return true, "endpoint_changed"
	}
	if base.NativeCurrency != in.Snapshot.NativeCurrency ||
		!base.Balance.Equal(in.Snapshot.Balance) ||
		!base.Credit.Equal(in.Snapshot.Credit) {
		return true, "funds_changed"
	}
	if positionsStructChanged(base.Positions, in.Positions) {
		return true, "positions_changed"
	}
	if excursionExtremeExpanded(base.Excursions, in.Positions, in.IsMT5) {
		return true, "excursion_new_extreme"
	}
	now := in.Now
	if now.IsZero() {
		now = time.UnixMilli(in.Snapshot.ObservedToMS)
	}
	interval := in.PersistInterval
	if interval <= 0 {
		interval = time.Minute
	}
	elapsedMS := in.Snapshot.ObservedToMS - base.ObservedToMS
	if elapsedMS >= interval.Milliseconds() {
		return true, "interval_elapsed"
	}
	start, end := dailyBoundaryWindow(now)
	if !now.Before(start) && now.Before(end) {
		boundaryInterval := min(interval, 30*time.Second)
		if elapsedMS >= boundaryInterval.Milliseconds() || crossedBeijingMidnight(base.ObservedToMS, in.Snapshot.ObservedToMS) {
			return true, "daily_boundary"
		}
	}
	return false, "coalesced"
}

// RecordPersisted updates the baseline after a snapshot is durably written to SQLite.
func (c *WriteCoalescer) RecordPersisted(account storage.Account, endpointID string, snapshot storage.Snapshot, positions []storage.Position, isMT5 bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	prev := c.baselines[account.ID]
	excursions := make(map[excursionKey]excursionBounds, len(positions))
	for _, p := range positions {
		key, net, ok := positionExcursionSample(p, isMT5)
		if !ok {
			continue
		}
		bounds := excursionBounds{Lowest: net, Highest: net}
		if prev != nil && prev.UnitRevision == snapshot.UnitRevision && prev.NativeCurrency == snapshot.NativeCurrency {
			if existing, found := prev.Excursions[key]; found {
				bounds = existing
				if net.LessThan(bounds.Lowest) {
					bounds.Lowest = net
				}
				if net.GreaterThan(bounds.Highest) {
					bounds.Highest = net
				}
			}
		}
		excursions[key] = bounds
	}
	c.baselines[account.ID] = &persistedBaseline{
		ConfigVersion:  account.ConfigVersion,
		UnitRevision:   snapshot.UnitRevision,
		NativeCurrency: snapshot.NativeCurrency,
		EndpointID:     endpointID,
		ObservedToMS:   snapshot.ObservedToMS,
		Balance:        snapshot.Balance,
		Credit:         snapshot.Credit,
		Positions:      buildPositionSignatures(positions),
		Excursions:     excursions,
		LastFailed:     false,
	}
}

// RecordFailure marks that the account encountered a collection failure so the
// next healthy sample is immediately persisted.
func (c *WriteCoalescer) RecordFailure(accountID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if base, ok := c.baselines[accountID]; ok {
		base.LastFailed = true
	}
}

// Clear removes any cached baseline for accountID.
func (c *WriteCoalescer) Clear(accountID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.baselines, accountID)
}

// HasBaseline reports whether a baseline is already cached for accountID at configVersion.
func (c *WriteCoalescer) HasBaseline(accountID string, configVersion int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	base, ok := c.baselines[accountID]
	return ok && base.ConfigVersion == configVersion
}

// SeedBaseline initializes the baseline from a previously persisted snapshot and
// its stored excursion bounds if no baseline is currently cached.
func (c *WriteCoalescer) SeedBaseline(account storage.Account, endpointID string, snapshot storage.Snapshot, positions []storage.Position, storedExcursions []storage.PositionExcursion, isMT5 bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.baselines[account.ID]; ok && existing.ConfigVersion == account.ConfigVersion && existing.ObservedToMS >= snapshot.ObservedToMS {
		return
	}
	excursions := make(map[excursionKey]excursionBounds, len(positions))
	storedMap := make(map[excursionKey]excursionBounds, len(storedExcursions))
	for _, row := range storedExcursions {
		storedMap[keyForExcursion(row)] = excursionBounds{Lowest: row.Lowest, Highest: row.Highest}
	}
	for _, p := range positions {
		key, net, ok := positionExcursionSample(p, isMT5)
		if !ok {
			continue
		}
		if bounds, found := storedMap[key]; found {
			if net.LessThan(bounds.Lowest) {
				bounds.Lowest = net
			}
			if net.GreaterThan(bounds.Highest) {
				bounds.Highest = net
			}
			excursions[key] = bounds
		} else {
			excursions[key] = excursionBounds{Lowest: net, Highest: net}
		}
	}
	c.baselines[account.ID] = &persistedBaseline{
		ConfigVersion:  account.ConfigVersion,
		UnitRevision:   snapshot.UnitRevision,
		NativeCurrency: snapshot.NativeCurrency,
		EndpointID:     endpointID,
		ObservedToMS:   snapshot.ObservedToMS,
		Balance:        snapshot.Balance,
		Credit:         snapshot.Credit,
		Positions:      buildPositionSignatures(positions),
		Excursions:     excursions,
		LastFailed:     account.FailureCount > 0,
	}
}

func buildPositionSignatures(positions []storage.Position) map[int64]positionSignature {
	sigs := make(map[int64]positionSignature, len(positions))
	for _, p := range positions {
		lots := ""
		if p.ExactLots != nil {
			lots = p.ExactLots.String()
		}
		sigs[p.Ticket] = positionSignature{
			Command:          p.Command,
			Symbol:           p.Symbol,
			OpenTimeWall:     p.OpenTimeWall,
			VolumeHundredths: p.VolumeHundredths,
			ExactLots:        lots,
			SL:               p.SL.String(),
			TP:               p.TP.String(),
		}
	}
	return sigs
}

func positionsStructChanged(prev map[int64]positionSignature, current []storage.Position) bool {
	if len(prev) != len(current) {
		return true
	}
	for _, p := range current {
		old, ok := prev[p.Ticket]
		if !ok {
			return true
		}
		lots := ""
		if p.ExactLots != nil {
			lots = p.ExactLots.String()
		}
		if old.Command != p.Command ||
			old.Symbol != p.Symbol ||
			old.OpenTimeWall != p.OpenTimeWall ||
			old.VolumeHundredths != p.VolumeHundredths ||
			old.ExactLots != lots ||
			old.SL != p.SL.String() ||
			old.TP != p.TP.String() {
			return true
		}
	}
	return false
}

func positionExcursionSample(p storage.Position, isMT5 bool) (excursionKey, decimal.Decimal, bool) {
	if p.Command < 0 || p.Command > 1 {
		return excursionKey{}, decimal.Zero, false
	}
	identifier, ticket := p.Ticket, p.Ticket
	if isMT5 {
		const maxSQLiteID = 1<<63 - 1
		if p.MT5Identifier > maxSQLiteID || p.MT5NativeTicket > maxSQLiteID {
			return excursionKey{}, decimal.Zero, false
		}
		identifier, ticket = int64(p.MT5Identifier), int64(p.MT5NativeTicket)
	}
	if identifier <= 0 || ticket <= 0 || p.OpenTimeWall == 0 {
		return excursionKey{}, decimal.Zero, false
	}
	return excursionKey{
		identifier: identifier,
		ticket:     ticket,
		command:    p.Command,
		openTime:   p.OpenTimeWall,
	}, p.NetProfit(), true
}

func excursionExtremeExpanded(prev map[excursionKey]excursionBounds, current []storage.Position, isMT5 bool) bool {
	for _, p := range current {
		key, net, ok := positionExcursionSample(p, isMT5)
		if !ok {
			continue
		}
		bounds, found := prev[key]
		if !found {
			return true
		}
		if net.LessThan(bounds.Lowest) || net.GreaterThan(bounds.Highest) {
			return true
		}
	}
	return false
}

func crossedBeijingMidnight(prevMS, curMS int64) bool {
	if prevMS <= 0 || curMS <= prevMS {
		return false
	}
	a := time.UnixMilli(prevMS).In(beijingDay)
	b := time.UnixMilli(curMS).In(beijingDay)
	return a.Year() != b.Year() || a.YearDay() != b.YearDay()
}
