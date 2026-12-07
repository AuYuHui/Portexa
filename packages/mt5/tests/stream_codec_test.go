package mt5_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"portexa/mt5"
	"portexa/mt5/internal/protocol"
)

func TestTickStream0x32MultiTickAndMasks(t *testing.T) {
	ticks := []protocol.TickRecord{
		{SymbolID: 101, TimeSec: 1765000001, TimeMS: 1765000001250, Mask: 0xC3, HasBid: true, HasAsk: true, BidRaw: 265025, AskRaw: 265045, Field44: 7},
		{SymbolID: 101, TimeSec: 1765000002, TimeMS: 1765000002100, Mask: 0xC1, HasBid: true, BidRaw: 265030, Field44: 8},
		{SymbolID: 101, TimeSec: 1765000002, TimeMS: 1765000002300, Mask: 0xC2, HasAsk: true, AskRaw: 265055, Field44: 9},
		{SymbolID: 101, TimeSec: 1765000002, TimeMS: 1765000002500, Mask: 0xC0, Field44: 10},
		{SymbolID: 202, TimeSec: 1765000003, TimeMS: 1765000003999, Mask: 0x16B, HasBid: true, HasAsk: true, HasVolume: true, BidRaw: 108512, AskRaw: 108525, BankOrFlags: 3, VolumeExt: 5_000_012_345},
	}

	encoded, err := protocol.EncodeTickStream0x32(ticks)
	if err != nil {
		t.Fatalf("EncodeTickStream0x32 failed: %v", err)
	}
	decoded, err := protocol.DecodeTickStream0x32(encoded)
	if err != nil {
		t.Fatalf("DecodeTickStream0x32 failed: %v", err)
	}
	if len(decoded) != len(ticks) {
		t.Fatalf("decoded %d ticks, want %d", len(decoded), len(ticks))
	}
	for i, want := range ticks {
		got := decoded[i]
		if got.SymbolID != want.SymbolID || got.TimeSec != want.TimeSec || got.TimeMS != want.TimeMS ||
			got.Mask != want.Mask || got.HasBid != want.HasBid || got.HasAsk != want.HasAsk ||
			got.BidRaw != want.BidRaw || got.AskRaw != want.AskRaw ||
			got.HasVolume != want.HasVolume || got.VolumeExt != want.VolumeExt {
			t.Fatalf("tick[%d] mismatch:\n got=%+v\nwant=%+v", i, got, want)
		}
	}

	// Verify ScalePrice matches 0x10015e768.
	if p := protocol.ScalePrice(265025, 2); p != 2650.25 {
		t.Fatalf("ScalePrice(265025, 2) = %v, want 2650.25", p)
	}
	if p := protocol.ScalePrice(108512, 5); math.Abs(p-1.08512) > 1e-12 {
		t.Fatalf("ScalePrice(108512, 5) = %v, want 1.08512", p)
	}

	// Verify forward compatibility: unknown high mask bits >= 0x200 are skipped cleanly.
	w := protocol.NewBitStreamWriter()
	_ = w.WriteVarUint(77, 4)         // symbol_id
	_ = w.WriteVarUint(1765000010, 8) // time_sec
	_ = w.WriteVarUint(0xA03, 8)      // bid + ask + unknown bits 0x200 & 0x800
	_ = w.WriteVarUint(150000, 8)     // bid
	_ = w.WriteVarUint(150010, 8)     // ask
	_ = w.WriteVarUint(42, 8)         // unknown bit 0x200
	_ = w.WriteVarUint(99, 8)         // unknown bit 0x800
	w.AlignNextByte()
	compat, err := protocol.DecodeTickStream0x32(w.Bytes())
	if err != nil || len(compat) != 1 || compat[0].BidRaw != 150000 || compat[0].AskRaw != 150010 {
		t.Fatalf("forward-compat decode failed: ticks=%+v err=%v", compat, err)
	}
}

