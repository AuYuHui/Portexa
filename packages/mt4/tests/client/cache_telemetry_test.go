package client_test

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"portexa/mt4"
	"portexa/mt4/tests/support"
)

func syntheticSymbolRecord(name string, contract, divider float64) []byte {
	record := make([]byte, 1936)
	copy(record, name)
	binary.LittleEndian.PutUint64(record[0x6a8:], math.Float64bits(contract))
	binary.LittleEndian.PutUint64(record[0x6e8:], math.Float64bits(divider))
	return record
}

func syntheticGroupRecord(name string) []byte {
	record := make([]byte, 80)
	copy(record, name)
	return record
}

func TestTableCacheDigestReuseAndRefresh(t *testing.T) {
	cache := mt4.NewTableCache()
	symbolsV1 := syntheticSymbolRecord("TEST.USD", 100000, 1)
	groupsV1 := syntheticGroupRecord("SYNTH-GROUP-1")
	symbolsV1Digest := md5.Sum(symbolsV1)
	groupsV1Digest := md5.Sum(groupsV1)

	// 1. Cold cache: sends all-zero digests, downloads status=0 tables, populates cache.
	var firstPhases []mt4.PhaseEvent
	addr1, done1 := support.NewServer(t, support.Options{
		Authenticate:   true,
		SymbolsPayload: symbolsV1,
		GroupsPayload:  groupsV1,
	})
	res1, err := mt4.Fetch(context.Background(), fixtureConfig(addr1), mt4.Options{
		TableCache: cache,
		OnPhase: func(ev mt4.PhaseEvent) {
			firstPhases = append(firstPhases, ev)
		},
	})
	if err != nil {
		t.Fatalf("first fetch failed: %v", err)
	}
	if err := <-done1; err != nil {
		t.Fatalf("first synthetic peer failed: %v", err)
	}
	if res1.Symbols.Status != 0 || res1.Symbols.Count != 1 || res1.Symbols.CacheHit {
		t.Fatalf("unexpected symbols state on cold fetch: %+v", res1.Symbols)
	}
	if res1.Groups.Status != 0 || res1.Groups.Count != 1 || res1.Groups.CacheHit {
		t.Fatalf("unexpected groups state on cold fetch: %+v", res1.Groups)
	}
	if !res1.Account.MarginAvailable || res1.Account.Margin != 1250 {
		t.Fatalf("unexpected cold margin: available=%v margin=%v", res1.Account.MarginAvailable, res1.Account.Margin)
	}
	gotSymDigest, ok := cache.SymbolsDigest()
	if !ok || gotSymDigest != symbolsV1Digest {
		t.Fatalf("symbols digest mismatch: ok=%v got=%x want=%x", ok, gotSymDigest, symbolsV1Digest)
	}
	gotGrpDigest, ok := cache.GroupsDigest()
	if !ok || gotGrpDigest != groupsV1Digest {
		t.Fatalf("groups digest mismatch: ok=%v got=%x want=%x", ok, gotGrpDigest, groupsV1Digest)
	}
	wantPhases := []mt4.Phase{
		mt4.PhaseConnect, mt4.PhaseInitial, mt4.PhaseAuthentication, mt4.PhaseConfiguration,
		mt4.PhaseTables, mt4.PhaseAuxiliary, mt4.PhaseAccount, mt4.PhaseMargin,
	}
	var gotPhaseNames []mt4.Phase
	for _, ev := range firstPhases {
		gotPhaseNames = append(gotPhaseNames, ev.Phase)
		if ev.Err != nil || ev.NetErrClass != mt4.NetErrNone {
			t.Fatalf("unexpected error in phase %s: err=%v class=%q", ev.Phase, ev.Err, ev.NetErrClass)
		}
		if ev.Phase == mt4.PhaseTables && (ev.CacheHit || ev.PayloadBytes != len(symbolsV1)+len(groupsV1)) {
			t.Fatalf("unexpected cold tables phase event: %+v", ev)
		}
	}
	if !slices.Equal(gotPhaseNames, wantPhases) {
		t.Fatalf("phase sequence = %v, want %v", gotPhaseNames, wantPhases)
	}

	// 2. Warm cache hit: sends real MD5 digests, server returns status=1, margin still computed!
	var secondPhases []mt4.PhaseEvent
	addr2, done2 := support.NewServer(t, support.Options{
		Authenticate:          true,
		ExpectedSymbolsDigest: &symbolsV1Digest,
		ExpectedGroupsDigest:  &groupsV1Digest,
		SymbolsUnchanged:      true,
		GroupsUnchanged:       true,
	})
	res2, err := mt4.Fetch(context.Background(), fixtureConfig(addr2), mt4.Options{
		TableCache: cache,
		OnPhase: func(ev mt4.PhaseEvent) {
			secondPhases = append(secondPhases, ev)
		},
	})
	if err != nil {
		t.Fatalf("warm cache fetch failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("second synthetic peer failed: %v", err)
	}
	if res2.Symbols.Status != 1 || res2.Symbols.Count != 1 || !res2.Symbols.CacheHit {
		t.Fatalf("expected symbols cache hit, got %+v", res2.Symbols)
	}
	if res2.Groups.Status != 1 || res2.Groups.Count != 1 || !res2.Groups.CacheHit {
		t.Fatalf("expected groups cache hit, got %+v", res2.Groups)
	}
	if !res2.Account.MarginAvailable || res2.Account.Margin != 1250 {
		t.Fatalf("cached symbols did not preserve margin calculation: available=%v margin=%v", res2.Account.MarginAvailable, res2.Account.Margin)
	}
	var sawTablesHit bool
	for _, ev := range secondPhases {
		if ev.Phase == mt4.PhaseTables {
			sawTablesHit = true
			if !ev.CacheHit || ev.PayloadBytes != 0 {
				t.Fatalf("expected cache hit with 0 payload bytes in tables phase, got %+v", ev)
			}
		}
	}
	if !sawTablesHit {
		t.Fatal("missing tables phase event on warm fetch")
	}

	// 3. Broker updates symbols: client sends v1 digest, server sends status=0 with v2 (divider=2 -> margin=625).
	symbolsV2 := syntheticSymbolRecord("TEST.USD", 100000, 2)
	symbolsV2Digest := md5.Sum(symbolsV2)
	addr3, done3 := support.NewServer(t, support.Options{
		Authenticate:          true,
		ExpectedSymbolsDigest: &symbolsV1Digest,
		ExpectedGroupsDigest:  &groupsV1Digest,
		SymbolsPayload:        symbolsV2,
		GroupsUnchanged:       true,
	})
	res3, err := mt4.Fetch(context.Background(), fixtureConfig(addr3), mt4.Options{
		TableCache: cache,
	})
	if err != nil {
		t.Fatalf("cache refresh fetch failed: %v", err)
	}
	if err := <-done3; err != nil {
		t.Fatalf("third synthetic peer failed: %v", err)
	}
	if res3.Symbols.Status != 0 || res3.Symbols.CacheHit || !res3.Groups.CacheHit {
		t.Fatalf("unexpected refresh state: symbols=%+v groups=%+v", res3.Symbols, res3.Groups)
	}
	if !res3.Account.MarginAvailable || res3.Account.Margin != 625 {
		t.Fatalf("expected refreshed margin 625, got available=%v margin=%v", res3.Account.MarginAvailable, res3.Account.Margin)
	}
	refreshedDigest, ok := cache.SymbolsDigest()
	if !ok || refreshedDigest != symbolsV2Digest {
		t.Fatalf("cache was not refreshed with v2 digest: ok=%v got=%x want=%x", ok, refreshedDigest, symbolsV2Digest)
	}
}

func TestPhaseEventsIncludeHistoryWhenRequested(t *testing.T) {
	addr, done := support.NewServer(t, support.Options{Authenticate: true, History: true})
	var phases []mt4.Phase
	_, err := mt4.Fetch(context.Background(), fixtureConfig(addr), mt4.Options{
		History: &mt4.HistoryRange{Start: 1700000000, End: 1700003600},
		OnPhase: func(ev mt4.PhaseEvent) {
			phases = append(phases, ev.Phase)
		},
	})
	if err != nil {
		t.Fatalf("fetch with history failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("peer failed: %v", err)
	}
	want := []mt4.Phase{
		mt4.PhaseConnect, mt4.PhaseInitial, mt4.PhaseAuthentication, mt4.PhaseConfiguration,
		mt4.PhaseTables, mt4.PhaseAuxiliary, mt4.PhaseHistory, mt4.PhaseAccount, mt4.PhaseMargin,
	}
	if !slices.Equal(phases, want) {
		t.Fatalf("phases = %v, want %v", phases, want)
	}
}

func TestTableCacheConcurrentSafety(t *testing.T) {
	cache := mt4.NewTableCache()
	symA := syntheticSymbolRecord("SYMA", 100000, 1)
	symB := syntheticSymbolRecord("SYMB", 100000, 2)
	grpA := syntheticGroupRecord("GRPA")
	if err := cache.SetSymbols([]byte{1, 2, 3}); err == nil {
		t.Fatal("invalid symbol boundary accepted")
	}
	if err := cache.SetGroups([]byte{1, 2, 3}); err == nil {
		t.Fatal("invalid group boundary accepted")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				if (id+j)%2 == 0 {
					_ = cache.SetSymbols(symA)
					_ = cache.SetGroups(grpA)
				} else {
					_ = cache.SetSymbols(symB)
				}
				_, _ = cache.SymbolsDigest()
				_, _ = cache.GroupsDigest()
				_, _, _ = cache.Symbols()
				_, _, _ = cache.Groups()
				if j == 25 && id == 0 {
					cache.Reset()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestNetErrorClassCoversTransportAndProtocolFailures(t *testing.T) {
	if got := mt4.NetErrorClass(nil); got != mt4.NetErrNone {
		t.Fatalf("nil error class = %q, want empty", got)
	}

	// Synthetic raw transport error classification.
	cases := []struct {
		name string
		err  error
		want mt4.NetErrClass
	}{
		{"dial_timeout", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt4.NetErrDialTimeout},
		{"read_timeout", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt4.NetErrReadTimeout},
		{"write_timeout", &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt4.NetErrWriteTimeout},
		{"conn_refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, mt4.NetErrConnRefused},
		{"conn_reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, mt4.NetErrConnReset},
		{"broken_pipe", &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}, mt4.NetErrConnReset},
		{"eof", fmt.Errorf("read failed: %w", io.EOF), mt4.NetErrEOF},
		{"unexpected_eof", fmt.Errorf("read failed: %w", io.ErrUnexpectedEOF), mt4.NetErrUnexpectedEOF},
		{"canceled", context.Canceled, mt4.NetErrOther},
		{"other", errors.New("unknown"), mt4.NetErrOther},
	}
	for _, tc := range cases {
		if got := mt4.NetErrorClass(tc.err); got != tc.want {
			t.Fatalf("%s: NetErrorClass = %q, want %q", tc.name, got, tc.want)
		}
	}

	// End-to-end: conn_refused on closed loopback port.
	closedLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()
	var refusedEvents []mt4.PhaseEvent
	_, err = mt4.Fetch(context.Background(), fixtureConfig(closedAddr), mt4.Options{
		OnPhase: func(ev mt4.PhaseEvent) { refusedEvents = append(refusedEvents, ev) },
	})
	if got := mt4.NetErrorClass(err); got != mt4.NetErrConnRefused {
		t.Fatalf("closed port NetErrorClass = %q (err=%v), want %q", got, err, mt4.NetErrConnRefused)
	}
	if len(refusedEvents) != 1 || refusedEvents[0].Phase != mt4.PhaseConnect || refusedEvents[0].NetErrClass != mt4.NetErrConnRefused {
		t.Fatalf("unexpected connect refused phase events: %+v", refusedEvents)
	}

	// End-to-end: status_rejected on tables phase.
	addrStatus, doneStatus := support.NewServer(t, support.Options{Authenticate: true, TablesStatus: 9})
	var statusEvents []mt4.PhaseEvent
	_, err = mt4.Fetch(context.Background(), fixtureConfig(addrStatus), mt4.Options{
		OnPhase: func(ev mt4.PhaseEvent) { statusEvents = append(statusEvents, ev) },
	})
	<-doneStatus
	if got := mt4.NetErrorClass(err); got != mt4.NetErrStatusRejected {
		t.Fatalf("tables status rejected NetErrorClass = %q, want %q", got, mt4.NetErrStatusRejected)
	}
	last := statusEvents[len(statusEvents)-1]
	if last.Phase != mt4.PhaseTables || last.NetErrClass != mt4.NetErrStatusRejected {
		t.Fatalf("unexpected tables rejection event: %+v", last)
	}

	// End-to-end: EOF on tables phase.
	addrEOF, doneEOF := support.NewServer(t, support.Options{Authenticate: true, DisconnectOnTables: true})
	var eofEvents []mt4.PhaseEvent
	_, err = mt4.Fetch(context.Background(), fixtureConfig(addrEOF), mt4.Options{
		OnPhase: func(ev mt4.PhaseEvent) { eofEvents = append(eofEvents, ev) },
	})
	<-doneEOF
	if got := mt4.NetErrorClass(err); got != mt4.NetErrEOF {
		t.Fatalf("tables disconnect NetErrorClass = %q (err=%v), want %q", got, err, mt4.NetErrEOF)
	}
	last = eofEvents[len(eofEvents)-1]
	if last.Phase != mt4.PhaseTables || last.NetErrClass != mt4.NetErrEOF {
		t.Fatalf("unexpected tables eof event: %+v", last)
	}

	// End-to-end: protocol_parse on unsupported build.
	addrBuild, doneBuild := support.NewServer(t, support.Options{Build: 1419})
	_, err = mt4.Probe(context.Background(), fixtureConfig(addrBuild))
	<-doneBuild
	if got := mt4.NetErrorClass(err); got != mt4.NetErrProtocolParse {
		t.Fatalf("unsupported build NetErrorClass = %q, want %q", got, mt4.NetErrProtocolParse)
	}

	// End-to-end: read_timeout when peer stalls during initial handshake.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stallDone := make(chan struct{})
	go func() {
		defer close(stallDone)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var timeoutEvents []mt4.PhaseEvent
	_, err = mt4.Fetch(ctx, fixtureConfig(ln.Addr().String()), mt4.Options{
		OnPhase: func(ev mt4.PhaseEvent) { timeoutEvents = append(timeoutEvents, ev) },
	})
	_ = ln.Close()
	<-stallDone
	if got := mt4.NetErrorClass(err); got != mt4.NetErrReadTimeout {
		t.Fatalf("initial stall NetErrorClass = %q (err=%v), want %q", got, err, mt4.NetErrReadTimeout)
	}
	if len(timeoutEvents) != 2 || timeoutEvents[1].Phase != mt4.PhaseInitial || timeoutEvents[1].NetErrClass != mt4.NetErrReadTimeout {
		t.Fatalf("unexpected timeout phase events: %+v", timeoutEvents)
	}
}
