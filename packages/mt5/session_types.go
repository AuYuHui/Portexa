package mt5

import "time"

// EventType identifies the kind of read-only event emitted by Session.Events().
type EventType string

const (
	EventTick          EventType = "tick"           // 0x32 / 0x33 quote update + recalculated floating PnL
	EventAccount       EventType = "account"        // 0x37 subtag 0x13 account funds/leverage update
	EventPosition      EventType = "position"       // 0x37 subtag 0x21 deal & position update
	EventOrder         EventType = "order"          // 0x37 subtag 0x1F / 0x20 pending order update
	EventConfigInvalid EventType = "config_invalid" // 0x37 subtag 0x07/0x08/0x09/0x11/0x28/0x87
	EventDisconnected  EventType = "disconnected"   // terminal disconnect, read timeout, or close
)

// Tick carries a decoded quote update for one symbol after partial-field merge.
// Bid and Ask hold the latest merged values for the symbol; HasBid/HasAsk/HasLast
// indicate which fields were carried by the current frame.
type Tick struct {
	SymbolID  uint32
	Symbol    string
	TimeMS    int64
	Bid       float64
	Ask       float64
	Last      float64
	HasBid    bool
	HasAsk    bool
	HasLast   bool
	VolumeExt uint64
	HasVolume bool
}

// StreamEvent is a structured read-only event emitted on Session.Events().
type StreamEvent struct {
	Type        EventType
	ReceivedAt  time.Time
	Ticks       []Tick
	Snapshot    *Result // Deep-cloned consistent snapshot at the time of the event.
	Deal        *Deal   // Set on EventPosition when 0x37 subtag 0x21 included a deal.
	Subtag      uint8   // Set on 0x37 pumping events.
	NeedsResync bool    // Set when downstream backpressure or layout gaps require a resync.
	NetErrClass NetErrClass
	Detail      string
	Err         error
}

// SessionOptions configures a read-only long-lived MT5 Session.
type SessionOptions struct {
	// Cache optionally holds a reusable thread-safe MarketCache (descriptor,
	// margin specs, and 0x07 SymbolSpecs) across reconnects.
	Cache *MarketCache
	// MarketCache optionally overrides Config.MarketCache.
	MarketCache []byte
	// FullCatalog optionally overrides automatic catalog mode selection.
	FullCatalog *bool
	// DisableFallback prevents retrying compact catalog if full catalog fails.
	DisableFallback bool
	// DialTimeout optionally bounds only TCP dial establishment during OpenSession.
	// When <= 0, the default dial timeout is used.
	DialTimeout time.Duration
	// OnPhase optionally receives redacted timing and diagnostic events during OpenSession.
	OnPhase func(SnapshotPhaseEvent)
	// KeepaliveInterval sets how often zero-payload Type 0x0A keepalives are sent (default 10s).
	KeepaliveInterval time.Duration
	// ReadIdleTimeout sets max silence from server before declaring disconnect (default 60s).
	ReadIdleTimeout time.Duration
	// MaintenanceInterval sets how often zero-payload Type 0x1F frames are sent (default 3h).
	MaintenanceInterval time.Duration
	// EventBuffer sets the buffer size of Session.Events() (default 64).
	EventBuffer int
}

// SessionHealth reports redacted runtime health and traffic counters for a Session.
type SessionHealth struct {
	Connected       bool
	OpenedAt        time.Time
	Uptime          time.Duration
	LastRecvAt      time.Time
	LastSendAt      time.Time
	FramesReceived  uint64
	TicksReceived   uint64
	PumpsReceived   uint64
	KeepalivesRecv  uint64
	KeepalivesSent  uint64
	SubscribedCount int
	DroppedEvents   uint64
	NeedsResync     bool
	DisconnectClass NetErrClass
	DisconnectErr   error
}
