package mt4

import "time"

// EventType identifies the kind of read-only event emitted by Session.Events.
type EventType string

const (
	EventTick         EventType = "tick"
	EventAccount      EventType = "account"
	EventTrade        EventType = "trade"
	EventDisconnected EventType = "disconnected"
)

// Quote represents the latest read-only market quote for a subscribed symbol.
// Bid/Ask reflect ConGroupSec spread_diff normalization when available.
// DailyHigh/DailyLow are populated from 0x97 records where Time == 0 without
// overwriting Bid/Ask.
type Quote struct {
	Symbol      string
	SymbolIndex uint16
	Time        uint32
	Bid, Ask    float64
	DailyHigh   float64
	DailyLow    float64
}

// TradeUpdate represents one real-time order/position change pushed via 0x9b.
type TradeUpdate struct {
	Action         uint32 // 0=add, 1=delete/close, 2=modify
	UpdatesBalance bool
	Balance        float64
	Credit         float64
	Trade          Trade
}

// StreamEvent is a redacted read-only event delivered on Session.Events.
type StreamEvent struct {
	Type         EventType
	ReceivedAt   time.Time
	Ticks        []Quote
	TradeUpdates []TradeUpdate
	Account      *Account
	NetErrClass  NetErrClass
	Err          error
}

// SessionOptions configures a read-only MT4 long-lived streaming Session.
type SessionOptions struct {
	// TableCache optionally reuses 0x08/0x0a MD5 table digests across reconnects.
	TableCache *TableCache
	// KeepaliveInterval sets the outbound 0x02 ping interval. Defaults to 20s.
	KeepaliveInterval time.Duration
	// ReadIdleTimeout sets the total inbound idle timeout before declaring the
	// stream dead. Halfway through the timeout, one probe 0x02 ping is sent
	// (matching the 20s + 20s = 40s protocol rule). Defaults to 40s.
	ReadIdleTimeout time.Duration
	// ConnectTimeout bounds TCP dial, authentication, and initial sync. Defaults to 20s.
	ConnectTimeout time.Duration
	// DialTimeout optionally bounds only TCP dial establishment during OpenSession.
	// When <= 0, TCP dialing shares ConnectTimeout.
	DialTimeout time.Duration
	// CloseTimeout bounds waiting for the server's 0x0d disconnect echo before
	// closing the socket. Defaults to 400ms.
	CloseTimeout time.Duration
	// EventBufferSize configures the capacity of Events(). Defaults to 64.
	EventBufferSize int
	// OnPhase optionally receives redacted timing telemetry for initial sync phases.
	OnPhase func(PhaseEvent)
}

// SessionHealth summarizes liveness and activity counters for a Session.
type SessionHealth struct {
	Connected       bool
	OpenedAt        time.Time
	Uptime          time.Duration
	LastInboundAt   time.Time
	LastOutboundAt  time.Time
	TicksReceived   uint64
	TradeUpdates    uint64
	KeepalivesRecv  uint64
	KeepalivesSent  uint64
	SubscribedCount int
	DroppedEvents   uint64
	DisconnectClass NetErrClass
	DisconnectErr   error
}
