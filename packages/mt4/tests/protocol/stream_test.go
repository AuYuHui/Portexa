package protocol_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	. "portexa/mt4/internal/protocol"
)

func literalLZOBlock(data []byte) []byte {
	var block []byte
	if len(data) < 239 {
		block = append(block, byte(len(data)+17))
	} else {
		block = append(block, 0)
		length := len(data) - 18
		for length > 255 {
			block = append(block, 0)
			length -= 255
		}
		block = append(block, byte(length))
	}
	block = append(block, data...)
	block = append(block, 17, 0, 0)
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(data)))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(block)))
	return append(out, block...)
}

func TestParseSymbolsVerifiedOffsetsAndIndexMapping(t *testing.T) {
	rec := make([]byte, SymbolStride)
	copy(rec[0x00:], "XAUUSD")
	copy(rec[0x58:], "XAU")
	binary.LittleEndian.PutUint32(rec[0x64:], 5)
	binary.LittleEndian.PutUint32(rec[0x68:], 2)
	binary.LittleEndian.PutUint32(rec[0x6c:], 2)
	binary.LittleEndian.PutUint32(rec[0x74:], 65) // verified symbol_index (count)
	binary.LittleEndian.PutUint32(rec[0x78:], 29) // count_original (must NOT be used)
	binary.LittleEndian.PutUint32(rec[0x654:], ProfitModeCFD)
	binary.LittleEndian.PutUint32(rec[0x678:], 15) // ConSymbol.spread (must NOT be parsed as profit_mode)
	binary.LittleEndian.PutUint64(rec[0x6a8:], math.Float64bits(100))
	binary.LittleEndian.PutUint64(rec[0x6b0:], math.Float64bits(1.25))
	binary.LittleEndian.PutUint64(rec[0x6b8:], math.Float64bits(0.01))
	binary.LittleEndian.PutUint32(rec[0x6c8:], 1)
	binary.LittleEndian.PutUint64(rec[0x6f0:], math.Float64bits(0.01))
	copy(rec[0x718:], "USD")

	specs, err := ParseSymbols(rec)
	if err != nil || len(specs) != 1 {
		t.Fatalf("ParseSymbols failed: err=%v len=%d", err, len(specs))
	}
	s := specs[0]
	if s.Symbol != "XAUUSD" || s.Currency != "XAU" || s.MarginCurrency != "USD" ||
		s.GroupType != 5 || s.Digits != 2 || s.TradeMode != 2 ||
		!s.HasValidIndex || s.SymbolIndex != 65 ||
		s.ProfitMode != ProfitModeCFD || s.ContractSize != 100 ||
		s.TickValue != 1.25 || s.TickSize != 0.01 || s.MarginMode != 1 || s.Point != 0.01 {
		t.Fatalf("parsed SymbolSpec mismatch: %+v", s)
	}
	if _, err := ParseSymbols(rec[:SymbolStride-1]); err == nil {
		t.Fatal("truncated symbol table was accepted")
	}
}

