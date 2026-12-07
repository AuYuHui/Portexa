package mt4

import (
	"bytes"
	"crypto/md5"
	"errors"
	"sync"

	"portexa/mt4/internal/protocol"
)

// TableCache holds read-only Symbols (0x08) and Groups (0x0a) table payloads
// and their 16-byte MD5 digests in memory so subsequent Fetch calls against
// the same broker server avoid re-downloading unchanged tables.
// All methods are safe for concurrent use and nil-receiver tolerant for reads.
type TableCache struct {
	mu            sync.RWMutex
	symbolsData   []byte
	symbolsDigest [16]byte
	symbolsIndex  *protocol.SymbolIndex
	groupsData    []byte
	groupsDigest  [16]byte
}

// NewTableCache creates an empty thread-safe read-only table cache.
func NewTableCache() *TableCache {
	return &TableCache{}
}

// Reset clears all cached Symbols and Groups table data and digests.
func (c *TableCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.symbolsData = nil
	c.symbolsDigest = [16]byte{}
	c.symbolsIndex = nil
	c.groupsData = nil
	c.groupsDigest = [16]byte{}
	c.mu.Unlock()
}

// SymbolsDigest returns the cached 16-byte MD5 digest for Symbols (0x08).
func (c *TableCache) SymbolsDigest() ([16]byte, bool) {
	if c == nil {
		return [16]byte{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.symbolsData) == 0 {
		return [16]byte{}, false
	}
	return c.symbolsDigest, true
}

// GroupsDigest returns the cached 16-byte MD5 digest for Groups (0x0a).
func (c *TableCache) GroupsDigest() ([16]byte, bool) {
	if c == nil {
		return [16]byte{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.groupsData) == 0 {
		return [16]byte{}, false
	}
	return c.groupsDigest, true
}

// Symbols returns a copy of the cached raw Symbols (0x08) bytes and MD5 digest.
func (c *TableCache) Symbols() ([]byte, [16]byte, bool) {
	if c == nil {
		return nil, [16]byte{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.symbolsData) == 0 {
		return nil, [16]byte{}, false
	}
	return bytes.Clone(c.symbolsData), c.symbolsDigest, true
}

// Groups returns a copy of the cached raw Groups (0x0a) bytes and MD5 digest.
func (c *TableCache) Groups() ([]byte, [16]byte, bool) {
	if c == nil {
		return nil, [16]byte{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.groupsData) == 0 {
		return nil, [16]byte{}, false
	}
	return bytes.Clone(c.groupsData), c.groupsDigest, true
}

// SetSymbols validates record boundaries and stores raw Symbols (0x08) bytes
// with their computed 16-byte MD5 digest.
func (c *TableCache) SetSymbols(data []byte) error {
	if c == nil {
		return nil
	}
	if len(data) == 0 || len(data)%protocol.SymbolStride != 0 {
		return errors.New("mt4 symbols cache data has an invalid record boundary")
	}
	cloned := bytes.Clone(data)
	digest := md5.Sum(cloned)
	index, err := protocol.BuildSymbolIndex(cloned)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.symbolsData = cloned
	c.symbolsDigest = digest
	c.symbolsIndex = index
	c.mu.Unlock()
	return nil
}

// SetGroups validates record boundaries and stores raw Groups (0x0a) bytes
// with their computed 16-byte MD5 digest.
func (c *TableCache) SetGroups(data []byte) error {
	if c == nil {
		return nil
	}
	if len(data) == 0 || len(data)%protocol.GroupStride != 0 {
		return errors.New("mt4 groups cache data has an invalid record boundary")
	}
	cloned := bytes.Clone(data)
	digest := md5.Sum(cloned)
	c.mu.Lock()
	c.groupsData = cloned
	c.groupsDigest = digest
	c.mu.Unlock()
	return nil
}

// snapshot returns immutable internal slices, digests and prebuilt symbol index without copying.
// Stored slices and indices are never mutated after SetSymbols/SetGroups.
func (c *TableCache) snapshot() (symbols []byte, symbolsDigest [16]byte, symbolsIndex *protocol.SymbolIndex, groups []byte, groupsDigest [16]byte) {
	if c == nil {
		return nil, [16]byte{}, nil, nil, [16]byte{}
	}
	c.mu.RLock()
	symbols, symbolsDigest, symbolsIndex = c.symbolsData, c.symbolsDigest, c.symbolsIndex
	groups, groupsDigest = c.groupsData, c.groupsDigest
	c.mu.RUnlock()
	return
}

func (c *TableCache) clearSymbols() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.symbolsData = nil
	c.symbolsDigest = [16]byte{}
	c.symbolsIndex = nil
	c.mu.Unlock()
}