func TestQuoteSnapshot0x33Decode(t *testing.T) {
	want := []protocol.QuoteSnapshotRecord{
		{SymbolID: 101, Mask: 0x0430003F, TimeSec: 1765000000, HasBid: true, HasAsk: true, HasLast: true, BidRaw: 377423, AskRaw: 377445, LastRaw: 377430},
		{SymbolID: 202, Mask: 0x03, TimeSec: 1765000000, HasBid: true, HasAsk: true, BidRaw: 108510, AskRaw: 108522},
	}
	enc, err := protocol.EncodeQuoteSnapshot0x33(want)
	if err != nil {
		t.Fatalf("EncodeQuoteSnapshot0x33 failed: %v", err)
	}
	got, err := protocol.DecodeQuoteSnapshot0x33(enc)
	if err != nil || len(got) != 2 {
		t.Fatalf("DecodeQuoteSnapshot0x33 got=%+v err=%v", got, err)
	}
	if got[0].SymbolID != 101 || got[0].BidRaw != 377423 || got[0].AskRaw != 377445 || got[1].SymbolID != 202 || got[1].AskRaw != 108522 {
		t.Fatalf("snapshot mismatch: %+v", got)
	}
}

func TestSubscribe0x69CodecAndReadOnlyAllowlist(t *testing.T) {
	req := protocol.BuildSubscribeQuotesPayload([]uint32{101, 202, 303})
	if len(req) != 17 || req[0] != 0x09 || binary.LittleEndian.Uint32(req[1:5]) != 3 {
		t.Fatalf("unexpected 0x69 request: len=%d bytes=%x", len(req), req)
	}
	if err := protocol.ValidateReadOnlyOutbound(protocol.TypeSubscribeQuotes, req); err != nil {
		t.Fatalf("valid 0x69 blocked: %v", err)
	}

	// Build verified 33B ack for 3 symbols: status(4) + subtag(1) + count(4) + 3*8.
	ackRaw := make([]byte, 33)
	ackRaw[4] = 0x09
	binary.LittleEndian.PutUint32(ackRaw[5:9], 3)
	for i, id := range []uint32{101, 202, 303} {
		binary.LittleEndian.PutUint32(ackRaw[9+i*8:13+i*8], id)
		binary.LittleEndian.PutUint32(ackRaw[13+i*8:17+i*8], 0x000a0200)
	}
	ack, err := protocol.ParseSubscribeQuotesAck(ackRaw)
	if err != nil || ack.Status != 0 || len(ack.Entries) != 3 || ack.Entries[2].SymbolID != 303 {
		t.Fatalf("ParseSubscribeQuotesAck failed: ack=%+v err=%v", ack, err)
	}

	// Read-only allowlist MUST block all trading/unknown frame types before encryption.
	blocked := []struct {
		name    string
		msgType uint8
		payload []byte
	}{
		{"trade_order_send_0x67", 0x67, make([]byte, 32)},
		{"trade_cmd_0x68", 0x68, make([]byte, 32)},
		{"unknown_0x0E", 0x0E, nil},
		{"nonzero_keepalive", protocol.TypeKeepalive, []byte{1}},
		{"nonzero_maint", protocol.TypeMaint1F, []byte{1}},
		{"bad_history_subcmd", protocol.TypeHistory, make([]byte, 21)},
		{"bad_subscribe_len", protocol.TypeSubscribeQuotes, []byte{0x09, 1, 0, 0, 0}},
	}
	for _, tc := range blocked {
		if err := protocol.ValidateReadOnlyOutbound(tc.msgType, tc.payload); !errors.Is(err, protocol.ErrReadOnlyViolation) {
			t.Fatalf("%s: expected ErrReadOnlyViolation, got %v", tc.name, err)
		}
	}
}

func buildPump0x13Payload(login uint64, balance, credit float64, leverage uint32, currency string) []byte {
	// Verified 3217B layout: 1(subtag) + 220(header) + 2996(AccountRecord) = 3217B.
	buf := make([]byte, 3217)
	buf[0] = protocol.PumpSubtagUsers
	rec := buf[221 : 221+protocol.AccountRecordSize]
	binary.LittleEndian.PutUint64(rec[0:8], login)
	binary.LittleEndian.PutUint32(rec[456:460], protocol.InvestorFlag)
	binary.LittleEndian.PutUint64(rec[1836:1844], math.Float64bits(balance))
	binary.LittleEndian.PutUint64(rec[1844:1852], math.Float64bits(credit))
	binary.LittleEndian.PutUint32(rec[2020:2024], leverage)
	copy(rec[336:368], protocol.EncodeUTF16LE(currency))
	return buf
}