func TestParseTradeConvRateAndProfitModes(t *testing.T) {
	raw := make([]byte, TradeRecordSize)
	binary.LittleEndian.PutUint32(raw, 1001)
	copy(raw[8:20], "XAUUSD")
	binary.LittleEndian.PutUint32(raw[0x14:], 2)
	binary.LittleEndian.PutUint32(raw[0x18:], 0) // buy
	binary.LittleEndian.PutUint32(raw[0x1c:], 1) // 0.01 lot
	binary.LittleEndian.PutUint32(raw[0x20:], 1700000000)
	binary.LittleEndian.PutUint64(raw[0x28:], math.Float64bits(3770.00))
	binary.LittleEndian.PutUint64(raw[0x50:], math.Float64bits(100.0)) // USC conv_rates[0]
	binary.LittleEndian.PutUint64(raw[0x78:], math.Float64bits(3775.15))

	recs, err := ParseTradeRecords(raw)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ParseTradeRecords failed: %v", err)
	}
	if recs[0].ConvRate != 100.0 {
		t.Fatalf("ConvRate = %v, want 100.0", recs[0].ConvRate)
	}

	// Forex (profit_mode=0) on USC account: (3775.15 - 3770.00) * 0.01 * 100 * 100 = 515.00
	forexSpec := SymbolSpec{ProfitMode: ProfitModeForex, ContractSize: 100}
	profit, ok := CalculatePositionProfit(recs[0], forexSpec, 3775.15, 0)
	if !ok || profit != 515.00 {
		t.Fatalf("Forex USC buy profit = (%v, %v), want (515.00, true)", profit, ok)
	}

	// CFD (profit_mode=1) sell: (198 - 200) * (-1) * 0.50 * 10 * 1.0 = 10.00
	cfdOrder := TradeInfo{Command: 1, VolumeHundredths: 50, OpenPrice: 200.0, ConvRate: 1.0}
	cfdSpec := SymbolSpec{ProfitMode: ProfitModeCFD, ContractSize: 10}
	profit, ok = CalculatePositionProfit(cfdOrder, cfdSpec, 198.0, 0)
	if !ok || profit != 10.00 {
		t.Fatalf("CFD sell profit = (%v, %v), want (10.00, true)", profit, ok)
	}

	// Futures (profit_mode=2) buy: ((5001.50 - 5000.00) / 0.25) * 12.5 * 2.00 * 1.0 = 150.00
	futOrder := TradeInfo{Command: 0, VolumeHundredths: 200, OpenPrice: 5000.0, ConvRate: 1.0}
	futSpec := SymbolSpec{ProfitMode: ProfitModeFutures, TickSize: 0.25, TickValue: 12.5}
	profit, ok = CalculatePositionProfit(futOrder, futSpec, 5001.50, 0)
	if !ok || profit != 150.00 {
		t.Fatalf("Futures buy profit = (%v, %v), want (150.00, true)", profit, ok)
	}

	// Non-finite ConvRate must be rejected by ParseTradeRecords.
	binary.LittleEndian.PutUint64(raw[0x50:], math.Float64bits(math.NaN()))
	if _, err := ParseTradeRecords(raw); err == nil {
		t.Fatal("non-finite ConvRate was accepted")
	}
}

func TestGroupSpreadDiffParsingAndSafeAdjustment(t *testing.T) {
	acctRaw := make([]byte, AccountBaseSize)
	copy(acctRaw[ConGroupOffset:], "DEMO-STD")
	// Set secgroups[3].spread_diff = 10 at 0x2f0 + 3*0x70 + 0x2c
	off := ConGroupSecOffset + 3*ConGroupSecStride + ConGroupSecSpreadDiffOffset
	binary.LittleEndian.PutUint32(acctRaw[off:], uint32(10))
	// Set secgroups[4].spread_diff = 11 (odd)
	offOdd := ConGroupSecOffset + 4*ConGroupSecStride + ConGroupSecSpreadDiffOffset
	binary.LittleEndian.PutUint32(acctRaw[offOdd:], uint32(11))

	if got := GroupNameFromAccount(acctRaw); got != "DEMO-STD" {
		t.Fatalf("GroupNameFromAccount = %q, want DEMO-STD", got)
	}
	diffs, ok := ParseGroupSpreadDiffs(acctRaw)
	if !ok || diffs[3] != 10 || diffs[4] != 11 {
		t.Fatalf("ParseGroupSpreadDiffs = (%v, %d, %d), want (true, 10, 11)", ok, diffs[3], diffs[4])
	}

	xau := SymbolSpec{Digits: 2, Point: 0.01}
	bid, ask := ApplySpreadDiff(xau, 10, 3775.20, 3775.40)
	if bid != 3775.15 || ask != 3775.45 {
		t.Fatalf("ApplySpreadDiff(10) = (%v, %v), want (3775.15, 3775.45)", bid, ask)
	}
	bid, ask = ApplySpreadDiff(xau, 11, 3775.20, 3775.40)
	if bid != 3775.15 || ask != 3775.46 {
		t.Fatalf("ApplySpreadDiff(11) = (%v, %v), want (3775.15, 3775.46)", bid, ask)
	}
	// Unsafe negative spread_diff that would invert ask < bid preserves raw quote.
	bid, ask = ApplySpreadDiff(xau, -50, 3775.20, 3775.40)
	if bid != 3775.20 || ask != 3775.40 {
		t.Fatalf("unsafe inverting spread_diff was applied: (%v, %v)", bid, ask)
	}
	// Absurd spread_diff preserves raw quote.
	bid, ask = ApplySpreadDiff(xau, 500000, 3775.20, 3775.40)
	if bid != 3775.20 || ask != 3775.40 {
		t.Fatalf("absurd spread_diff was applied: (%v, %v)", bid, ask)
	}
}

