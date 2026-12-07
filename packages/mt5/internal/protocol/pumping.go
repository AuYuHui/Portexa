package protocol

import (
	"bytes"
	"encoding/binary"
	"math"
)

const (
	PumpSubtagSymbols           uint8 = 0x07
	PumpSubtagSymbolGroups      uint8 = 0x08
	PumpSubtagGroups            uint8 = 0x09
	PumpSubtagTickers           uint8 = 0x11
	PumpSubtagUsers             uint8 = 0x13
	PumpSubtagOrders            uint8 = 0x1F
	PumpSubtagOrderHistory      uint8 = 0x20
	PumpSubtagDealsAndPositions uint8 = 0x21
	PumpSubtagRequests          uint8 = 0x23
	PumpSubtagSpreads           uint8 = 0x28
	PumpSubtagExtendedNotify    uint8 = 0x78
	PumpSubtagPayments          uint8 = 0x79
	PumpSubtagPaymentAccounts   uint8 = 0x80
	PumpSubtagLeverage          uint8 = 0x87
	PumpSubtagCredentials       uint8 = 0x96
	PumpSubtagExtended9B        uint8 = 0x9B

	// Verified live payload boundaries from build 6230/6300:
	// 0x1F / 0x20: 1(subtag) + 4(count) + count * 788 = 793B for count=1
	pumpOrderItemSize = 788
	// 0x21: 1(subtag) + 4(count) + 152(hdr) + 672(Deal) + 672(Pos) + 192(assoc) + 64(ext) + 4(list1) + 4(list2) = 1765B
	pumpDealHeaderSize = 152
	pumpDealAssocSize  = 192
	pumpDealExtSize    = 64
	pumpDealItemSize   = pumpDealHeaderSize + DealRecordSize + nativePositionSize + pumpDealAssocSize + pumpDealExtSize + 8 // 1760
)

// OrderPumpItem represents one order update decoded from Type 0x37 subtag 0x1F or 0x20.
type OrderPumpItem struct {
	Order   OrderSnapshot
	Removed bool
}

// DealPositionPumpItem represents one deal+position update from Type 0x37 subtag 0x21.
type DealPositionPumpItem struct {
	HasDeal        bool
	Deal           DealRecord
	HasPosition    bool
	Position       PositionSnapshot
	PositionClosed bool
}

// PumpMessage holds the structured result of decoding a Type 0x37 pumping payload.
type PumpMessage struct {
	Subtag        uint8
	Count         uint32
	Account       *AccountSnapshot
	Orders        []OrderPumpItem
	DealPositions []DealPositionPumpItem
	ConfigInvalid bool
	NeedsResync   bool
}

// ParsePump0x37 parses a decompressed Type 0x37 pumping payload.
func ParsePump0x37(payload []byte, login uint64) (*PumpMessage, error) {
	if len(payload) == 0 {
		return nil, &ParseDetailError{Reason: "pump_empty_payload", Err: ErrTruncatedFrame}
	}
	subtag := payload[0]
	msg := &PumpMessage{Subtag: subtag}

	switch subtag {
	case PumpSubtagUsers:
		msg.Count = 1
		if acct, ok := parsePumpAccount0x13(payload[1:], login); ok {
			msg.Account = &acct
		} else {
			msg.NeedsResync = true
		}
		return msg, nil

	case PumpSubtagOrders, PumpSubtagOrderHistory:
		if len(payload) < 5 {
			return nil, &ParseDetailError{Reason: "pump_orders_truncated", Err: ErrTruncatedFrame}
		}
		count := binary.LittleEndian.Uint32(payload[1:5])
		msg.Count = count
		body := payload[5:]
		if count > uint32(len(body)/pumpOrderItemSize) {
			msg.NeedsResync = true
			return msg, nil
		}
		isHistory := subtag == PumpSubtagOrderHistory
		for i := range count {
			item := body[int(i)*pumpOrderItemSize : int(i+1)*pumpOrderItemSize]
			ord, ok := parsePumpOrderItem(item, login)
			if !ok {
				msg.NeedsResync = true
				continue
			}
			msg.Orders = append(msg.Orders, OrderPumpItem{
				Order:   ord,
				Removed: isHistory || ord.VolumeUnits == 0,
			})
		}
		return msg, nil

	case PumpSubtagDealsAndPositions:
		if len(payload) < 5 {
			return nil, &ParseDetailError{Reason: "pump_deals_truncated", Err: ErrTruncatedFrame}
		}
		count := binary.LittleEndian.Uint32(payload[1:5])
		msg.Count = count
		body := payload[5:]
		off := 0
		for i := range count {
			if off+pumpDealItemSize > len(body) {
				msg.NeedsResync = true
				break
			}
			chunk := body[off : off+pumpDealItemSize]
			dealSlice := chunk[pumpDealHeaderSize : pumpDealHeaderSize+DealRecordSize]
			posSlice := chunk[pumpDealHeaderSize+DealRecordSize : pumpDealHeaderSize+DealRecordSize+nativePositionSize]

			var item DealPositionPumpItem
			if deal, err := ParseDealRecord(dealSlice, login); err == nil {
				item.HasDeal = true
				item.Deal = deal
			}
			if binary.LittleEndian.Uint64(posSlice[posLoginOffset:posLoginOffset+8]) == login {
				if pos, err := ParsePositionRecord(posSlice, login); err == nil {
					item.Position = pos
					if pos.VolumeUnits > 0 {
						item.HasPosition = true
					} else {
						item.PositionClosed = true
					}
				}
			}
			if !item.HasPosition && !item.PositionClosed && item.HasDeal && (item.Deal.Entry == 1 || item.Deal.Entry == 3) && item.Deal.Position > 0 {
				// Position block zeroed or partially cleared on full close; deal carries closed position ID.
				item.PositionClosed = true
			}
			msg.DealPositions = append(msg.DealPositions, item)

			list1 := binary.LittleEndian.Uint32(chunk[pumpDealItemSize-8 : pumpDealItemSize-4])
			list2 := binary.LittleEndian.Uint32(chunk[pumpDealItemSize-4 : pumpDealItemSize])
			off += pumpDealItemSize
			if (list1 != 0 || list2 != 0) && i+1 < count {
				msg.NeedsResync = true
				break
			}
		}
		return msg, nil

	case PumpSubtagSymbols, PumpSubtagSymbolGroups, PumpSubtagGroups,
		PumpSubtagTickers, PumpSubtagSpreads, PumpSubtagLeverage:
		msg.ConfigInvalid = true
		return msg, nil

	default:
		return msg, nil
	}
}

