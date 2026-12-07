package mt5_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"portexa/mt5"
	"portexa/mt5/internal/protocol"
)

func buildMT5CFDPayload(login uint64, includeFullCatalog bool) []byte {
	const catalogHeaderSize, symbolSize, positionSize = 7365, 3716, 672
	catalogLen := 0
	if includeFullCatalog {
		catalogLen = catalogHeaderSize + symbolSize
	}
	accountTag := catalogLen
	tradesStart := accountTag + 1 + protocol.AccountRecordSize
	payload := make([]byte, tradesStart+18+2*positionSize+80)

	if includeFullCatalog {
		payload[4] = 0x07
		binary.LittleEndian.PutUint32(payload[4233:], 2)
		binary.LittleEndian.PutUint32(payload[7361:], 1)
		symbol := payload[catalogHeaderSize:accountTag]
		for cursor, n := 3188, 0; n < 10; cursor, n = cursor+44, n+1 {
			binary.LittleEndian.PutUint32(symbol[cursor:], 1)
		}
		copy(symbol[8:72], protocol.EncodeUTF16LE("TESTUSD"))
		copy(symbol[1288:1320], protocol.EncodeUTF16LE("TEST"))
		copy(symbol[1320:1352], protocol.EncodeUTF16LE("USD"))
		copy(symbol[1352:1384], protocol.EncodeUTF16LE("TEST"))
		binary.LittleEndian.PutUint32(symbol[1424:1428], 2)
		putMarginFloat(symbol, 1428, 0.01)
		putMarginFloat(symbol, 1436, 100)
		binary.LittleEndian.PutUint32(symbol[1444:1448], 101)
		putMarginFloat(symbol, 1648, 10)
		binary.LittleEndian.PutUint32(symbol[1660:], 4)
		group := symbol[1952:]
		putMarginFloat(group, 916, 1.5)
		putMarginFloat(group, 924, 1)
		putMarginFloat(group, 988, 5)
	}

	payload[accountTag] = protocol.AccountRecordTag
	account := payload[accountTag+1 : tradesStart]
	binary.LittleEndian.PutUint64(account, login)
	binary.LittleEndian.PutUint32(account[456:], protocol.InvestorFlag)
	binary.LittleEndian.PutUint64(account[1836:1844], math.Float64bits(50000.0))
	binary.LittleEndian.PutUint32(account[2020:], 100)
	copy(account[336:368], protocol.EncodeUTF16LE("USD"))

	trades := payload[tradesStart:]
	trades[0], trades[9] = 0x1f, 0x24
	binary.LittleEndian.PutUint32(trades[14:], 2)
	for side := range 2 {
		row := trades[18+side*positionSize:]
		binary.LittleEndian.PutUint64(row[72:], login)
		copy(row[120:184], protocol.EncodeUTF16LE("TESTUSD"))
		binary.LittleEndian.PutUint32(row[184:], uint32(side))
		putMarginFloat(row, 192, float64(100+side*100))
		binary.LittleEndian.PutUint64(row[224:], uint64(2-side)*100_000_000)
		putMarginFloat(row, 248, 2)
		binary.LittleEndian.PutUint64(row[288:], uint64(10+side))
		putMarginFloat(row, 360, 10)
		binary.LittleEndian.PutUint32(row[372:], 2)
	}
	return payload
}

func extractTLVField(body []byte, wantTag uint8) []byte {
	for off := 0; off+5 <= len(body); {
		tag := body[off]
		length := int(binary.LittleEndian.Uint32(body[off+1 : off+5]))
		off += 5
		if off+length > len(body) {
			return nil
		}
		if tag == wantTag {
			return body[off : off+length]
		}
		off += length
	}
	return nil
}