func TestReadPushFrameChainedStreamAllVerifiedOpcodes(t *testing.T) {
	var plain bytes.Buffer

	// 1. 0x02 keepalive
	plain.WriteByte(OpcodeKeepalive)

	// 2. 0x97 ticks: one normal tick + one time==0 daily high/low
	plain.Write([]byte{OpcodeTicks, 2})
	tick1 := make([]byte, TickRecordSize)
	binary.LittleEndian.PutUint16(tick1[0:2], 65)
	binary.LittleEndian.PutUint32(tick1[2:6], 1700000123)
	binary.LittleEndian.PutUint32(tick1[6:10], math.Float32bits(3775.25))
	binary.LittleEndian.PutUint32(tick1[10:14], math.Float32bits(3775.50))
	plain.Write(tick1)

	tickDaily := make([]byte, TickRecordSize)
	binary.LittleEndian.PutUint16(tickDaily[0:2], 65)
	binary.LittleEndian.PutUint32(tickDaily[2:6], 0) // time == 0 -> uint32 daily high/low!
	binary.LittleEndian.PutUint32(tickDaily[6:10], 382297)
	binary.LittleEndian.PutUint32(tickDaily[10:14], 375449)
	plain.Write(tickDaily)

	// 3. 0x9b trade update (272B LZO)
	row := make([]byte, TradeUpdateRecordSize)
	binary.LittleEndian.PutUint32(row[0x00:], 7)
	binary.LittleEndian.PutUint32(row[0x04:], 1) // action=delete/close
	binary.LittleEndian.PutUint64(row[0x18:], math.Float64bits(2500.50))
	binary.LittleEndian.PutUint64(row[0x20:], math.Float64bits(10.00))
	tr := row[0x30:]
	binary.LittleEndian.PutUint32(tr[0x00:], 9001)
	copy(tr[0x08:], "XAUUSD")
	binary.LittleEndian.PutUint32(tr[0x14:], 2)
	binary.LittleEndian.PutUint32(tr[0x18:], 0) // buy
	binary.LittleEndian.PutUint32(tr[0x1c:], 10)
	binary.LittleEndian.PutUint32(tr[0x20:], 1700000000)
	binary.LittleEndian.PutUint32(tr[0x40:], 1700000500) // closed
	plain.WriteByte(OpcodeTradeUpdates)
	plain.Write(literalLZOBlock(row))

	// 4. 0x9a symbol update (1936B LZO)
	sym := make([]byte, SymbolStride)
	copy(sym, "EURUSD")
	plain.WriteByte(OpcodeSymbolsUpdate)
	plain.Write(literalLZOBlock(sym))

	// 5. 0xab group update (13712B LZO)
	grp := make([]byte, GroupUpdateRecordSize)
	copy(grp[GroupUpdateBodyOffset:], "DEMO-STD")
	plain.WriteByte(OpcodeGroupsUpdate)
	plain.Write(literalLZOBlock(grp))

	// 6. 0x9c rates update (24B header + 2*28B)
	plain.WriteByte(OpcodeRatesUpdate)
	rateHdr := make([]byte, RateInfoHeaderSize)
	binary.LittleEndian.PutUint32(rateHdr[0x14:], 2)
	plain.Write(rateHdr)
	plain.Write(make([]byte, 2*RateInfoRecordSize))

	// 7. 0x99 mail (224B header + 16B body LZO)
	mail := make([]byte, 240)
	binary.LittleEndian.PutUint32(mail[0xd4:], 16)
	plain.WriteByte(OpcodeMail)
	plain.Write(literalLZOBlock(mail))

	// 8. 0x98 news (6B header + 8B body)
	plain.WriteByte(OpcodeNews)
	newsHdr := make([]byte, 6)
	binary.LittleEndian.PutUint32(newsHdr[0:4], 8)
	plain.Write(newsHdr)
	plain.Write(make([]byte, 8))

	// 9. 0x9d news body status=0 (6B + 4B) and status=1 (4B + LZO)
	plain.Write([]byte{OpcodeNewsBody, 0})
	nbHdr := make([]byte, 6)
	binary.LittleEndian.PutUint32(nbHdr[0:4], 4)
	plain.Write(nbHdr)
	plain.Write([]byte{1, 2, 3, 4})

	plain.Write([]byte{OpcodeNewsBody, 1, 0, 0, 0, 0})
	plain.Write(literalLZOBlock([]byte("news-body")))

	// 10. 0x0d disconnect
	plain.WriteByte(OpcodeDisconnect)

	// 11. Unknown opcode 0xbe
	plain.WriteByte(0xbe)

	encoded, rx := encryptedFixture(plain.Bytes())
	reader := bytes.NewReader(encoded)

	// Consume all 10 valid frames in exact order and verify zero cipher drift.
	f1, err := ReadPushFrame(reader, &rx)
	if err != nil || f1.Opcode != OpcodeKeepalive {
		t.Fatalf("frame 1 (0x02) failed: %+v err=%v", f1, err)
	}

	f2, err := ReadPushFrame(reader, &rx)
	if err != nil || f2.Opcode != OpcodeTicks || len(f2.Ticks) != 2 {
		t.Fatalf("frame 2 (0x97) failed: %+v err=%v", f2, err)
	}
	if f2.Ticks[0].IsDailyHighLow || f2.Ticks[0].SymbolIndex != 65 || f2.Ticks[0].Bid != 3775.25 || f2.Ticks[0].Ask != 3775.50 {
		t.Fatalf("normal tick mismatch: %+v", f2.Ticks[0])
	}
	if !f2.Ticks[1].IsDailyHighLow || f2.Ticks[1].Time != 0 || f2.Ticks[1].DailyHighRaw != 382297 || f2.Ticks[1].DailyLowRaw != 375449 || f2.Ticks[1].Bid != 0 || f2.Ticks[1].Ask != 0 {
		t.Fatalf("daily high/low tick mismatch: %+v", f2.Ticks[1])
	}

	f3, err := ReadPushFrame(reader, &rx)
	if err != nil || f3.Opcode != OpcodeTradeUpdates || len(f3.TradeUpdates) != 1 || !f3.TradeUpdates[0].UpdatesBalance || f3.TradeUpdates[0].Balance != 2500.50 || f3.TradeUpdates[0].Trade.Ticket != 9001 {
		t.Fatalf("frame 3 (0x9b) failed: %+v err=%v", f3, err)
	}

	f4, err := ReadPushFrame(reader, &rx)
	if err != nil || f4.Opcode != OpcodeSymbolsUpdate || len(f4.SymbolsData) != SymbolStride {
		t.Fatalf("frame 4 (0x9a) failed: %+v err=%v", f4, err)
	}

	f5, err := ReadPushFrame(reader, &rx)
	if err != nil || f5.Opcode != OpcodeGroupsUpdate || len(f5.GroupsData) != GroupUpdateRecordSize {
		t.Fatalf("frame 5 (0xab) failed: %+v err=%v", f5, err)
	}

	f6, err := ReadPushFrame(reader, &rx)
	if err != nil || f6.Opcode != OpcodeRatesUpdate || f6.RatesCount != 2 {
		t.Fatalf("frame 6 (0x9c) failed: %+v err=%v", f6, err)
	}

	for _, wantOp := range []byte{OpcodeMail, OpcodeNews, OpcodeNewsBody, OpcodeNewsBody, OpcodeDisconnect} {
		f, err := ReadPushFrame(reader, &rx)
		if err != nil || f.Opcode != wantOp {
			t.Fatalf("expected opcode 0x%02x, got 0x%02x err=%v", wantOp, f.Opcode, err)
		}
	}

	if _, err := ReadPushFrame(reader, &rx); !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("unknown opcode 0xbe did not fail with ErrUnsupportedProtocol: %v", err)
	}
}