func parsePumpAccount0x13(body []byte, login uint64) (AccountSnapshot, bool) {
	if len(body) < AccountRecordSize {
		return AccountSnapshot{}, false
	}
	var loginBytes [8]byte
	binary.LittleEndian.PutUint64(loginBytes[:], login)

	// Prefer tagged 0x25 || login marker if present.
	var tagged [9]byte
	tagged[0] = AccountRecordTag
	copy(tagged[1:], loginBytes[:])
	if idx := bytes.Index(body, tagged[:]); idx >= 0 && idx+1+AccountRecordSize <= len(body) {
		if acct, ok := decodeAccountRecord(body[idx+1:idx+1+AccountRecordSize], login); ok {
			return acct, true
		}
	}

	// Otherwise scan for embedded 2996-byte AccountRecord aligned by login.
	for pos := 0; pos+AccountRecordSize <= len(body); {
		rel := bytes.Index(body[pos:len(body)-AccountRecordSize+8], loginBytes[:])
		if rel < 0 {
			break
		}
		off := pos + rel
		if acct, ok := decodeAccountRecord(body[off:off+AccountRecordSize], login); ok {
			return acct, true
		}
		pos = off + 1
	}
	return AccountSnapshot{}, false
}

func decodeAccountRecord(record []byte, login uint64) (AccountSnapshot, bool) {
	if len(record) != AccountRecordSize || binary.LittleEndian.Uint64(record[0:8]) != login {
		return AccountSnapshot{}, false
	}
	balance := math.Float64frombits(binary.LittleEndian.Uint64(record[1836:1844]))
	credit := math.Float64frombits(binary.LittleEndian.Uint64(record[1844:1852]))
	if math.IsNaN(balance) || math.IsInf(balance, 0) || math.IsNaN(credit) || math.IsInf(credit, 0) {
		return AccountSnapshot{}, false
	}
	flags := binary.LittleEndian.Uint32(record[456:460])
	var leverage uint32
	if value := int32(binary.LittleEndian.Uint32(record[2020:2024])); value > 0 && value <= 100000 {
		leverage = uint32(value)
	}
	name := decodeUTF16String(record[24:152])
	currency := decodeUTF16String(record[336:368])
	if currency != "" && !validCurrencyCode(currency) {
		return AccountSnapshot{}, false
	}
	if currency == "" {
		currency = "USD"
	}
	return AccountSnapshot{
		Login:      login,
		Balance:    balance,
		Credit:     credit,
		Leverage:   leverage,
		Currency:   currency,
		IsInvestor: flags&InvestorFlag != 0,
		Name:       name,
	}, true
}

func validCurrencyCode(code string) bool {
	if len(code) < 2 || len(code) > 12 {
		return false
	}
	for i := range len(code) {
		c := code[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func parsePumpOrderItem(item []byte, login uint64) (OrderSnapshot, bool) {
	var loginBytes [8]byte
	binary.LittleEndian.PutUint64(loginBytes[:], login)
	const tailFromLogin = nativePositionSize - posLoginOffset // 600
	for i := posLoginOffset; i+tailFromLogin <= len(item); i++ {
		if !bytes.Equal(item[i:i+8], loginBytes[:]) {
			continue
		}
		row := item[i-posLoginOffset : i+tailFromLogin]
		ord, err := ParseOrderRecord(row, login)
		if err == nil {
			return ord, true
		}
	}
	return OrderSnapshot{}, false
}
