package client_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"testing"

	"portexa/mt4"
	"portexa/mt4/tests/support"
)

func TestTableCachePrebuiltSymbolIndexAcrossWarmFetches(t *testing.T) {
	// Build a realistic 2,000-symbol table with TEST.USD near the beginning.
	const totalSymbols = 2000
	symbolsV1 := make([]byte, 0, totalSymbols*1936)
	for i := range totalSymbols {
		name := fmt.Sprintf("SYM%05d", i)
		if i == 17 {
			name = "TEST.USD"
		}
		symbolsV1 = append(symbolsV1, syntheticSymbolRecord(name, 100000, 1)...)
	}
	groupsV1 := syntheticGroupRecord("SYNTH-GROUP-LARGE")
	symbolsDigest := md5.Sum(symbolsV1)
	groupsDigest := md5.Sum(groupsV1)

	cache := mt4.NewTableCache()

	// Cold fetch populates cache and prebuilt SymbolIndex.
	addr1, done1 := support.NewServer(t, support.Options{
		Authenticate:   true,
		SymbolsPayload: symbolsV1,
		GroupsPayload:  groupsV1,
	})
	res1, err := mt4.Fetch(context.Background(), fixtureConfig(addr1), mt4.Options{TableCache: cache})
	if err != nil {
		t.Fatalf("cold fetch failed: %v", err)
	}
	if err := <-done1; err != nil {
		t.Fatalf("cold peer failed: %v", err)
	}
	if !res1.Account.MarginAvailable || res1.Account.Margin != 1250 {
		t.Fatalf("unexpected cold margin: avail=%v margin=%v", res1.Account.MarginAvailable, res1.Account.Margin)
	}

	// Warm fetch hits cache and computes margin via the prebuilt SymbolIndex.
	addr2, done2 := support.NewServer(t, support.Options{
		Authenticate:          true,
		ExpectedSymbolsDigest: &symbolsDigest,
		ExpectedGroupsDigest:  &groupsDigest,
		SymbolsUnchanged:      true,
		GroupsUnchanged:       true,
	})
	res2, err := mt4.Fetch(context.Background(), fixtureConfig(addr2), mt4.Options{TableCache: cache})
	if err != nil {
		t.Fatalf("warm fetch failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("warm peer failed: %v", err)
	}
	if !res2.Symbols.CacheHit || !res2.Account.MarginAvailable || res2.Account.Margin != 1250 {
		t.Fatalf("warm cached index margin mismatch: cacheHit=%v avail=%v margin=%v", res2.Symbols.CacheHit, res2.Account.MarginAvailable, res2.Account.Margin)
	}
}
