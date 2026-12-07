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

// MarketCache stores a reusable market catalog cache descriptor and optional
// parsed CFD margin specifications for one broker server across snapshots.
// All methods are safe for concurrent use and nil-receiver tolerant for reads.
type MarketCache struct {
	mu            sync.RWMutex
	descriptor    []byte
	preferCompact bool
	marginSpecs   map[string]protocol.MarginSymbol
}

// NewMarketCache creates an empty thread-safe MarketCache.
// The first FetchWithOptions using a cold MarketCache requests a full catalog
// (falling back to compact on peer close or frame limit) and populates the cache
// so subsequent snapshots run in fast cached mode.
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

// Reset clears the descriptor, compact preference, and cached margin specs.
func (c *MarketCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.descriptor = nil
	c.preferCompact = false
	c.marginSpecs = nil
	c.mu.Unlock()
}

func (c *MarketCache) snapshot() (descriptor []byte, preferCompact bool, marginSpecs map[string]protocol.MarginSymbol) {
	if c == nil {
		return nil, false, nil
	}
	c.mu.RLock()
	descriptor = c.descriptor
	preferCompact = c.preferCompact
	marginSpecs = c.marginSpecs
	c.mu.RUnlock()
	return
}

func (c *MarketCache) update(descriptor []byte, preferCompact bool, specs map[string]protocol.MarginSymbol) {
	if c == nil {
		return
	}
	var clonedDesc []byte
	if len(descriptor) > 0 {
		clonedDesc = bytes.Clone(descriptor)
	}
	var clonedSpecs map[string]protocol.MarginSymbol
	if len(specs) > 0 {
		clonedSpecs = maps.Clone(specs)
	}
	c.mu.Lock()
	if len(clonedDesc) > 0 {
		c.descriptor = clonedDesc
	}
	if preferCompact {
		c.preferCompact = true
	}
	if len(clonedSpecs) > 0 {
		c.marginSpecs = clonedSpecs
	}
	c.mu.Unlock()
}
