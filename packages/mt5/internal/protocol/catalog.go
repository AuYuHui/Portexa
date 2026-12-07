package protocol

import (
	"encoding/binary"
	"math"
)

const (
	// Verified 0x07 symbol record field offsets (from row[0]).
	symbolNameOffset           = 8
	symbolNameEnd              = 72
	symbolCurrencyBaseOffset   = 1288 // 0x508 (32B UTF-16LE)
	symbolCurrencyProfitOffset = 1320 // 0x528 (32B UTF-16LE)
	symbolCurrencyMarginOffset = 1352 // 0x548 (32B UTF-16LE)
	symbolDigitsOffset         = 1424 // 0x590 (uint32 LE)
	symbolPointOffset          = 1428 // 0x594 (float64 LE)
	symbolMultiplyOffset       = 1436 // 0x59C (float64 LE)
	symbolIDOffset             = 1444 // 0x5A4 (uint32 LE)
	symbolTickValueOffset      = 1632 // 0x660 (float64 LE)
	symbolTickSizeOffset       = 1640 // 0x668 (float64 LE)
	symbolContractSizeOffset   = 1648 // 0x670 (float64 LE)
	symbolCalcModeOffset       = 1660 // 0x67C (uint32 LE)

	// Verified 0x24 native 672-byte position/order record field offsets (from row[0]).
	// Cross-checked against live captures and MT5 build 6300 CViewPosition / profit calc:
	//   +0xE8 (232) Profit, +0xF0 (240) RateProfit, +0xF8 (248) RateMargin, +0x110 (272) Swap (Storage).
	posNativeTicketOffset   = 0
	posLoginOffset          = 72
	posOpenTimeOffset       = 104
	posSymbolOffset         = 120
	posSymbolEnd            = 184
	posSideOffset           = 184
	posOpenPriceOffset      = 192
	posCurrentPriceOffset   = 200
	posSLOffset             = 208
	posTPOffset             = 216
	posVolumeUnitsOffset    = 224
	posProfitOffset         = 232
	posRateProfitOffset     = 240
	posRateMarginOffset     = 248
	posSwapOffset           = 272
	posFallbackTicketOffset = 280 // ExpertID / Magic on live rows; only last-resort fallback.
	posIdentifierOffset     = 288
	posCommentOffset        = 296
	posCommentEnd           = 360
	posContractSizeOffset   = 360
	posPriceDigitsOffset    = 368
	posCurrencyDigitsOffset = 372
)

// SymbolSpec holds verified metadata extracted from an MT5 0x07 full catalog row.
type SymbolSpec struct {
	Symbol         string
	SymbolID       uint32
	Digits         uint32
	Point          float64
	Multiply       float64
	TickValue      float64
	TickSize       float64
	ContractSize   float64
	CalcMode       uint32
	CurrencyBase   string
	CurrencyProfit string
	CurrencyMargin string
}

