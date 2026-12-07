package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
)

// Verified MT4 continuous-stream command and server push opcodes.
const (
	OpcodeKeepalive     byte = 0x02
	OpcodeDisconnect    byte = 0x0d
	OpcodeSubscribe     byte = 0x96
	OpcodeTicks         byte = 0x97
	OpcodeNews          byte = 0x98
	OpcodeMail          byte = 0x99
	OpcodeSymbolsUpdate byte = 0x9a
	OpcodeTradeUpdates  byte = 0x9b
	OpcodeRatesUpdate   byte = 0x9c
	OpcodeNewsBody      byte = 0x9d
	OpcodeGroupsUpdate  byte = 0xab
)

const (
	TickRecordSize        = 14
	TradeUpdateRecordSize = 272 // 0x110 = 0x30 header + 224B TradeRecord
	RateInfoHeaderSize    = 24
	RateInfoRecordSize    = 28
	MaxRateInfoCount      = 0xffff
	MaxMailPayload        = 512 << 10
	MaxNewsPayload        = 8 << 20
	MaxNewsBodyPayload    = 256 << 10
	mailHeaderSize        = 224
	mailBodyLenOffset     = 0xd4
	newsHeaderSize        = 6
)

// PingCommand returns the 1-byte read-only keepalive command (0x02).
func PingCommand() []byte {
	return []byte{OpcodeKeepalive}
}

// DisconnectCommand returns the 1-byte graceful disconnect command (0x0d).
func DisconnectCommand() []byte {
	return []byte{OpcodeDisconnect}
}

// SubscribeQuotesCommand builds the replacement 0x96 quote subscription payload
// with deduplicated, ascending-sorted uint16 symbol indices (+0x74 ConSymbol.count).
func SubscribeQuotesCommand(indices []uint16) ([]byte, error) {
	unique := make([]uint16, len(indices))
	copy(unique, indices)
	slices.Sort(unique)
	unique = slices.Compact(unique)
	if len(unique) > MaxSubscribeSymbols {
		return nil, ErrResourceLimit
	}
	cmd := make([]byte, 3+2*len(unique))
	cmd[0] = OpcodeSubscribe
	binary.LittleEndian.PutUint16(cmd[1:3], uint16(len(unique)))
	for i, idx := range unique {
		binary.LittleEndian.PutUint16(cmd[3+2*i:5+2*i], idx)
	}
	return cmd, nil
}

// RawTick is one 14-byte entry decoded from a 0x97 server tick push.
// When Time == 0 (IsDailyHighLow == true), offsets +0x06 and +0x0A carry
// fixed-point uint32 daily high/low values (u32 / 10^digits), NOT float32 Bid/Ask.
type RawTick struct {
	SymbolIndex    uint16
	Time           uint32
	IsDailyHighLow bool
	Bid, Ask       float64
	DailyHighRaw   uint32
	DailyLowRaw    uint32
}

// TradeUpdateRecord is one 272-byte entry decoded from a 0x9b LZO push block.
type TradeUpdateRecord struct {
	HeaderID       uint32
	Action         uint32 // 0=add, 1=delete/close, 2=modify
	Balance        float64
	Credit         float64
	UpdatesBalance bool
	Trade          TradeInfo
}

// PushFrame holds one decoded server push message consumed from the Rx stream.
type PushFrame struct {
	Opcode       byte
	Ticks        []RawTick
	TradeUpdates []TradeUpdateRecord
	SymbolsData  []byte
	GroupsData   []byte
	RatesCount   uint32
}

// ParseTradeUpdates decodes a decompressed 0x9b payload (N * 272 bytes).
func ParseTradeUpdates(data []byte) ([]TradeUpdateRecord, error) {
	if len(data)%TradeUpdateRecordSize != 0 {
		return nil, errors.New("trade update payload has an invalid record boundary")
	}
	count := len(data) / TradeUpdateRecordSize
	updates := make([]TradeUpdateRecord, 0, count)
	for i := range count {
		row := data[i*TradeUpdateRecordSize : (i+1)*TradeUpdateRecordSize]
		headerID := binary.LittleEndian.Uint32(row[0x00:0x04])
		action := binary.LittleEndian.Uint32(row[0x04:0x08])
		balance := moneyAt(row, 0x18)
		credit := moneyAt(row, 0x20)
		if !isFinite(balance) || !isFinite(credit) {
			return nil, errors.New("trade update balance or credit is not finite")
		}
		records, err := ParseTradeRecords(row[0x30 : 0x30+TradeRecordSize])
		if err != nil {
			return nil, err
		}
		trade := records[0]
		// Verified client rule (0x1000a1b4c..0x1000a1b78): balance/credit overwrite
		// applies only when action==1, cmd in {0,1,6,7} (mask 0xC3), and close_time!=0.
		updatesBalance := action == 1 &&
			(trade.Command == 0 || trade.Command == 1 || trade.Command == 6 || trade.Command == 7) &&
			trade.Time40 != 0
		updates = append(updates, TradeUpdateRecord{
			HeaderID:       headerID,
			Action:         action,
			Balance:        balance,
			Credit:         credit,
			UpdatesBalance: updatesBalance,
			Trade:          trade,
		})
	}
	return updates, nil
}

// ReadPushFrame reads the next opcode byte and complete frame from the continuous
// Rx stream. Any unknown opcode fails with ErrUnsupportedProtocol so callers close
// the connection rather than losing cipher synchronization.
func ReadPushFrame(reader io.Reader, state *StreamState) (PushFrame, error) {
	op, err := state.Read(reader, 1)
	if err != nil {
		return PushFrame{}, err
	}
	return ReadPushFrameAfterOpcode(reader, state, op[0])
}