func buildPumpOrderPayload(subtag uint8, login uint64, ord mt5.PendingOrder) []byte {
	// Verified 793B layout: 1(subtag) + 4(count=1) + 116(hdr) + 672(OrderRecord) = 793B.
	buf := make([]byte, 793)
	buf[0] = subtag
	binary.LittleEndian.PutUint32(buf[1:5], 1)
	row := buf[121 : 121+672]
	binary.LittleEndian.PutUint64(row[0:8], ord.Ticket)
	binary.LittleEndian.PutUint64(row[72:80], login)
	binary.LittleEndian.PutUint32(row[104:108], ord.SetupTime)
	copy(row[120:184], protocol.EncodeUTF16LE(ord.Symbol))
	binary.LittleEndian.PutUint32(row[184:188], ord.Type)
	binary.LittleEndian.PutUint64(row[192:200], math.Float64bits(ord.Price))
	binary.LittleEndian.PutUint64(row[200:208], math.Float64bits(ord.CurrentPrice))
	binary.LittleEndian.PutUint64(row[208:216], math.Float64bits(ord.SL))
	binary.LittleEndian.PutUint64(row[216:224], math.Float64bits(ord.TP))
	binary.LittleEndian.PutUint64(row[224:232], ord.RemainingVolumeUnits)
	binary.LittleEndian.PutUint64(row[288:296], ord.Ticket)
	binary.LittleEndian.PutUint32(row[368:372], ord.Digits)
	return buf
}

func buildPump0x21Payload(login uint64, dealRow []byte, posRow []byte) []byte {
	// Verified 1765B layout: 1(subtag)+4(count)+152(hdr)+672(Deal)+672(Pos)+192(assoc)+64(ext)+4(l1)+4(l2) = 1765B.
	buf := make([]byte, 1765)
	buf[0] = protocol.PumpSubtagDealsAndPositions
	binary.LittleEndian.PutUint32(buf[1:5], 1)
	if len(dealRow) == 672 {
		copy(buf[5+152:5+152+672], dealRow)
	}
	if len(posRow) == 672 {
		copy(buf[5+152+672:5+152+672+672], posRow)
	}
	return buf
}

func TestPump0x37VerifiedSizesAndParsing(t *testing.T) {
	const login = uint64(77770001)

	// 1. 0x13 users (3217B)
	p13, err := protocol.ParsePump0x37(buildPump0x13Payload(login, 12345.67, 100.5, 500, "USD"), login)
	if err != nil || p13.Account == nil || p13.Account.Balance != 12345.67 || p13.Account.Credit != 100.5 || p13.Account.Leverage != 500 {
		t.Fatalf("0x13 parse failed: msg=%+v err=%v", p13, err)
	}

	// 2. 0x1F active order (793B) & 0x20 order history removal (793B)
	ord := mt5.PendingOrder{Ticket: 9001, Symbol: "EURUSD", Type: 2, Digits: 5, SetupTime: 1765000000, RemainingVolumeUnits: 10_000_000, Price: 1.08000}
	p1F, err := protocol.ParsePump0x37(buildPumpOrderPayload(protocol.PumpSubtagOrders, login, ord), login)
	if err != nil || len(p1F.Orders) != 1 || p1F.Orders[0].Removed || p1F.Orders[0].Order.Ticket != 9001 || p1F.Orders[0].Order.Price != 1.08000 {
		t.Fatalf("0x1F parse failed: msg=%+v err=%v", p1F, err)
	}
	p20, err := protocol.ParsePump0x37(buildPumpOrderPayload(protocol.PumpSubtagOrderHistory, login, ord), login)
	if err != nil || len(p20.Orders) != 1 || !p20.Orders[0].Removed || p20.Orders[0].Order.Ticket != 9001 {
		t.Fatalf("0x20 parse failed: msg=%+v err=%v", p20, err)
	}

	// 3. 0x21 deals_and_positions (exact 1765B)
	dealRow := historyTrade(login, 1765000100500)
	posRow := buildSyntheticPositionRow672(login, mt5.Position{
		ID: 3001, Identifier: 3001, NativeTicket: 3001, Symbol: "TESTUSD",
		Side: 0, Digits: 2, VolumeUnits: 5_000_000, OpenPrice: 2650.0, CurrentPrice: 2651.0,
		Profit: 50.0, RateProfit: 1.0, ContractSize: 100.0, CurrencyDigits: 2,
	})
	p21, err := protocol.ParsePump0x37(buildPump0x21Payload(login, dealRow, posRow), login)
	if err != nil || len(p21.DealPositions) != 1 {
		t.Fatalf("0x21 parse failed: msg=%+v err=%v", p21, err)
	}
	dp := p21.DealPositions[0]
	if !dp.HasDeal || dp.Deal.Ticket != 2001 || !dp.HasPosition || dp.Position.Identifier != 3001 || dp.Position.ContractSize != 100.0 {
		t.Fatalf("unexpected 0x21 item: %+v", dp)
	}
}