// ParseCatalog extracts full SymbolSpec metadata and CFD MarginSymbol specs
// in a single pass over an MT5 0x07 full catalog section.
func ParseCatalog(catalog []byte) (map[string]SymbolSpec, map[string]MarginSymbol) {
	const headerSize = groupSymbolCountOffset + 4 + groupTrailerSize + 8
	if len(catalog) < headerSize || binary.LittleEndian.Uint32(catalog) != 0 || catalog[4] != 0x07 {
		return nil, nil
	}
	rules := binary.LittleEndian.Uint32(catalog[groupSymbolCountOffset:])
	if rules > uint32((len(catalog)-headerSize)/groupSymbolRuleSize) {
		return nil, nil
	}
	headerEnd := headerSize + int(rules)*groupSymbolRuleSize
	if binary.LittleEndian.Uint32(catalog[headerEnd-8:]) != 0 {
		return nil, nil // A cache response does not supply the full symbol list.
	}
	count := binary.LittleEndian.Uint32(catalog[headerEnd-4:])
	catalog = catalog[headerEnd:]
	const minSymbolSize = symbolSessionsOffset + 14*4 + symbolTrailerSize
	if count == 0 || count > uint32(len(catalog)/minSymbolSize) {
		return nil, nil
	}
	specs := make(map[string]SymbolSpec, count)
	margins := make(map[string]MarginSymbol)
	seen := make(map[string]bool, count)
	for range count {
		size, ok := catalogSymbolSize(catalog)
		if !ok {
			return nil, nil
		}
		row := catalog[:size]
		catalog = catalog[size:]
		name := decodeUTF16String(row[symbolNameOffset:symbolNameEnd])
		if name == "" || seen[name] {
			return nil, nil
		}
		seen[name] = true

		digits := binary.LittleEndian.Uint32(row[symbolDigitsOffset : symbolDigitsOffset+4])
		point := floatAt(row, symbolPointOffset)
		multiply := floatAt(row, symbolMultiplyOffset)
		tickValue := finiteOrZero(floatAt(row, symbolTickValueOffset))
		tickSize := finiteOrZero(floatAt(row, symbolTickSizeOffset))
		contractSize := floatAt(row, symbolContractSizeOffset)
		calcMode := binary.LittleEndian.Uint32(row[symbolCalcModeOffset : symbolCalcModeOffset+4])
		symbolID := binary.LittleEndian.Uint32(row[symbolIDOffset : symbolIDOffset+4])

		specs[name] = SymbolSpec{
			Symbol:         name,
			SymbolID:       symbolID,
			Digits:         digits,
			Point:          point,
			Multiply:       multiply,
			TickValue:      tickValue,
			TickSize:       tickSize,
			ContractSize:   contractSize,
			CalcMode:       calcMode,
			CurrencyBase:   decodeUTF16String(row[symbolCurrencyBaseOffset : symbolCurrencyBaseOffset+32]),
			CurrencyProfit: decodeUTF16String(row[symbolCurrencyProfitOffset : symbolCurrencyProfitOffset+32]),
			CurrencyMargin: decodeUTF16String(row[symbolCurrencyMarginOffset : symbolCurrencyMarginOffset+32]),
		}

		if calcMode != cfdLeverageMode {
			continue
		}
		group := row[symbolInfoSize:]
		// This path supports position-based CFD leverage. Fixed initial and
		// maintenance amounts use a separate broker calculation rule.
		if floatAt(group, 836) != 0 || floatAt(group, 844) != 0 {
			continue
		}
		ms := MarginSymbol{
			contract:       contractSize,
			hedgedContract: floatAt(group, 988),
			largerLeg:      binary.LittleEndian.Uint32(group[1080:1084])&hedgedUseLargerLeg != 0,
		}
		for side := range ms.rates {
			ms.rates[side] = floatAt(group, 916+8*side)
			if ms.rates[side] == 0 {
				ms.rates[side] = floatAt(group, 852+8*side)
			}
		}
		if positiveFinite(ms.contract) && nonnegativeFinite(ms.hedgedContract) &&
			positiveFinite(ms.rates[0]) && positiveFinite(ms.rates[1]) {
			margins[name] = ms
		}
	}
	return specs, margins
}

// ParsePositionRecord parses a native 672-byte MT5 position record starting at offset 0.
func ParsePositionRecord(row []byte, login uint64) (PositionSnapshot, error) {
	if len(row) != nativePositionSize {
		return PositionSnapshot{}, &ParseDetailError{Reason: "position_row_size", Err: ErrProtocolMismatch}
	}
	if binary.LittleEndian.Uint64(row[posLoginOffset:posLoginOffset+8]) != login {
		return PositionSnapshot{}, &ParseDetailError{Reason: "position_login_mismatch", Err: ErrProtocolMismatch}
	}
	symbol := decodeUTF16String(row[posSymbolOffset:posSymbolEnd])
	if len(symbol) < 2 {
		return PositionSnapshot{}, &ParseDetailError{Reason: "position_symbol_invalid", Err: ErrProtocolMismatch}
	}
	nativeTicket := binary.LittleEndian.Uint64(row[posNativeTicketOffset : posNativeTicketOffset+8])
	identifier := binary.LittleEndian.Uint64(row[posIdentifierOffset : posIdentifierOffset+8])
	ticket := identifier
	if ticket == 0 {
		ticket = nativeTicket
	}
	if ticket == 0 {
		ticket = binary.LittleEndian.Uint64(row[posFallbackTicketOffset : posFallbackTicketOffset+8])
	}
	if ticket == 0 {
		return PositionSnapshot{}, &ParseDetailError{Reason: "position_ticket_missing", Err: ErrProtocolMismatch}
	}
	side := int(binary.LittleEndian.Uint32(row[posSideOffset : posSideOffset+4]))
	if side > 1 {
		return PositionSnapshot{}, &ParseDetailError{Reason: "position_side_invalid", Err: ErrProtocolMismatch}
	}
	volumeUnits := binary.LittleEndian.Uint64(row[posVolumeUnitsOffset : posVolumeUnitsOffset+8])
	lots := float64(volumeUnits) / 100_000_000.0
	contractSize := finiteOrZero(floatAt(row, posContractSizeOffset))
	if lots <= 0 && contractSize > 0 {
		// Preserve legacy fallback when volumeUnits is unset in minimal fixtures.
		lots = contractSize
	}
	return PositionSnapshot{
		Identifier:     identifier,
		NativeTicket:   nativeTicket,
		Ticket:         ticket,
		Symbol:         symbol,
		Type:           side,
		Lots:           lots,
		VolumeUnits:    volumeUnits,
		OpenPrice:      finiteOrZero(floatAt(row, posOpenPriceOffset)),
		CurrentPrice:   finiteOrZero(floatAt(row, posCurrentPriceOffset)),
		SL:             finiteOrZero(floatAt(row, posSLOffset)),
		TP:             finiteOrZero(floatAt(row, posTPOffset)),
		Profit:         finiteOrZero(floatAt(row, posProfitOffset)),
		Swap:           finiteOrZero(floatAt(row, posSwapOffset)),
		RateProfit:     finiteOrZero(floatAt(row, posRateProfitOffset)),
		ContractSize:   contractSize,
		PriceDigits:    binary.LittleEndian.Uint32(row[posPriceDigitsOffset : posPriceDigitsOffset+4]),
		CurrencyDigits: binary.LittleEndian.Uint32(row[posCurrencyDigitsOffset : posCurrencyDigitsOffset+4]),
		OpenTime:       binary.LittleEndian.Uint32(row[posOpenTimeOffset : posOpenTimeOffset+4]),
		Comment:        decodeUTF16String(row[posCommentOffset:posCommentEnd]),
	}, nil
}

