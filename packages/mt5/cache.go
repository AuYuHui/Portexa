package mt5

import (
	"bytes"
	"maps"
	"sync"

	"portexa/mt5/internal/protocol"
)

// DefaultMarketCache returns a fresh copy of the verified 44-byte compact
// market catalog cache descriptor used to avoid full catalog downloads.
func DefaultMarketCache() []byte {
	return bytes.Clone(protocol.DefaultMarketCache)
}

// MarketCache stores a reusable market catalog cache descriptor, parsed
// SymbolSpec metadata (for 0x69 quote subscriptions and PnL calculation),
// and CFD margin specifications for one broker server across reconnects.
// All methods are safe for concurrent use and nil-receiver tolerant for reads.
type MarketCache struct {
	mu            sync.RWMutex
	descriptor    []byte
	preferCompact bool
	marginSpecs   map[string]protocol.MarginSymbol
	symbolSpecs   map[string]SymbolSpec
}

// NewMarketCache creates an empty thread-safe MarketCache.
// The first FetchWithOptions or OpenSession using a cold MarketCache requests
// a full catalog (falling back to compact on peer close or frame limit) and
// populates the cache so subsequent connections run in fast cached mode.
func NewMarketCache() *MarketCache {
	return &MarketCache{}
}

// NewMarketCacheWithDescriptor creates a pre-warmed MarketCache seeded with
// an explicit catalog cache descriptor.
func NewMarketCacheWithDescriptor(descriptor []byte) *MarketCache {
	c := &MarketCache{}
	if len(descriptor) > 0 {
		c.descriptor = bytes.Clone(descriptor)
	}
	return c
}

// Descriptor returns a copy of the cached market catalog descriptor, or nil if cold.
func (c *MarketCache) Descriptor() []byte {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.descriptor) == 0 {
		return nil
	}
	return bytes.Clone(c.descriptor)
}

// SetDescriptor stores a custom market catalog cache descriptor.
func (c *MarketCache) SetDescriptor(descriptor []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(descriptor) == 0 {
		c.descriptor = nil
	} else {
		c.descriptor = bytes.Clone(descriptor)
	}
	c.mu.Unlock()
}

// PreferCompact reports whether this cache has recorded that compact catalog
// sync should be preferred (e.g. after a full catalog sync triggered fallback).
func (c *MarketCache) PreferCompact() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.preferCompact
}

// HasMarginSpecs reports whether CFD margin symbol specifications from a prior
// full catalog sync are cached for reuse during compact snapshots.
func (c *MarketCache) HasMarginSpecs() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.marginSpecs) > 0
}

// HasSymbolSpecs reports whether 0x07 SymbolSpec metadata is cached for reuse.
func (c *MarketCache) HasSymbolSpecs() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.symbolSpecs) > 0
}

// SymbolSpec returns the cached SymbolSpec for symbol, if present.
func (c *MarketCache) SymbolSpec(symbol string) (SymbolSpec, bool) {
	if c == nil {
		return SymbolSpec{}, false
	}
	c.mu.RLock()
	spec, ok := c.symbolSpecs[symbol]
	c.mu.RUnlock()
	return spec, ok
}

// SymbolSpecs returns a cloned map of all cached SymbolSpecs, or nil if empty.
func (c *MarketCache) SymbolSpecs() map[string]SymbolSpec {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.symbolSpecs) == 0 {
		return nil
	}
	return maps.Clone(c.symbolSpecs)
}

// SetSymbolSpecs replaces the cached SymbolSpec table (e.g. restored from
// persistent storage to avoid full catalog downloads on reconnect).
func (c *MarketCache) SetSymbolSpecs(specs map[string]SymbolSpec) {
	if c == nil {
		return
	}
	var cloned map[string]SymbolSpec
	if len(specs) > 0 {
		cloned = maps.Clone(specs)
	}
	c.mu.Lock()
	c.symbolSpecs = cloned
	c.mu.Unlock()
}

// Reset clears the descriptor, compact preference, margin specs, and symbol specs.
func (c *MarketCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.descriptor = nil
	c.preferCompact = false
	c.marginSpecs = nil
	c.symbolSpecs = nil
	c.mu.Unlock()
}

func (c *MarketCache) snapshot() (descriptor []byte, preferCompact bool, marginSpecs map[string]protocol.MarginSymbol, symbolSpecs map[string]SymbolSpec) {
	if c == nil {
		return nil, false, nil, nil
	}
	c.mu.RLock()
	descriptor = c.descriptor
	preferCompact = c.preferCompact
	marginSpecs = c.marginSpecs
	if len(c.symbolSpecs) > 0 {
		symbolSpecs = maps.Clone(c.symbolSpecs)
	}
	c.mu.RUnlock()
	return
}

func (c *MarketCache) update(descriptor []byte, preferCompact bool, marginSpecs map[string]protocol.MarginSymbol, protoSymbols map[string]protocol.SymbolSpec) {
	if c == nil {
		return
	}
	var clonedDesc []byte
	if len(descriptor) > 0 {
		clonedDesc = bytes.Clone(descriptor)
	}
	var clonedMargins map[string]protocol.MarginSymbol
	if len(marginSpecs) > 0 {
		clonedMargins = maps.Clone(marginSpecs)
	}
	clonedSymbols := symbolSpecsFromProtocol(protoSymbols)
	c.mu.Lock()
	if len(clonedDesc) > 0 {
		c.descriptor = clonedDesc
	}
	if preferCompact {
		c.preferCompact = true
	}
	if len(clonedMargins) > 0 {
		c.marginSpecs = clonedMargins
	}
	if len(clonedSymbols) > 0 {
		c.symbolSpecs = clonedSymbols
	}
	c.mu.Unlock()
}

func symbolSpecsFromProtocol(src map[string]protocol.SymbolSpec) map[string]SymbolSpec {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]SymbolSpec, len(src))
	for name, s := range src {
		out[name] = SymbolSpec{
			Symbol:         s.Symbol,
			SymbolID:       s.SymbolID,
			Digits:         s.Digits,
			Point:          s.Point,
			Multiply:       s.Multiply,
			TickValue:      s.TickValue,
			TickSize:       s.TickSize,
			ContractSize:   s.ContractSize,
			CalcMode:       s.CalcMode,
			CurrencyBase:   s.CurrencyBase,
			CurrencyProfit: s.CurrencyProfit,
			CurrencyMargin: s.CurrencyMargin,
		}
	}
	return out
}
