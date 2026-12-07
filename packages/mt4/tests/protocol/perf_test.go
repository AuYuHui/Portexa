package protocol_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"

	. "portexa/mt4/internal/protocol"
)

func buildLargeSymbolTable(total int, targets []struct {
	pos      int
	name     string
	mode     uint32
	contract float64
	divider  float64
}) []byte {
	table := make([]byte, total*SymbolStride)
	for i := range total {
		rec := table[i*SymbolStride : (i+1)*SymbolStride]
		copy(rec[:12], fmt.Sprintf("SYM%05d", i))
		binary.LittleEndian.PutUint64(rec[0x6a8:], math.Float64bits(100000))
		binary.LittleEndian.PutUint64(rec[0x6e8:], math.Float64bits(1))
	}
	for _, tgt := range targets {
		rec := table[tgt.pos*SymbolStride : (tgt.pos+1)*SymbolStride]
		clear(rec[:12])
		copy(rec[:12], tgt.name)
		binary.LittleEndian.PutUint32(rec[0x6c8:], tgt.mode)
		binary.LittleEndian.PutUint64(rec[0x6a8:], math.Float64bits(tgt.contract))
		binary.LittleEndian.PutUint64(rec[0x6b0:], math.Float64bits(0.25))
		binary.LittleEndian.PutUint64(rec[0x6b8:], math.Float64bits(0.01))
		binary.LittleEndian.PutUint64(rec[0x6d8:], math.Float64bits(65))
		binary.LittleEndian.PutUint64(rec[0x6e0:], math.Float64bits(30))
		binary.LittleEndian.PutUint64(rec[0x6e8:], math.Float64bits(tgt.divider))
	}
	return table
}