func serveMT5Handshake(conn net.Conn, login uint64, pass string, badProof bool) (*protocol.RollingPayload, *protocol.RollingPayload, error) {
	hdr, err := protocol.ReadHeader(conn)
	if err != nil {
		return nil, nil, err
	}
	helloPayload, err := protocol.ReadFramePayload(conn, hdr.Length)
	if err != nil {
		return nil, nil, err
	}
	_ = protocol.BootstrapTransform(helloPayload, false)

	chalBody := make([]byte, 102)
	binary.LittleEndian.PutUint16(chalBody[12:14], 6230)
	copy(chalBody[14:30], bytes.Repeat([]byte{0x77}, 16))
	encChal := protocol.BootstrapTransform(chalBody, true)
	if err := protocol.WriteFrame(conn, protocol.FrameHeader{Type: protocol.TypeExtendedHello, Length: uint32(len(encChal)), Sequence: 1, Flags: protocol.FlagFinal}, encChal); err != nil {
		return nil, nil, err
	}

	hdr, err = protocol.ReadHeader(conn)
	if err != nil {
		return nil, nil, err
	}
	proofPayload, err := protocol.ReadFramePayload(conn, hdr.Length)
	if err != nil {
		return nil, nil, err
	}
	plainProof := protocol.BootstrapTransform(proofPayload, false)
	clientChal := plainProof[56:72]

	digest := protocol.PasswordDigest(login, pass)
	h := sha256.New()
	h.Write(digest[:])
	h.Write(clientChal)
	serverProof := h.Sum(nil)
	if badProof {
		serverProof[0] ^= 0xff
	}

	replyBody := make([]byte, 980+5+384)
	copy(replyBody[64:96], serverProof)
	copy(replyBody[0xE0:0x1E0], bytes.Repeat([]byte{0x55}, 256))
	replyBody[980] = 28
	binary.LittleEndian.PutUint32(replyBody[981:985], 384)
	copy(replyBody[985:985+384], bytes.Repeat([]byte{0x33}, 384))

	encReply := protocol.BootstrapTransform(replyBody, true)
	if err := protocol.WriteFrame(conn, protocol.FrameHeader{Type: protocol.TypeAuthProof, Length: uint32(len(encReply)), Sequence: 2, Flags: protocol.FlagFinal}, encReply); err != nil {
		return nil, nil, err
	}
	if badProof {
		return nil, nil, nil
	}

	table, err := protocol.BuildTable(digest[:], bytes.Repeat([]byte{0x55}, 256))
	if err != nil {
		return nil, nil, err
	}
	return protocol.NewRollingPayload(table), protocol.NewRollingPayload(table), nil
}