// ParseOrderRecord parses a native 672-byte MT5 pending order record starting at offset 0.
func ParseOrderRecord(row []byte, login uint64) (OrderSnapshot, error) {
	if len(row) != nativePositionSize {
		return OrderSnapshot{}, &ParseDetailError{Reason: "order_row_size", Err: ErrProtocolMismatch}
	}
	if binary.LittleEndian.Uint64(row[posLoginOffset:posLoginOffset+8]) != login {
		return OrderSnapshot{}, &ParseDetailError{Reason: "order_login_mismatch", Err: ErrProtocolMismatch}
	}
	symbol := decodeUTF16String(row[posSymbolOffset:posSymbolEnd])
	if len(symbol) < 2 {
		return OrderSnapshot{}, &ParseDetailError{Reason: "order_symbol_invalid", Err: ErrProtocolMismatch}
	}
	ticket := binary.LittleEndian.Uint64(row[posIdentifierOffset : posIdentifierOffset+8])
	if ticket == 0 {
		ticket = binary.LittleEndian.Uint64(row[posNativeTicketOffset : posNativeTicketOffset+8])
	}
	if ticket == 0 {
		ticket = binary.LittleEndian.Uint64(row[posFallbackTicketOffset : posFallbackTicketOffset+8])
	}
	if ticket == 0 {
		return OrderSnapshot{}, &ParseDetailError{Reason: "order_ticket_missing", Err: ErrProtocolMismatch}
	}
	side := int(binary.LittleEndian.Uint32(row[posSideOffset : posSideOffset+4]))
	if side < 2 || side > 7 {
		return OrderSnapshot{}, &ParseDetailError{Reason: "order_type_invalid", Err: ErrProtocolMismatch}
	}
	volumeUnits := binary.LittleEndian.Uint64(row[posVolumeUnitsOffset : posVolumeUnitsOffset+8])
	lots := float64(volumeUnits) / 100_000_000.0
	return OrderSnapshot{
		Ticket:       ticket,
		Symbol:       symbol,
		Type:         side,
		Lots:         lots,
		VolumeUnits:  volumeUnits,
		Digits:       binary.LittleEndian.Uint32(row[posPriceDigitsOffset : posPriceDigitsOffset+4]),
		Price:        finiteOrZero(floatAt(row, posOpenPriceOffset)),
		CurrentPrice: finiteOrZero(floatAt(row, posCurrentPriceOffset)),
		SL:           finiteOrZero(floatAt(row, posSLOffset)),
		TP:           finiteOrZero(floatAt(row, posTPOffset)),
		OpenTime:     binary.LittleEndian.Uint32(row[posOpenTimeOffset : posOpenTimeOffset+4]),
		Comment:      decodeUTF16String(row[posCommentOffset:posCommentEnd]),
	}, nil
}

func finiteOrZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
