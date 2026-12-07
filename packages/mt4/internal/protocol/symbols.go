package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
)

// Verified ConSymbol (0x08, 1936-byte) record offsets.
const (
	SymbolNameOffset           = 0x00
	SymbolNameLen              = 12
	SymbolCurrencyOffset       = 0x58
	SymbolCurrencyLen          = 12
	SymbolGroupTypeOffset      = 0x64
	SymbolDigitsOffset         = 0x68
	SymbolTradeModeOffset      = 0x6c
	SymbolIndexOffset          = 0x74 // ConSymbol.count (u32 -> u16); NOT array index or +0x78.
	SymbolProfitModeOffset     = 0x654 // ConSymbol.profit_mode (0=Forex, 1=CFD, 2=Futures); +0x678 is spread.
	SymbolContractSizeOffset   = 0x6a8
	SymbolTickValueOffset      = 0x6b0
	SymbolTickSizeOffset       = 0x6b8
	SymbolMarginModeOffset     = 0x6c8
	SymbolPointOffset          = 0x6f0
	SymbolMarginCurrencyOffset = 0x718
	SymbolMarginCurrencyLen    = 12
)

// Verified ConGroup offsets within 0x1e AccountBase (account.Raw[0x58:0x35d8]).
// Cross-checked against margin.go anchors:
//   - secmargins[128] (72B each): ConGroup+0x1098 == wire 0x10f0
//   - secmargins_total:           ConGroup+0x3498 == wire 0x34f0
//   - currency[12]:               ConGroup+0x349c == wire 0x34f4
//   - hedge_largeleg:             ConGroup+0x34e8 == wire 0x3540
//   - secgroups[32] (0x70B each): ConGroup+0x298..0x1098 == wire 0x2f0..0x10f0
const (
	ConGroupOffset              = 0x58
	ConGroupSize                = 0x3580
	ConGroupSecOffset           = ConGroupOffset + 0x298 // 0x2f0
	ConGroupSecStride           = 0x70                   // 112 bytes
	ConGroupSecCount            = 32
	ConGroupSecSpreadDiffOffset = 0x2c // ConGroupSec.spread_diff (int32 LE)
	GroupUpdateRecordSize       = 0x3590
	GroupUpdateBodyOffset       = 0x10 // 16B header + 0x3580 ConGroup
)

const (
	ProfitModeForex   uint32 = 0
	ProfitModeCFD     uint32 = 1
	ProfitModeFutures uint32 = 2
)

const maxReasonableSpreadDiff int32 = 100000

// SymbolSpec holds read-only quote and P/L metadata decoded from a 1936-byte
// ConSymbol record in the 0x08 symbol table or 0x9a update push.
type SymbolSpec struct {
	Symbol         string
	Currency       string
	MarginCurrency string
	GroupType      uint32
	Digits         int32
	TradeMode      uint32
	SymbolIndex    uint16
	HasValidIndex  bool
	ProfitMode     uint32
	ContractSize   float64
	TickValue      float64
	TickSize       float64
	MarginMode     uint32
	Point          float64
}