func TestFetchWithOptionsMarketCacheReuseAndMargin(t *testing.T) {
	protocol.SetChallengeOverride(func(chal []byte) (uint64, error) {
		return 0x1234567890ABCDEF, nil
	})
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(10001001)
	const pass = "Synthetic123!"
	emptyMD5 := md5.Sum(nil)
	fullCatalogMarker := make([]byte, 44)
	copy(fullCatalogMarker[12:28], emptyMD5[:])
	copy(fullCatalogMarker[28:44], emptyMD5[:])

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var connNum atomic.Int32
	serverErrs := make(chan error, 4)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(c net.Conn, attempt int32) {
				defer c.Close()
				inState, outState, err := serveMT5Handshake(c, login, pass, false)
				if err != nil {
					serverErrs <- err
					return
				}
				hdr, err := protocol.ReadHeader(c)
				if err != nil {
					serverErrs <- err
					return
				}
				rawSync, err := protocol.ReadFramePayload(c, hdr.Length)
				if err != nil {
					serverErrs <- err
					return
				}
				req := inState.Decode(rawSync, false)
				tag07 := extractTLVField(req, 0x07)

				var payload []byte
				if attempt == 1 {
					if !bytes.Equal(tag07, fullCatalogMarker) {
						serverErrs <- fmt.Errorf("attempt 1 expected full catalog marker")
						return
					}
					payload = buildMT5CFDPayload(login, true)
				} else {
					if !bytes.Equal(tag07, protocol.DefaultMarketCache) {
						serverErrs <- fmt.Errorf("attempt %d expected compact cached descriptor", attempt)
						return
					}
					payload = buildMT5CFDPayload(login, false)
				}
				enc := outState.Encode(payload)
				if err := protocol.WriteFrame(c, protocol.FrameHeader{
					Type: protocol.TypeInitialSync, Length: uint32(len(enc)), Sequence: 3, Flags: protocol.FlagFinal,
				}, enc); err != nil {
					serverErrs <- err
					return
				}
				serverErrs <- nil
			}(conn, n)
		}
	}()

	addr := l.Addr().(*net.TCPAddr)
	cfg := mt5.Config{IPAddress: addr.IP.String(), Port: addr.Port, Login: login, Password: pass, Server: "Synthetic-MT5"}
	cache := mt5.NewMarketCache()

	// 1. Cold cache: full catalog sync, populates descriptor & margin specs.
	var evs1 []mt5.SnapshotPhaseEvent
	res1, err := mt5.FetchWithOptions(context.Background(), cfg, mt5.SnapshotOptions{
		Cache:   cache,
		OnPhase: func(ev mt5.SnapshotPhaseEvent) { evs1 = append(evs1, ev) },
	})
	if err != nil {
		t.Fatalf("cold FetchWithOptions failed: %v", err)
	}
	if err := <-serverErrs; err != nil {
		t.Fatalf("server attempt 1 failed: %v", err)
	}
	if res1.CatalogMode != mt5.CatalogModeFull || !res1.Account.MarginAvailable || res1.Account.Margin != 46.67 {
		t.Fatalf("unexpected cold result: mode=%q marginAvailable=%v margin=%v", res1.CatalogMode, res1.Account.MarginAvailable, res1.Account.Margin)
	}
	if !cache.HasMarginSpecs() || !cache.HasSymbolSpecs() || !bytes.Equal(cache.Descriptor(), mt5.DefaultMarketCache()) {
		t.Fatal("MarketCache did not retain descriptor, margin specs, and symbol specs after full sync")
	}
	if spec, ok := cache.SymbolSpec("TESTUSD"); !ok || spec.SymbolID != 101 || spec.Digits != 2 || spec.ContractSize != 10 || spec.CurrencyProfit != "USD" {
		t.Fatalf("unexpected cached SymbolSpec: ok=%v spec=%+v", ok, spec)
	}
	if len(evs1) != 3 || evs1[2].Phase != mt5.SnapshotAccountSync || evs1[2].CatalogMode != mt5.CatalogModeFull || evs1[2].PositionsCount != 2 || evs1[2].PayloadBytes != res1.PayloadBytes {
		t.Fatalf("unexpected cold phase events: %+v", evs1)
	}

	// 2. Warm cache: cached compact sync, smaller payload, margin STILL computed from cached specs!
	var evs2 []mt5.SnapshotPhaseEvent
	res2, err := mt5.FetchWithOptions(context.Background(), cfg, mt5.SnapshotOptions{
		Cache:   cache,
		OnPhase: func(ev mt5.SnapshotPhaseEvent) { evs2 = append(evs2, ev) },
	})
	if err != nil {
		t.Fatalf("warm FetchWithOptions failed: %v", err)
	}
	if err := <-serverErrs; err != nil {
		t.Fatalf("server attempt 2 failed: %v", err)
	}
	if res2.CatalogMode != mt5.CatalogModeCached || res2.PayloadBytes >= res1.PayloadBytes {
		t.Fatalf("expected smaller cached payload: mode=%q bytes=%d (full=%d)", res2.CatalogMode, res2.PayloadBytes, res1.PayloadBytes)
	}
	if !res2.Account.MarginAvailable || res2.Account.Margin != 46.67 {
		t.Fatalf("warm compact sync lost margin calculation: available=%v margin=%v", res2.Account.MarginAvailable, res2.Account.Margin)
	}
	if len(evs2) != 3 || evs2[2].CatalogMode != mt5.CatalogModeCached || evs2[2].PositionsCount != 2 {
		t.Fatalf("unexpected warm phase events: %+v", evs2)
	}
}