func TestSymbolIndexMatchesAllNativeSyntheticVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/margin.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Mode        uint32  `json:"mode"`
		Initial     float64 `json:"initial"`
		LargestSide bool    `json:"largest_side"`
		Buy         int32   `json:"buy_volume"`
		Sell        int32   `json:"sell_volume"`
		Expected    float64 `json:"expected"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for index, vector := range vectors {
		account := syntheticMarginAccount(vector.Buy, vector.Sell)
		if vector.LargestSide {
			binary.LittleEndian.PutUint32(account.Raw[0x3540:], 1)
		}
		symIndex, err := BuildSymbolIndex(syntheticMarginSymbol(vector.Mode, vector.Initial))
		if err != nil {
			t.Fatalf("BuildSymbolIndex vector %d failed: %v", index, err)
		}
		err = CalculateMarginWithIndex(&account, symIndex)
		if err != nil || !account.MarginAvailable || math.Abs(account.Margin-vector.Expected) > 1e-9*math.Max(1, math.Abs(vector.Expected)) {
			t.Fatalf("indexed margin vector %d: got %g, want %g, err=%v", index, account.Margin, vector.Expected, err)
		}
	}
}

func TestCalculateMarginLastDuplicateWinsAndMatchesIndex(t *testing.T) {
	// Duplicate symbol name: earlier record has divider=1, later record has divider=4.
	// Both CalculateMargin and CalculateMarginWithIndex must pick the later record.
	table := buildLargeSymbolTable(2000, []struct {
		pos      int
		name     string
		mode     uint32
		contract float64
		divider  float64
	}{
		{pos: 10, name: "EURUSD", mode: 0, contract: 100000, divider: 1},
		{pos: 1500, name: "EURUSD", mode: 0, contract: 100000, divider: 4},
		{pos: 50, name: "GBPUSD", mode: 0, contract: 100000, divider: 2},
		{pos: 1999, name: "XAUUSD", mode: 0, contract: 100, divider: 1},
	})
	idx, err := BuildSymbolIndex(table)
	if err != nil {
		t.Fatalf("BuildSymbolIndex failed: %v", err)
	}

	makeAccount := func() AccountInfo {
		return AccountInfo{
			Leverage: 100,
			Raw:      make([]byte, AccountBaseSize),
			Orders: []TradeInfo{
				{Ticket: 1, Symbol: "EURUSD", Command: 0, VolumeHundredths: 100, OpenPrice: 1.1, MarginRate: 1.0},
				{Ticket: 2, Symbol: "GBPUSD", Command: 1, VolumeHundredths: 200, OpenPrice: 1.3, MarginRate: 1.25},
				{Ticket: 3, Symbol: "XAUUSD", Command: 0, VolumeHundredths: 50, OpenPrice: 2500, MarginRate: 2500},
			},
		}
	}

	acctRaw := makeAccount()
	acctIdx := makeAccount()
	if err := CalculateMargin(&acctRaw, table); err != nil {
		t.Fatalf("CalculateMargin failed: %v", err)
	}
	if err := CalculateMarginWithIndex(&acctIdx, idx); err != nil {
		t.Fatalf("CalculateMarginWithIndex failed: %v", err)
	}
	if !acctRaw.MarginAvailable || !acctIdx.MarginAvailable || math.Abs(acctRaw.Margin-acctIdx.Margin) > 1e-12 {
		t.Fatalf("raw vs indexed margin mismatch: raw=%v idx=%v", acctRaw.Margin, acctIdx.Margin)
	}

	// Verify nil index with open positions fails closed, and empty positions succeeds.
	acctNil := makeAccount()
	if err := CalculateMarginWithIndex(&acctNil, nil); err == nil {
		t.Fatal("expected error for nil SymbolIndex with open positions")
	}
	acctEmpty := AccountInfo{Leverage: 100, Raw: make([]byte, AccountBaseSize)}
	if err := CalculateMarginWithIndex(&acctEmpty, nil); err != nil || !acctEmpty.MarginAvailable {
		t.Fatalf("empty positions with nil index failed: err=%v avail=%v", err, acctEmpty.MarginAvailable)
	}
	if _, err := BuildSymbolIndex([]byte{1, 2, 3}); err == nil {
		t.Fatal("invalid symbol boundary accepted by BuildSymbolIndex")
	}
}

func TestParseTradeRecordsValidationAndSymbolReuse(t *testing.T) {
	makeRow := func(ticket uint32, symbol, comment string) []byte {
		row := make([]byte, TradeRecordSize)
		binary.LittleEndian.PutUint32(row[0:4], ticket)
		copy(row[8:20], symbol)
		binary.LittleEndian.PutUint32(row[0x14:0x18], 5)
		binary.LittleEndian.PutUint32(row[0x18:0x1c], 0)
		binary.LittleEndian.PutUint32(row[0x1c:0x20], 100)
		binary.LittleEndian.PutUint32(row[0x20:0x24], 1700000000)
		binary.LittleEndian.PutUint32(row[0x40:0x44], 1700001000)
		copy(row[0x94:0xb4], comment)
		for offset, val := range map[int]float64{
			0x28: 1.1050, 0x30: 1.0900, 0x38: 1.1200,
			0x60: -0.7, 0x70: -0.1, 0x78: 1.1100,
			0x80: 50.0, 0x88: 0.0, 0xc0: 1.0,
		} {
			binary.LittleEndian.PutUint64(row[offset:offset+8], math.Float64bits(val))
		}
		return row
	}

	var buf []byte
	buf = append(buf, makeRow(1, "EURUSD", "first")...)
	buf = append(buf, makeRow(2, "EURUSD", "")...)
	buf = append(buf, makeRow(3, "XAUUSD.pro", "gold")...)
	buf = append(buf, makeRow(4, "ABCDEFGHIJKL", "full12bytes")...)

	got, err := ParseTradeRecords(buf)
	if err != nil || len(got) != 4 {
		t.Fatalf("ParseTradeRecords failed: len=%d err=%v", len(got), err)
	}
	if got[0].Symbol != "EURUSD" || got[1].Symbol != "EURUSD" || got[1].Comment != "" || got[2].Symbol != "XAUUSD.pro" || got[3].Symbol != "ABCDEFGHIJKL" {
		t.Fatalf("parsed symbols/comments mismatch: %+v", got)
	}

	// Verify every float64 offset rejects NaN and Inf.
	floatOffsets := []int{0x28, 0x30, 0x38, 0x60, 0x70, 0x78, 0x80, 0x88, 0xc0}
	for _, off := range floatOffsets {
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			row := makeRow(10, "EURUSD", "")
			binary.LittleEndian.PutUint64(row[off:off+8], math.Float64bits(bad))
			if _, err := ParseTradeRecords(row); err == nil {
				t.Fatalf("offset %#x accepted non-finite float %v", off, bad)
			}
		}
	}
}

func BenchmarkCalculateMargin2000Symbols(b *testing.B) {
	table := buildLargeSymbolTable(2000, []struct {
		pos      int
		name     string
		mode     uint32
		contract float64
		divider  float64
	}{
		{pos: 100, name: "EURUSD", mode: 0, contract: 100000, divider: 1},
		{pos: 950, name: "GBPUSD", mode: 0, contract: 100000, divider: 1},
		{pos: 1850, name: "XAUUSD", mode: 0, contract: 100, divider: 1},
	})
	rawAccount := make([]byte, AccountBaseSize)
	orders := []TradeInfo{
		{Ticket: 1, Symbol: "EURUSD", Command: 0, VolumeHundredths: 100, OpenPrice: 1.1, MarginRate: 1.0},
		{Ticket: 2, Symbol: "GBPUSD", Command: 1, VolumeHundredths: 200, OpenPrice: 1.3, MarginRate: 1.25},
		{Ticket: 3, Symbol: "XAUUSD", Command: 0, VolumeHundredths: 50, OpenPrice: 2500, MarginRate: 2500},
	}

	b.Run("UnindexedScan", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			acct := AccountInfo{Leverage: 100, Raw: rawAccount, Orders: orders}
			if err := CalculateMargin(&acct, table); err != nil {
				b.Fatal(err)
			}
		}
	})

	idx, err := BuildSymbolIndex(table)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("CachedSymbolIndex", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			acct := AccountInfo{Leverage: 100, Raw: rawAccount, Orders: orders}
			if err := CalculateMarginWithIndex(&acct, idx); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkParseTradeRecords10000(b *testing.B) {
	const count = 10000
	data := make([]byte, count*TradeRecordSize)
	symbols := []string{"EURUSD", "GBPUSD", "XAUUSD", "USDJPY"}
	for i := range count {
		row := data[i*TradeRecordSize : (i+1)*TradeRecordSize]
		binary.LittleEndian.PutUint32(row[0:4], uint32(i+1))
		copy(row[8:20], symbols[(i/10)%len(symbols)])
		binary.LittleEndian.PutUint32(row[0x14:0x18], 5)
		binary.LittleEndian.PutUint32(row[0x18:0x1c], uint32(i%2))
		binary.LittleEndian.PutUint32(row[0x1c:0x20], 100)
		binary.LittleEndian.PutUint32(row[0x20:0x24], 1700000000+uint32(i*60))
		binary.LittleEndian.PutUint32(row[0x40:0x44], 1700000060+uint32(i*60))
		binary.LittleEndian.PutUint64(row[0x28:0x30], math.Float64bits(1.1050))
		binary.LittleEndian.PutUint64(row[0x78:0x80], math.Float64bits(1.1060))
		binary.LittleEndian.PutUint64(row[0x80:0x88], math.Float64bits(10.0))
		binary.LittleEndian.PutUint64(row[0xc0:0xc8], math.Float64bits(1.0))
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		records, err := ParseTradeRecords(data)
		if err != nil || len(records) != count {
			b.Fatalf("ParseTradeRecords failed: len=%d err=%v", len(records), err)
		}
	}
}
