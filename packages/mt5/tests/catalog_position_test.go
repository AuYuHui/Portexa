package mt5_test

import (
	"encoding/binary"
	"math"
	"testing"

	"portexa/mt5"
	"portexa/mt5/internal/protocol"
)

func buildSyntheticCatalogRow(spec mt5.SymbolSpec) []byte {
	const symbolSize = 3716
	row := make([]byte, symbolSize)
	for cursor, n := 3188, 0; n < 10; cursor, n = cursor+44, n+1 {
		binary.LittleEndian.PutUint32(row[cursor:], 1)
	}
	copy(row[8:72], protocol.EncodeUTF16LE(spec.Symbol))
	copy(row[1288:1320], protocol.EncodeUTF16LE(spec.CurrencyBase))
	copy(row[1320:1352], protocol.EncodeUTF16LE(spec.CurrencyProfit))
	copy(row[1352:1384], protocol.EncodeUTF16LE(spec.CurrencyMargin))
	binary.LittleEndian.PutUint32(row[1424:1428], spec.Digits)
	binary.LittleEndian.PutUint64(row[1428:1436], math.Float64bits(spec.Point))
	binary.LittleEndian.PutUint64(row[1436:1444], math.Float64bits(spec.Multiply))
	binary.LittleEndian.PutUint32(row[1444:1448], spec.SymbolID)
	binary.LittleEndian.PutUint64(row[1648:1656], math.Float64bits(spec.ContractSize))
	binary.LittleEndian.PutUint32(row[1660:1664], spec.CalcMode)
	return row
}

func buildSyntheticCatalogSection(specs []mt5.SymbolSpec) []byte {
	const catalogHeaderSize = 7365
	hdr := make([]byte, catalogHeaderSize)
	hdr[4] = 0x07
	binary.LittleEndian.PutUint32(hdr[4233:4237], 2)
	binary.LittleEndian.PutUint32(hdr[7357:7361], 0) // cache_flag == 0 => full catalog
	binary.LittleEndian.PutUint32(hdr[7361:7365], uint32(len(specs)))
	out := hdr
	for _, s := range specs {
		out = append(out, buildSyntheticCatalogRow(s)...)
	}
	return out
}

func buildSyntheticPositionRow672(login uint64, pos mt5.Position) []byte {
	row := make([]byte, 672)
	binary.LittleEndian.PutUint64(row[0:8], pos.NativeTicket)
	binary.LittleEndian.PutUint64(row[72:80], login)
	binary.LittleEndian.PutUint32(row[104:108], pos.OpenTime)
	copy(row[120:184], protocol.EncodeUTF16LE(pos.Symbol))
	binary.LittleEndian.PutUint32(row[184:188], pos.Side)
	binary.LittleEndian.PutUint64(row[192:200], math.Float64bits(pos.OpenPrice))
	binary.LittleEndian.PutUint64(row[200:208], math.Float64bits(pos.CurrentPrice))
	binary.LittleEndian.PutUint64(row[208:216], math.Float64bits(pos.SL))
	binary.LittleEndian.PutUint64(row[216:224], math.Float64bits(pos.TP))
	binary.LittleEndian.PutUint64(row[224:232], pos.VolumeUnits)
	binary.LittleEndian.PutUint64(row[232:240], math.Float64bits(pos.Profit))
	binary.LittleEndian.PutUint64(row[240:248], math.Float64bits(pos.Swap))
	binary.LittleEndian.PutUint64(row[248:256], math.Float64bits(pos.RateProfit))
	binary.LittleEndian.PutUint64(row[288:296], pos.Identifier)
	copy(row[296:360], protocol.EncodeUTF16LE("synthetic-pos"))
	binary.LittleEndian.PutUint64(row[360:368], math.Float64bits(pos.ContractSize))
	binary.LittleEndian.PutUint32(row[368:372], pos.Digits)
	binary.LittleEndian.PutUint32(row[372:376], pos.CurrencyDigits)
	return row
}