func TestFetchWithOptionsFallbackCompactVisibilityAndStickyCache(t *testing.T) {
	protocol.SetChallengeOverride(func(chal []byte) (uint64, error) {
		return 0x1234567890ABCDEF, nil
	})
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(10001001)
	const pass = "Synthetic123!"

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var connCount atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			n := connCount.Add(1)
			go func(c net.Conn, attempt int32) {
				defer c.Close()
				inState, outState, err := serveMT5Handshake(c, login, pass, false)
				if err != nil {
					return
				}
				hdr, err := protocol.ReadHeader(c)
				if err != nil {
					return
				}
				rawSync, err := protocol.ReadFramePayload(c, hdr.Length)
				if err != nil {
					return
				}
				_ = inState.Decode(rawSync, false)
				if attempt == 1 {
					// Simulate broker disconnecting on full catalog request.
					return
				}
				payload := buildMT5CFDPayload(login, false)
				enc := outState.Encode(payload)
				_ = protocol.WriteFrame(c, protocol.FrameHeader{
					Type: protocol.TypeInitialSync, Length: uint32(len(enc)), Sequence: 3, Flags: protocol.FlagFinal,
				}, enc)
			}(conn, n)
		}
	}()

	addr := l.Addr().(*net.TCPAddr)
	cfg := mt5.Config{IPAddress: addr.IP.String(), Port: addr.Port, Login: login, Password: pass, Server: "Synthetic-MT5"}
	cache := mt5.NewMarketCache()

	var events []mt5.SnapshotPhaseEvent
	res, err := mt5.FetchWithOptions(context.Background(), cfg, mt5.SnapshotOptions{
		Cache:   cache,
		OnPhase: func(ev mt5.SnapshotPhaseEvent) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatalf("fallback FetchWithOptions failed: %v", err)
	}
	if res.CatalogMode != mt5.CatalogModeFallbackCompact {
		t.Fatalf("CatalogMode = %q, want %q", res.CatalogMode, mt5.CatalogModeFallbackCompact)
	}
	if !cache.PreferCompact() {
		t.Fatal("cache should remember preferCompact after fallback")
	}
	// Attempt 1 (full, failed at account_sync with EOF) + Attempt 2 (fallback_compact, succeeded).
	if len(events) != 6 {
		t.Fatalf("expected 6 phase events across fallback, got %d: %+v", len(events), events)
	}
	if events[2].Phase != mt5.SnapshotAccountSync || events[2].CatalogMode != mt5.CatalogModeFull || events[2].NetErrClass != mt5.NetErrEOF {
		t.Fatalf("expected visible full failure before fallback, got %+v", events[2])
	}
	if events[5].Phase != mt5.SnapshotAccountSync || events[5].CatalogMode != mt5.CatalogModeFallbackCompact || events[5].Err != nil {
		t.Fatalf("expected visible fallback_compact success, got %+v", events[5])
	}

	// Next call uses sticky cached mode without triggering another fallback disconnect.
	before := connCount.Load()
	res2, err := mt5.FetchWithOptions(context.Background(), cfg, mt5.SnapshotOptions{Cache: cache})
	if err != nil {
		t.Fatalf("sticky cached fetch failed: %v", err)
	}
	if res2.CatalogMode != mt5.CatalogModeCached || connCount.Load() != before+1 {
		t.Fatalf("expected single cached connection, mode=%q conns=%d", res2.CatalogMode, connCount.Load()-before)
	}
}

func TestFetchWithOptionsDisableFallbackReturnsEOF(t *testing.T) {
	protocol.SetChallengeOverride(func(chal []byte) (uint64, error) {
		return 0x1234567890ABCDEF, nil
	})
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(10001001)
	const pass = "Synthetic123!"
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		inState, _, err := serveMT5Handshake(c, login, pass, false)
		if err != nil {
			return
		}
		hdr, _ := protocol.ReadHeader(c)
		raw, _ := protocol.ReadFramePayload(c, hdr.Length)
		_ = inState.Decode(raw, false)
	}()

	addr := l.Addr().(*net.TCPAddr)
	cfg := mt5.Config{IPAddress: addr.IP.String(), Port: addr.Port, Login: login, Password: pass, Server: "Synthetic-MT5"}
	_, err = mt5.FetchWithOptions(context.Background(), cfg, mt5.SnapshotOptions{DisableFallback: true})
	if !errors.Is(err, mt5.ErrConnection) || mt5.NetErrorClass(err) != mt5.NetErrEOF {
		t.Fatalf("expected ErrConnection/eof, got err=%v class=%q", err, mt5.NetErrorClass(err))
	}
}