// ReadPushFrameAfterOpcode consumes and decodes the body of a server push frame
// whose leading opcode byte has already been decoded from state.
func ReadPushFrameAfterOpcode(reader io.Reader, state *StreamState, opcode byte) (PushFrame, error) {
	switch opcode {
	case OpcodeKeepalive, OpcodeDisconnect:
		return PushFrame{Opcode: opcode}, nil

	case OpcodeTicks:
		countBuf, err := state.Read(reader, 1)
		if err != nil {
			return PushFrame{}, err
		}
		count := int(countBuf[0])
		raw, err := state.Read(reader, count*TickRecordSize)
		if err != nil {
			return PushFrame{}, err
		}
		ticks := make([]RawTick, 0, count)
		for i := range count {
			rec := raw[i*TickRecordSize : (i+1)*TickRecordSize]
			symIdx := binary.LittleEndian.Uint16(rec[0:2])
			ts := binary.LittleEndian.Uint32(rec[2:6])
			if ts == 0 {
				ticks = append(ticks, RawTick{
					SymbolIndex:    symIdx,
					Time:           0,
					IsDailyHighLow: true,
					DailyHighRaw:   binary.LittleEndian.Uint32(rec[6:10]),
					DailyLowRaw:    binary.LittleEndian.Uint32(rec[10:14]),
				})
				continue
			}
			bid := float64(math.Float32frombits(binary.LittleEndian.Uint32(rec[6:10])))
			ask := float64(math.Float32frombits(binary.LittleEndian.Uint32(rec[10:14])))
			if !isFinite(bid) || !isFinite(ask) {
				return PushFrame{}, errors.New("tick bid or ask is not finite")
			}
			ticks = append(ticks, RawTick{
				SymbolIndex: symIdx,
				Time:        ts,
				Bid:         bid,
				Ask:         ask,
			})
		}
		return PushFrame{Opcode: opcode, Ticks: ticks}, nil

	case OpcodeTradeUpdates:
		plain, err := ReadCompressed(reader, state, SyncLimit)
		if err != nil {
			return PushFrame{}, err
		}
		updates, err := ParseTradeUpdates(plain)
		if err != nil {
			return PushFrame{}, err
		}
		return PushFrame{Opcode: opcode, TradeUpdates: updates}, nil

	case OpcodeSymbolsUpdate:
		plain, err := ReadCompressed(reader, state, SyncLimit)
		if err != nil {
			return PushFrame{}, err
		}
		if len(plain)%SymbolStride != 0 {
			return PushFrame{}, errors.New("symbol update payload has an invalid record boundary")
		}
		return PushFrame{Opcode: opcode, SymbolsData: plain}, nil

	case OpcodeGroupsUpdate:
		plain, err := ReadCompressed(reader, state, SyncLimit)
		if err != nil {
			return PushFrame{}, err
		}
		if len(plain)%GroupUpdateRecordSize != 0 {
			return PushFrame{}, errors.New("group update payload has an invalid record boundary")
		}
		return PushFrame{Opcode: opcode, GroupsData: plain}, nil

	case OpcodeRatesUpdate:
		hdr, err := state.Read(reader, RateInfoHeaderSize)
		if err != nil {
			return PushFrame{}, err
		}
		count := binary.LittleEndian.Uint32(hdr[0x14:0x18])
		if count < 1 || count > MaxRateInfoCount {
			return PushFrame{}, errors.New("rate update count is outside the verified range")
		}
		if _, err := state.Read(reader, int(count)*RateInfoRecordSize); err != nil {
			return PushFrame{}, err
		}
		return PushFrame{Opcode: opcode, RatesCount: count}, nil

	case OpcodeMail:
		plain, err := ReadCompressed(reader, state, MaxMailPayload)
		if err != nil {
			return PushFrame{}, err
		}
		if len(plain) > 0 {
			if len(plain) < mailHeaderSize {
				return PushFrame{}, errors.New("mail push payload is shorter than the verified header")
			}
			bodyLen := binary.LittleEndian.Uint32(plain[mailBodyLenOffset : mailBodyLenOffset+4])
			if uint64(mailHeaderSize)+uint64(bodyLen) > uint64(len(plain)) {
				return PushFrame{}, errors.New("mail push body length exceeds payload boundary")
			}
		}
		return PushFrame{Opcode: opcode}, nil

	case OpcodeNews:
		if err := readNewsV2Payload(reader, state); err != nil {
			return PushFrame{}, err
		}
		return PushFrame{Opcode: opcode}, nil

	case OpcodeNewsBody:
		status, err := state.Read(reader, 1)
		if err != nil {
			return PushFrame{}, err
		}
		if status[0] == 0 {
			if err := readNewsV2Payload(reader, state); err != nil {
				return PushFrame{}, err
			}
		} else {
			if _, err := state.Read(reader, 4); err != nil {
				return PushFrame{}, err
			}
			if _, err := ReadCompressed(reader, state, MaxNewsBodyPayload); err != nil {
				return PushFrame{}, err
			}
		}
		return PushFrame{Opcode: opcode}, nil

	default:
		return PushFrame{}, fmt.Errorf("%w: unknown push opcode 0x%02x", ErrUnsupportedProtocol, opcode)
	}
}

func readNewsV2Payload(reader io.Reader, state *StreamState) error {
	hdr, err := state.Read(reader, newsHeaderSize)
	if err != nil {
		return err
	}
	bodyLen := binary.LittleEndian.Uint32(hdr[0:4])
	if bodyLen > MaxNewsPayload {
		return ErrResourceLimit
	}
	if bodyLen > 0 {
		if _, err := state.Read(reader, int(bodyLen)); err != nil {
			return err
		}
	}
	return nil
}