func TestParseCatalog0x07VerifiedOffsets(t *testing.T) {
	want := []mt5.SymbolSpec{
		{
			Symbol:         "EURUSD",
			SymbolID:       1001,
			Digits:         5,
			Point:          0.00001,
			Multiply:       100000,
			ContractSize:   100000,
			CalcMode:       0,
			CurrencyBase:   "EUR",
			CurrencyProfit: "USD",
			CurrencyMargin: "EUR",
		},
		{
			Symbol:         "XAUUSD",
			SymbolID:       2002,
			Digits:         2,
			Point:          0.01,
			Multiply:       100,
			ContractSize:   100,
			CalcMode:       4,
			CurrencyBase:   "XAU",
			CurrencyProfit: "USD",
			CurrencyMargin: "XAU",
		},
		{
			Symbol:         "USDJPY",
			SymbolID:       3003,
			Digits:         3,
			Point:          0.001,
			Multiply:       1000,
			ContractSize:   100000,
			CalcMode:       0,
			CurrencyBase:   "USD",
			CurrencyProfit: "JPY",
			CurrencyMargin: "USD",
		},
	}

	catalog := buildSyntheticCatalogSection(want)
	got, _ := protocol.ParseCatalog(catalog)
	if len(got) != len(want) {
		t.Fatalf("ParseCatalog returned %d symbols, want %d", len(got), len(want))
	}
	for _, w := range want {
		s, ok := got[w.Symbol]
		if !ok {
			t.Fatalf("missing symbol %q in parsed catalog", w.Symbol)
		}
		if s.Symbol != w.Symbol || s.SymbolID != w.SymbolID || s.Digits != w.Digits ||
			s.Point != w.Point || s.Multiply != w.Multiply || s.ContractSize != w.ContractSize ||
			s.CalcMode != w.CalcMode || s.CurrencyBase != w.CurrencyBase ||
			s.CurrencyProfit != w.CurrencyProfit || s.CurrencyMargin != w.CurrencyMargin {
			t.Fatalf("symbol %q mismatch:\n got=%+v\nwant=%+v", w.Symbol, s, w)
		}
	}

	// Cache response (cache_flag != 0) must return nil specs.
	cachedCatalog := append([]byte(nil), catalog...)
	binary.LittleEndian.PutUint32(cachedCatalog[7357:7361], 1)
	if specs, _ := protocol.ParseCatalog(cachedCatalog); specs != nil {
		t.Fatalf("expected nil specs for cached catalog flag=1, got %d", len(specs))
	}
}