// ParseSymbols decodes all 1936-byte ConSymbol records from a raw 0x08/0x9a buffer.
func ParseSymbols(data []byte) ([]SymbolSpec, error) {
	if len(data)%SymbolStride != 0 {
		return nil, errors.New("symbol table has an invalid record boundary")
	}
	count := len(data) / SymbolStride
	specs := make([]SymbolSpec, 0, count)
	for i := range count {
		rec := data[i*SymbolStride : (i+1)*SymbolStride]
		rawIndex := binary.LittleEndian.Uint32(rec[SymbolIndexOffset:])
		spec := SymbolSpec{
			Symbol:         cString(rec[SymbolNameOffset : SymbolNameOffset+SymbolNameLen]),
			Currency:       cString(rec[SymbolCurrencyOffset : SymbolCurrencyOffset+SymbolCurrencyLen]),
			MarginCurrency: cString(rec[SymbolMarginCurrencyOffset : SymbolMarginCurrencyOffset+SymbolMarginCurrencyLen]),
			GroupType:      binary.LittleEndian.Uint32(rec[SymbolGroupTypeOffset:]),
			Digits:         int32(binary.LittleEndian.Uint32(rec[SymbolDigitsOffset:])),
			TradeMode:      binary.LittleEndian.Uint32(rec[SymbolTradeModeOffset:]),
			HasValidIndex:  rawIndex <= math.MaxUint16,
			ProfitMode:     binary.LittleEndian.Uint32(rec[SymbolProfitModeOffset:]),
			ContractSize:   moneyAt(rec, SymbolContractSizeOffset),
			TickValue:      moneyAt(rec, SymbolTickValueOffset),
			TickSize:       moneyAt(rec, SymbolTickSizeOffset),
			MarginMode:     binary.LittleEndian.Uint32(rec[SymbolMarginModeOffset:]),
			Point:          moneyAt(rec, SymbolPointOffset),
		}
		if spec.HasValidIndex {
			spec.SymbolIndex = uint16(rawIndex)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// ParseGroupSpreadDiffs extracts ConGroup.secgroups[0..31].spread_diff from an
// account base buffer (0x1e). Returns ok=false if the buffer is too short.
func ParseGroupSpreadDiffs(accountRaw []byte) ([ConGroupSecCount]int32, bool) {
	var diffs [ConGroupSecCount]int32
	if len(accountRaw) < AccountBaseSize {
		return diffs, false
	}
	for i := range ConGroupSecCount {
		off := ConGroupSecOffset + i*ConGroupSecStride + ConGroupSecSpreadDiffOffset
		diffs[i] = int32(binary.LittleEndian.Uint32(accountRaw[off:]))
	}
	return diffs, true
}

// GroupNameFromAccount returns the 16-byte NUL-terminated group name from
// accountRaw[0x58:0x68], or "" if unavailable.
func GroupNameFromAccount(accountRaw []byte) string {
	if len(accountRaw) < ConGroupOffset+16 {
		return ""
	}
	return cString(accountRaw[ConGroupOffset : ConGroupOffset+16])
}

// NormalizePrice rounds price to digits decimal places when digits is in 0..12.
func NormalizePrice(price float64, digits int32) float64 {
	if digits < 0 || digits > 12 || !isFinite(price) {
		return price
	}
	scale := math.Pow10(int(digits))
	return math.Round(price*scale) / scale
}

// EffectivePoint returns the symbol's price point size (preferring ConSymbol.point,
// falling back to 10^-digits). Returns 0 if neither is usable.
func EffectivePoint(spec SymbolSpec) float64 {
	if isFinite(spec.Point) && spec.Point > 0 {
		return spec.Point
	}
	if spec.Digits >= 0 && spec.Digits <= 12 {
		return math.Pow10(-int(spec.Digits))
	}
	return 0
}

// ApplySpreadDiff applies ConGroupSec[symbol.GroupType].spread_diff to raw 0x97
// Bid/Ask quotes and normalizes both to spec.Digits. If the adjustment cannot be
// safely applied (invalid point, absurd spread_diff, non-positive or inverted
// result), the normalized raw quote is preserved unchanged.
func ApplySpreadDiff(spec SymbolSpec, spreadDiff int32, rawBid, rawAsk float64) (bid, ask float64) {
	normBid := NormalizePrice(rawBid, spec.Digits)
	normAsk := NormalizePrice(rawAsk, spec.Digits)
	if spreadDiff == 0 || spreadDiff < -maxReasonableSpreadDiff || spreadDiff > maxReasonableSpreadDiff {
		return normBid, normAsk
	}
	point := EffectivePoint(spec)
	if point <= 0 {
		return normBid, normAsk
	}
	bidShift := spreadDiff / 2
	askShift := spreadDiff - bidShift
	adjBid := NormalizePrice(rawBid-float64(bidShift)*point, spec.Digits)
	adjAsk := NormalizePrice(rawAsk+float64(askShift)*point, spec.Digits)
	if !isFinite(adjBid) || !isFinite(adjAsk) || adjBid <= 0 || adjAsk <= 0 {
		return normBid, normAsk
	}
	if normAsk >= normBid && adjAsk < adjBid {
		return normBid, normAsk
	}
	return adjBid, adjAsk
}

// CalculatePositionProfit recalculates floating profit for an open buy (0) or
// sell (1) position using verified ConSymbol profit_mode (0=Forex, 1=CFD,
// 2=Futures) and the effective conversion rate (convRate > 0 overrides
// order.ConvRate). Returns ok=false if inputs are insufficient.
func CalculatePositionProfit(order TradeInfo, spec SymbolSpec, closePrice float64, convRate float64) (float64, bool) {
	if order.Command != 0 && order.Command != 1 {
		return 0, false
	}
	if order.VolumeHundredths <= 0 || !isFinite(closePrice) || closePrice <= 0 || !isFinite(order.OpenPrice) {
		return 0, false
	}
	rate := convRate
	if !isFinite(rate) || rate <= 0 {
		rate = order.ConvRate
	}
	if !isFinite(rate) || rate <= 0 {
		return 0, false
	}
	dir := 1.0
	if order.Command == 1 {
		dir = -1.0
	}
	lots := float64(order.VolumeHundredths) / 100.0
	delta := (closePrice - order.OpenPrice) * dir
	var profit float64
	switch spec.ProfitMode {
	case ProfitModeForex, ProfitModeCFD:
		if !isFinite(spec.ContractSize) || spec.ContractSize <= 0 {
			return 0, false
		}
		profit = delta * lots * spec.ContractSize * rate
	case ProfitModeFutures:
		if !isFinite(spec.TickSize) || spec.TickSize <= 0 || !isFinite(spec.TickValue) || spec.TickValue <= 0 {
			return 0, false
		}
		profit = (delta / spec.TickSize) * spec.TickValue * lots * rate
	default:
		return 0, false
	}
	if !isFinite(profit) {
		return 0, false
	}
	return math.Round(profit*100) / 100, true
}

func cString(raw []byte) string {
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}