func TestFrameDemuxerReassemblyAndKeepaliveValidation(t *testing.T) {
	var table [256]byte
	for i := range table {
		table[i] = byte((i*17 + 29) & 0xFF)
	}
	enc := protocol.NewRollingPayload(table)
	var wire bytes.Buffer

	// Interleave: fragment 1 of 0x65(seq=8), then 0x0A(seq=1), then complete 0x32(seq=2), then fragment 2 of 0x65(seq=8).
	p1 := enc.Encode([]byte("hello-"))
	_ = protocol.WriteFrame(&wire, protocol.FrameHeader{Type: protocol.TypeHistory, Length: uint32(len(p1)), Sequence: 8, Flags: 0}, p1)
	_ = protocol.WriteFrame(&wire, protocol.FrameHeader{Type: protocol.TypeKeepalive, Length: 0, Sequence: 1, Flags: protocol.FlagFinal}, nil)
	tPayload := enc.Encode([]byte{1, 2, 3, 4})
	_ = protocol.WriteFrame(&wire, protocol.FrameHeader{Type: protocol.TypeTickStream, Length: uint32(len(tPayload)), Sequence: 2, Flags: protocol.FlagFinal}, tPayload)
	p2 := enc.Encode([]byte("world"))
	_ = protocol.WriteFrame(&wire, protocol.FrameHeader{Type: protocol.TypeHistory, Length: uint32(len(p2)), Sequence: 8, Flags: protocol.FlagFinal}, p2)

	demux := protocol.NewFrameDemuxer(protocol.NewRollingPayload(table))
	m1, err := demux.NextMessage(&wire)
	if err != nil || m1.Type != protocol.TypeKeepalive || m1.Sequence != 1 {
		t.Fatalf("m1 = %+v, err=%v", m1, err)
	}
	m2, err := demux.NextMessage(&wire)
	if err != nil || m2.Type != protocol.TypeTickStream || !bytes.Equal(m2.Payload, []byte{1, 2, 3, 4}) {
		t.Fatalf("m2 = %+v, err=%v", m2, err)
	}
	m3, err := demux.NextMessage(&wire)
	if err != nil || m3.Type != protocol.TypeHistory || m3.Sequence != 8 || string(m3.Payload) != "hello-world" {
		t.Fatalf("m3 = %+v, err=%v", m3, err)
	}
	if demux.FramesRead() != 4 {
		t.Fatalf("FramesRead = %d, want 4", demux.FramesRead())
	}

	// Non-zero 0x0A keepalive must be rejected.
	var badWire bytes.Buffer
	_ = protocol.WriteFrame(&badWire, protocol.FrameHeader{Type: protocol.TypeKeepalive, Length: 1, Sequence: 9, Flags: protocol.FlagFinal}, []byte{0x42})
	if _, err := demux.NextMessage(&badWire); !errors.Is(err, protocol.ErrProtocolMismatch) {
		t.Fatalf("expected ErrProtocolMismatch for non-zero keepalive, got %v", err)
	}
}