func TestHistoryDealsDiagnosticsAndErrorClasses(t *testing.T) {
	protocol.SetChallengeOverride(func(chal []byte) (uint64, error) {
		return 0x1234567890ABCDEF, nil
	})
	defer protocol.SetChallengeOverride(nil)

	const login = uint64(10001001)
	const pass = "Synthetic123!"
	const start, end = uint32(1_795_132_800), uint32(1_795_219_200)

	validRow := historyTrade(login, int64(start)*1000+500)
	emptyMode1Trailing := append(bytes.Clone(historyReply(nil)[:21]), 0x99)
	binary.LittleEndian.PutUint32(emptyMode1Trailing[17:21], 1)

	unknownGroupMode := historyReply(nil)[:21]
	binary.LittleEndian.PutUint32(unknownGroupMode[17:21], 99)

	wrongLogin := historyReply(historyTrade(login+9, int64(start)*1000+500))
	trailing := append(historyReply(validRow), 0x42)
	truncatedRow := historyReply(validRow)[:30]
	manifestMissing := historyReplyWithManifest(validRow)
	binary.LittleEndian.PutUint64(manifestMissing[25:33], 999999)
	oversizedManifest := historyReplyWithManifest(validRow)
	binary.LittleEndian.PutUint32(oversizedManifest[21:25], math.MaxUint32)

	cases := []struct {
		name       string
		flags      uint16
		payload    []byte
		closeEarly bool
		wantClass  mt5.NetErrClass
		wantDetail string
		wantSent   error
	}{
		{"eof_before_deals", 0, nil, true, mt5.NetErrEOF, "", mt5.ErrConnection},
		{"decompression_failed", protocol.FlagFinal | protocol.FlagCompressed, []byte{0, 1}, false, mt5.NetErrDecompressionFailed, "lzo_header_truncated", mt5.ErrProtocol},
		{"truncated_deal_row", protocol.FlagFinal, truncatedRow, false, mt5.NetErrTruncatedFrame, "deals_row_truncated", mt5.ErrProtocol},
		{"mode1_trailing_bytes", protocol.FlagFinal, emptyMode1Trailing, false, mt5.NetErrProtocolMismatch, "deals_trailing_bytes", mt5.ErrProtocol},
		{"unknown_group_mode", protocol.FlagFinal, unknownGroupMode, false, mt5.NetErrProtocolMismatch, "deals_unknown_group_mode", mt5.ErrProtocol},
		{"login_mismatch", protocol.FlagFinal, wrongLogin, false, mt5.NetErrProtocolMismatch, "deals_login_mismatch", mt5.ErrProtocol},
		{"trailing_bytes", protocol.FlagFinal, trailing, false, mt5.NetErrProtocolMismatch, "deals_trailing_bytes", mt5.ErrProtocol},
		{"manifest_ticket_missing", protocol.FlagFinal, manifestMissing, false, mt5.NetErrProtocolMismatch, "deals_manifest_ticket_missing", mt5.ErrProtocol},
		{"manifest_count_limit", protocol.FlagFinal, oversizedManifest, false, mt5.NetErrFrameLimit, "deals_manifest_count_limit", mt5.ErrResourceLimit},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			go func() {
				c, err := l.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				inState, outState, err := serveMT5Handshake(c, login, pass, false)
				if err != nil {
					return
				}
				hdr, _ := protocol.ReadHeader(c)
				rawSync, _ := protocol.ReadFramePayload(c, hdr.Length)
				_ = inState.Decode(rawSync, false)

				syncReply := make([]byte, 8000)
				syncReply[999] = protocol.AccountRecordTag
				rec := syncReply[1000 : 1000+protocol.AccountRecordSize]
				binary.LittleEndian.PutUint64(rec[0:8], login)
				encSync := outState.Encode(syncReply)
				_ = protocol.WriteFrame(c, protocol.FrameHeader{Type: protocol.TypeInitialSync, Length: uint32(len(encSync)), Sequence: 3, Flags: protocol.FlagFinal}, encSync)

				hdr, _ = protocol.ReadHeader(c)
				rawHist, _ := protocol.ReadFramePayload(c, hdr.Length)
				_ = inState.Decode(rawHist, false)
				if tc.closeEarly {
					return
				}
				encHist := outState.Encode(tc.payload)
				_ = protocol.WriteFrame(c, protocol.FrameHeader{
					Type: protocol.TypeHistory, Length: uint32(len(encHist)), Sequence: hdr.Sequence, Flags: tc.flags,
				}, encHist)
			}()

			addr := l.Addr().(*net.TCPAddr)
			cfg := mt5.Config{IPAddress: addr.IP.String(), Port: addr.Port, Login: login, Password: pass, Server: "Synthetic-MT5"}
			var phaseEvents []mt5.HistoryPhaseEvent
			_, err = mt5.FetchHistoryWithOptions(context.Background(), cfg, mt5.HistoryRange{Start: start, End: end}, mt5.HistoryOptions{
				OnPhaseEvent: func(ev mt5.HistoryPhaseEvent) {
					phaseEvents = append(phaseEvents, ev)
				},
			})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !errors.Is(err, tc.wantSent) {
				t.Fatalf("error = %v, want sentinel %v", err, tc.wantSent)
			}
			if got := mt5.NetErrorClass(err); got != tc.wantClass {
				t.Fatalf("NetErrorClass = %q, want %q (err=%v)", got, tc.wantClass, err)
			}
			if got := mt5.ErrorDetail(err); got != tc.wantDetail {
				t.Fatalf("ErrorDetail = %q, want %q (err=%v)", got, tc.wantDetail, err)
			}
			var histErr *mt5.HistoryError
			if !errors.As(err, &histErr) || histErr.Phase != mt5.HistoryDeals || histErr.NetErrClass != tc.wantClass || histErr.Detail != tc.wantDetail {
				t.Fatalf("unexpected HistoryError metadata: %+v", histErr)
			}
			last := phaseEvents[len(phaseEvents)-1]
			if last.Phase != mt5.HistoryDeals || last.NetErrClass != tc.wantClass || last.Detail != tc.wantDetail {
				t.Fatalf("unexpected deals HistoryPhaseEvent: %+v", last)
			}
			// Ensure redacted error text never leaks IP, password, or login.
			for _, sensitive := range []string{addr.IP.String(), pass, "10001001"} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatalf("error text leaked sensitive data %q: %s", sensitive, err.Error())
				}
			}
		})
	}
}

