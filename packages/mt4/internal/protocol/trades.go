package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
)

// Offsets are relative to a decoded 224-byte TradeRecord. Time fields keep
// their wire offsets until open/close semantics are independently checked.
type TradeInfo struct {
	Ticket                          int32
	Symbol                          string
	Comment                         string
	Digits, Command                 int32
	VolumeHundredths                int32
	Time20, Time40                  uint32
	OpenPrice, ClosePrice           float64
	ConvRate                        float64
	MarginRate                      float64
	Sl, Tp                          float64
	Commission, Swap, Profit, Taxes float64
}

func ParseTradeRecords(data []byte) ([]TradeInfo, error) {
	if len(data)%TradeRecordSize != 0 {
		return nil, errors.New("trade Record array has a partial final Record")
	}
	count := len(data) / TradeRecordSize
	if count == 0 {
		return []TradeInfo{}, nil
	}
	result := make([]TradeInfo, count)
	var lastSymBuf [12]byte
	lastSymLen := -1
	var lastSym string

	for idx := 0; idx < count; idx++ {
		item := data[idx*TradeRecordSize : (idx+1)*TradeRecordSize]
		cmd := int32(binary.LittleEndian.Uint32(item[0x18:0x1c]))
		if cmd < 0 || cmd > 7 {
			return nil, ErrUnsupportedProtocol
		}
		digits := int32(binary.LittleEndian.Uint32(item[0x14:0x18]))
		if digits < 0 || digits > 16 {
			return nil, errors.New("trade price precision is outside the supported range")
		}

		symBytes := trimZero(item[8:20])
		var symbol string
		if len(symBytes) > 0 {
			if len(symBytes) == lastSymLen && bytes.Equal(lastSymBuf[:lastSymLen], symBytes) {
				symbol = lastSym
			} else {
				symbol = string(symBytes)
				lastSymLen = copy(lastSymBuf[:], symBytes)
				lastSym = symbol
			}
		}

		volume := int32(binary.LittleEndian.Uint32(item[0x1c:0x20]))
		time20 := binary.LittleEndian.Uint32(item[0x20:0x24])
		time40 := binary.LittleEndian.Uint32(item[0x40:0x44])
		if cmd <= 5 && (symbol == "" || volume <= 0 || time20 > math.MaxInt32 || time40 > math.MaxInt32) {
			return nil, errors.New("trade has an invalid symbol, volume or timestamp")
		}

		openPrice := math.Float64frombits(binary.LittleEndian.Uint64(item[0x28:0x30]))
		sl := math.Float64frombits(binary.LittleEndian.Uint64(item[0x30:0x38]))
		tp := math.Float64frombits(binary.LittleEndian.Uint64(item[0x38:0x40]))
		convRate := math.Float64frombits(binary.LittleEndian.Uint64(item[0x50:0x58]))
		commission := math.Float64frombits(binary.LittleEndian.Uint64(item[0x60:0x68]))
		swap := math.Float64frombits(binary.LittleEndian.Uint64(item[0x70:0x78]))
		closePrice := math.Float64frombits(binary.LittleEndian.Uint64(item[0x78:0x80]))
		profit := math.Float64frombits(binary.LittleEndian.Uint64(item[0x80:0x88]))
		taxes := math.Float64frombits(binary.LittleEndian.Uint64(item[0x88:0x90]))
		marginRate := math.Float64frombits(binary.LittleEndian.Uint64(item[0xc0:0xc8]))
		if !finiteFloat64(openPrice) || !finiteFloat64(sl) || !finiteFloat64(tp) ||
			!finiteFloat64(convRate) || !finiteFloat64(commission) || !finiteFloat64(swap) ||
			!finiteFloat64(closePrice) || !finiteFloat64(profit) || !finiteFloat64(taxes) ||
			!finiteFloat64(marginRate) {
			return nil, errors.New("trade price or money field is not finite")
		}

		result[idx] = TradeInfo{
			Ticket:           int32(binary.LittleEndian.Uint32(item[0:4])),
			Symbol:           symbol,
			Comment:          tradeText(item[0x94:0xb4]),
			Digits:           digits,
			Command:          cmd,
			VolumeHundredths: volume,
			Time20:           time20,
			Time40:           time40,
			OpenPrice:        openPrice,
			ClosePrice:       closePrice,
			ConvRate:         convRate,
			MarginRate:       marginRate,
			Sl:               sl,
			Tp:               tp,
			Commission:       commission,
			Swap:             swap,
			Profit:           profit,
			Taxes:            taxes,
		}
	}
	return result, nil
}

func finiteFloat64(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func trimZero(value []byte) []byte {
	if end := bytes.IndexByte(value, 0); end >= 0 {
		return value[:end]
	}
	return value
}

func tradeText(value []byte) string {
	value = trimZero(value)
	if len(value) == 0 {
		return ""
	}
	return string(value)
}