func TestPosition672OffsetsMatchDirectAndSyncScan(t *testing.T) {
	const login = uint64(50001234)
	wantPos := mt5.Position{
		ID:             987654321,
		Identifier:     987654321,
		NativeTicket:   123456789,
		Symbol:         "XAUUSD",
		Side:           0,
		Digits:         2,
		OpenTime:       1760000123,
		VolumeUnits:    2_500_000, // 0.025 lots
		OpenPrice:      2650.25,
		CurrentPrice:   2654.75,
		SL:             2620.00,
		TP:             2700.00,
		Profit:         1125.00, // USC 100x: (2654.75-2650.25)*0.025*100*100 = 1125.00
		Swap:           -3.45,
		RateProfit:     100.0,
		ContractSize:   100.0,
		CurrencyDigits: 2,
	}

	row := buildSyntheticPositionRow672(login, wantPos)

	// 1. Direct offset-0 parser (used by 0x37 subtag 0x21).
	direct, err := protocol.ParsePositionRecord(row, login)
	if err != nil {
		t.Fatalf("ParsePositionRecord failed: %v", err)
	}

	// 2. Sync scanner starting from login@+72, placed at EXACT end of payload (no 80B padding!).
	payload := make([]byte, 1+protocol.AccountRecordSize+18)
	payload[0] = protocol.AccountRecordTag
	binary.LittleEndian.PutUint64(payload[1:9], login)
	binary.LittleEndian.PutUint32(payload[1+456:1+460], protocol.InvestorFlag)
	copy(payload[1+336:1+368], protocol.EncodeUTF16LE("USC"))
	tradesOff := 1 + protocol.AccountRecordSize
	payload[tradesOff] = 0x1f
	payload[tradesOff+9] = 0x24
	binary.LittleEndian.PutUint32(payload[tradesOff+14:tradesOff+18], 1)
	payload = append(payload, row...)

	syncRes, err := protocol.ParseSyncPayload(payload, login)
	if err != nil {
		t.Fatalf("ParseSyncPayload failed: %v", err)
	}
	if len(syncRes.Positions) != 1 {
		t.Fatalf("expected 1 position from sync scan, got %d", len(syncRes.Positions))
	}
	scanned := syncRes.Positions[0]

	for name, p := range map[string]protocol.PositionSnapshot{"direct": direct, "sync_scan": scanned} {
		if p.NativeTicket != wantPos.NativeTicket ||
			p.Identifier != wantPos.Identifier ||
			p.Ticket != wantPos.ID ||
			p.Symbol != wantPos.Symbol ||
			uint32(p.Type) != wantPos.Side ||
			p.VolumeUnits != wantPos.VolumeUnits ||
			p.OpenPrice != wantPos.OpenPrice ||
			p.CurrentPrice != wantPos.CurrentPrice ||
			p.SL != wantPos.SL ||
			p.TP != wantPos.TP ||
			p.Profit != wantPos.Profit ||
			p.Swap != wantPos.Swap ||
			p.RateProfit != wantPos.RateProfit ||
			p.ContractSize != wantPos.ContractSize ||
			p.PriceDigits != wantPos.Digits ||
			p.CurrencyDigits != wantPos.CurrencyDigits ||
			p.OpenTime != wantPos.OpenTime {
			t.Fatalf("%s position mismatch:\n got=%+v\nwant=%+v", name, p, wantPos)
		}
	}

	// Verify exact PnL formula reproduces Profit with 0.000000 error.
	calc := (scanned.CurrentPrice - scanned.OpenPrice) * (float64(scanned.VolumeUnits) / 1e8) * scanned.ContractSize * scanned.RateProfit
	if math.Abs(calc-scanned.Profit) > 1e-9 {
		t.Fatalf("PnL formula mismatch: calc=%f profit=%f", calc, scanned.Profit)
	}
}

func TestMarketCacheSymbolSpecsPersistence(t *testing.T) {
	cache := mt5.NewMarketCache()
	if cache.HasSymbolSpecs() || cache.SymbolSpecs() != nil {
		t.Fatal("cold cache should not report symbol specs")
	}
	seed := map[string]mt5.SymbolSpec{
		"EURUSD": {Symbol: "EURUSD", SymbolID: 42, Digits: 5, ContractSize: 100000, CurrencyBase: "EUR", CurrencyProfit: "USD"},
	}
	cache.SetSymbolSpecs(seed)
	// Mutating caller map must not affect cache.
	seed["EURUSD"] = mt5.SymbolSpec{Symbol: "EURUSD", SymbolID: 999}

	if !cache.HasSymbolSpecs() {
		t.Fatal("expected HasSymbolSpecs=true")
	}
	spec, ok := cache.SymbolSpec("EURUSD")
	if !ok || spec.SymbolID != 42 || spec.Digits != 5 {
		t.Fatalf("unexpected SymbolSpec: ok=%v spec=%+v", ok, spec)
	}
	cloned := cache.SymbolSpecs()
	cloned["EURUSD"] = mt5.SymbolSpec{SymbolID: 777}
	if check, _ := cache.SymbolSpec("EURUSD"); check.SymbolID != 42 {
		t.Fatal("SymbolSpecs() did not return an isolated clone")
	}
	cache.Reset()
	if cache.HasSymbolSpecs() {
		t.Fatal("Reset did not clear SymbolSpecs")
	}
}
