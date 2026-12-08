package mt5

import "time"

// CatalogMode describes how the MT5 symbol catalog was synchronized for a snapshot.
type CatalogMode string

const (
	CatalogModeCached          CatalogMode = "cached"
	CatalogModeFull            CatalogMode = "full"
	CatalogModeFallbackCompact CatalogMode = "fallback_compact"
)

// SnapshotPhase identifies one stage of a FetchWithOptions execution.
type SnapshotPhase string

const (
	SnapshotConnect     SnapshotPhase = "connect"
	SnapshotHandshake   SnapshotPhase = "handshake"
	SnapshotAccountSync SnapshotPhase = "account_sync"
)

// SnapshotPhaseEvent carries pure redacted diagnostic metadata for a snapshot phase.
type SnapshotPhaseEvent struct {
	Phase          SnapshotPhase
	Duration       time.Duration
	CatalogMode    CatalogMode
	PayloadBytes   int
	PositionsCount int
	NetErrClass    NetErrClass
	Detail         string
	Err            error
}

// SnapshotOptions configures optional catalog caching and phase telemetry for FetchWithOptions.
type SnapshotOptions struct {
	// Cache optionally holds a reusable thread-safe market catalog descriptor
	// and parsed margin specifications across snapshots for the same server.
	Cache *MarketCache
	// MarketCache optionally supplies a raw catalog cache descriptor override.
	// When non-empty, it takes precedence over Config.MarketCache.
	MarketCache []byte
	// FullCatalog optionally overrides automatic catalog mode selection.
	// True forces a full catalog sync; false forces compact/cached mode.
	FullCatalog *bool
	// DisableFallback prevents retrying with a compact catalog if a full catalog
	// sync fails due to peer close or frame size limits.
	DisableFallback bool
	// DialTimeout optionally bounds only TCP dial establishment.
	// When <= 0, the default dial timeout is used.
	DialTimeout time.Duration
	// OnPhase optionally receives redacted timing and diagnostic phase events.
	OnPhase func(SnapshotPhaseEvent)
}

type Account struct {
	Server          string
	Currency        string
	Balance         float64
	Credit          float64
	Leverage        uint32
	Investor        bool
	Margin          float64
	MarginAvailable bool
}

func (a Account) IsInvestor() bool {
	return a.Investor
}

// SymbolSpec holds verified market specification metadata parsed from the
// MT5 0x07 full catalog. It can be cached in MarketCache across reconnects.
type SymbolSpec struct {
	Symbol         string
	SymbolID       uint32
	Digits         uint32
	Point          float64
	Multiply       float64
	TickValue      float64
	TickSize       float64
	ContractSize   float64
	CalcMode       uint32
	CurrencyBase   string
	CurrencyProfit string
	CurrencyMargin string
}

type Position struct {
	ID                              uint64
	Identifier, NativeTicket        uint64 // Stable deal position ID and the current native ticket.
	Symbol                          string
	Side, Digits, OpenTime          uint32
	VolumeUnits                     uint64 // 1 lot = 100,000,000 units
	OpenPrice, CurrentPrice, SL, TP float64
	Profit, Commission, Swap        float64
	RateProfit                      float64
	ContractSize                    float64
	CurrencyDigits                  uint32
}

type PendingOrder struct {
	Ticket                            uint64
	Symbol                            string
	Type, Digits, SetupTime           uint32
	RemainingVolumeUnits              uint64
	Price, TriggerPrice, CurrentPrice float64
	SL, TP                            float64
}

type Result struct {
	Account      Account
	Positions    []Position
	Orders       []PendingOrder
	CatalogMode  CatalogMode
	MarketCache  []byte
	PayloadBytes int
}