func TestMT5NetErrorClassAndMarketCacheConcurrency(t *testing.T) {
	if got := mt5.NetErrorClass(nil); got != mt5.NetErrNone {
		t.Fatalf("nil class = %q", got)
	}
	if got := mt5.ErrorDetail(nil); got != "" {
		t.Fatalf("nil detail = %q", got)
	}
	rawCases := []struct {
		name string
		err  error
		want mt5.NetErrClass
	}{
		{"dial_timeout", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt5.NetErrDialTimeout},
		{"read_timeout", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt5.NetErrReadTimeout},
		{"write_timeout", &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}, mt5.NetErrWriteTimeout},
		{"conn_refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, mt5.NetErrConnRefused},
		{"conn_reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, mt5.NetErrConnReset},
		{"eof", fmt.Errorf("%w: %w", protocol.ErrPeerClosed, io.EOF), mt5.NetErrEOF},
		{"unexpected_eof", fmt.Errorf("%w: %w", protocol.ErrPeerClosed, io.ErrUnexpectedEOF), mt5.NetErrUnexpectedEOF},
		{"frame_limit", protocol.ErrFrameTooLarge, mt5.NetErrFrameLimit},
		{"protocol_mismatch", protocol.ErrProtocolMismatch, mt5.NetErrProtocolMismatch},
		{"truncated_frame", protocol.ErrTruncatedFrame, mt5.NetErrTruncatedFrame},
		{"decompression_failed", protocol.ErrDecompressionFailed, mt5.NetErrDecompressionFailed},
		{"auth_rejected", protocol.ErrAuthFailed, mt5.NetErrAuthRejected},
		{"canceled", context.Canceled, mt5.NetErrOther},
	}
	for _, tc := range rawCases {
		if got := mt5.NetErrorClass(tc.err); got != tc.want {
			t.Fatalf("%s: NetErrorClass = %q, want %q", tc.name, got, tc.want)
		}
	}

	// Verify conn_refused on closed loopback port has no IP leakage.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().(*net.TCPAddr)
	_ = closedLn.Close()
	_, err = mt5.FetchWithOptions(context.Background(), mt5.Config{
		IPAddress: closedAddr.IP.String(), Port: closedAddr.Port, Login: 1, Password: "Synthetic123!", Server: "Synthetic-MT5",
	}, mt5.SnapshotOptions{})
	if !errors.Is(err, mt5.ErrConnection) || mt5.NetErrorClass(err) != mt5.NetErrConnRefused {
		t.Fatalf("closed port error = %v, class = %q", err, mt5.NetErrorClass(err))
	}
	if strings.Contains(err.Error(), closedAddr.IP.String()) {
		t.Fatalf("dial error leaked IP address: %s", err.Error())
	}

	// Verify auth_rejected on bad server proof.
	badLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer badLn.Close()
	go func() {
		c, err := badLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _, _ = serveMT5Handshake(c, 10001001, "Synthetic123!", true)
	}()
	badAddr := badLn.Addr().(*net.TCPAddr)
	_, err = mt5.Probe(context.Background(), mt5.Config{
		IPAddress: badAddr.IP.String(), Port: badAddr.Port, Login: 10001001, Password: "Synthetic123!", Server: "Synthetic-MT5",
	})
	if !errors.Is(err, mt5.ErrRejected) || mt5.NetErrorClass(err) != mt5.NetErrAuthRejected {
		t.Fatalf("bad proof error = %v, class = %q", err, mt5.NetErrorClass(err))
	}

	// Verify read_timeout when server stalls during handshake.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stallDone := make(chan struct{})
	go func() {
		defer close(stallDone)
		c, err := stallLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	}()
	stallAddr := stallLn.Addr().(*net.TCPAddr)
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = mt5.FetchWithOptions(timeoutCtx, mt5.Config{
		IPAddress: stallAddr.IP.String(), Port: stallAddr.Port, Login: 10001001, Password: "Synthetic123!", Server: "Synthetic-MT5",
	}, mt5.SnapshotOptions{})
	_ = stallLn.Close()
	<-stallDone
	if !errors.Is(err, context.DeadlineExceeded) || mt5.NetErrorClass(err) != mt5.NetErrReadTimeout {
		t.Fatalf("handshake stall error = %v, class = %q", err, mt5.NetErrorClass(err))
	}

	// Verify MarketCache thread safety.
	cache := mt5.NewMarketCacheWithDescriptor(mt5.DefaultMarketCache())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				_ = cache.Descriptor()
				_ = cache.PreferCompact()
				_ = cache.HasMarginSpecs()
				if (id+j)%3 == 0 {
					cache.SetDescriptor(mt5.DefaultMarketCache())
				} else if j == 25 && id == 0 {
					cache.Reset()
				}
			}
		}(i)
	}
	wg.Wait()
	if !slices.Equal(mt5.DefaultMarketCache(), protocol.DefaultMarketCache) {
		t.Fatal("DefaultMarketCache mismatch")
	}
}
