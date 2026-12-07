package protocol

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

const (
	TypeKeepalive       uint8 = 0x0A // 10: bidirectional zero-payload keepalive
	TypeControl0D       uint8 = 0x0D // 13: control frame
	TypeMaint1F         uint8 = 0x1F // 31: 3-hour periodic maintenance frame (zero payload)
	TypeTickStream      uint8 = 0x32 // 50: BitStream tick stream (S->C)
	TypeQuoteSnapshot   uint8 = 0x33 // 51: initial BitStream quote snapshot (S->C)
	TypeOrderBook       uint8 = 0x34 // 52: DOM / order book (S->C)
	TypeNewsPump        uint8 = 0x35 // 53: news notification (S->C)
	TypeMailPump        uint8 = 0x36 // 54: mail notification (S->C)
	TypeTradePump       uint8 = 0x37 // 55: trade/order/position/user pumping (S->C)
	TypeChartUpdate     uint8 = 0x38 // 56: chart bar update (S->C)
	TypeBarsHistory     uint8 = 0x66 // 102: bars history
	TypeSubscribeQuotes uint8 = 0x69 // 105: quote subscription request & ack
	TypeSubscribeBook   uint8 = 0x6A // 106: DOM subscription

	SubscribeQuotesSubtag uint8 = 0x09

	maxPendingMessages = 64
	maxSubscribeCount  = 4096
)

// ErrReadOnlyViolation is returned if an outbound frame is not in the audited
// read-only command allowlist. It is checked before encryption and socket I/O.
var ErrReadOnlyViolation = errors.New("mt5: outbound frame blocked by read-only policy")

// ValidateReadOnlyOutbound enforces the strict read-only boundary before
// OutState.Encode or WriteFrame. No trading/order/modification frame can pass.
func ValidateReadOnlyOutbound(msgType uint8, payload []byte) error {
	switch msgType {
	case TypeKeepalive, TypeMaint1F:
		if len(payload) != 0 {
			return ErrReadOnlyViolation
		}
		return nil
	case TypeInitialSync:
		return nil
	case TypeHistory:
		if len(payload) != 21 || payload[0] != dealHistoryCommand {
			return ErrReadOnlyViolation
		}
		return nil
	case TypeSubscribeQuotes:
		if len(payload) < 5 || payload[0] != SubscribeQuotesSubtag {
			return ErrReadOnlyViolation
		}
		count := binary.LittleEndian.Uint32(payload[1:5])
		if count > maxSubscribeCount || len(payload) != 5+int(count)*4 {
			return ErrReadOnlyViolation
		}
		return nil
	default:
		return ErrReadOnlyViolation
	}
}

// BuildSubscribeQuotesPayload constructs a Type 0x69 plaintext payload (0x100336e4c).
func BuildSubscribeQuotesPayload(symbolIDs []uint32) []byte {
	buf := make([]byte, 5+len(symbolIDs)*4)
	buf[0] = SubscribeQuotesSubtag
	binary.LittleEndian.PutUint32(buf[1:5], uint32(len(symbolIDs)))
	for i, id := range symbolIDs {
		binary.LittleEndian.PutUint32(buf[5+i*4:9+i*4], id)
	}
	return buf
}

// SubscribeQuotesEntry is one 8-byte confirmation entry in a 0x69 ack.
type SubscribeQuotesEntry struct {
	SymbolID uint32
	Flags    uint32
}

// SubscribeQuotesAck represents a decoded server Type 0x69 receipt.
// Note: server 0x69 acks use Sequence Space B (e.g., seq=1) and do NOT echo sentSeq.
type SubscribeQuotesAck struct {
	Status  uint32
	Subtag  uint8
	Entries []SubscribeQuotesEntry
}

// ParseSubscribeQuotesAck validates and parses a Type 0x69 server ack payload.
func ParseSubscribeQuotesAck(payload []byte) (SubscribeQuotesAck, error) {
	if len(payload) < 9 {
		return SubscribeQuotesAck{}, &ParseDetailError{Reason: "subscribe_ack_truncated", Err: ErrTruncatedFrame}
	}
	status := binary.LittleEndian.Uint32(payload[0:4])
	subtag := payload[4]
	if subtag != SubscribeQuotesSubtag {
		return SubscribeQuotesAck{}, &ParseDetailError{Reason: "subscribe_ack_subtag", Err: ErrProtocolMismatch}
	}
	count := binary.LittleEndian.Uint32(payload[5:9])
	if count > maxSubscribeCount || len(payload) != 9+int(count)*8 {
		return SubscribeQuotesAck{}, &ParseDetailError{Reason: "subscribe_ack_length", Err: ErrProtocolMismatch}
	}
	entries := make([]SubscribeQuotesEntry, count)
	for i := range count {
		off := 9 + int(i)*8
		entries[i] = SubscribeQuotesEntry{
			SymbolID: binary.LittleEndian.Uint32(payload[off : off+4]),
			Flags:    binary.LittleEndian.Uint32(payload[off+4 : off+8]),
		}
	}
	return SubscribeQuotesAck{
		Status:  status,
		Subtag:  subtag,
		Entries: entries,
	}, nil
}

// StreamWriter serializes all outbound post-sync frames through a single mutex
// so OutState.Encode, client sequence increments, and wire writes stay strictly ordered.
type StreamWriter struct {
	mu       sync.Mutex
	w        io.Writer
	outState *RollingPayload
	nextSeq  uint16
}

// NewStreamWriter initializes a StreamWriter starting at nextSeq (typically 4 after 0x0C sync).
func NewStreamWriter(w io.Writer, outState *RollingPayload, nextSeq uint16) *StreamWriter {
	if nextSeq == 0 {
		nextSeq = 4
	}
	return &StreamWriter{
		w:        w,
		outState: outState,
		nextSeq:  nextSeq,
	}
}

// SendFrame validates the read-only allowlist, allocates the next client Sequence,
// optionally runs beforeWrite(seq) under write lock, encodes with OutState, and writes.
func (sw *StreamWriter) SendFrame(msgType uint8, plain []byte, beforeWrite func(seq uint16)) (uint16, error) {
	if err := ValidateReadOnlyOutbound(msgType, plain); err != nil {
		return 0, err
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()

	seq := sw.nextSeq
	sw.nextSeq++
	if sw.nextSeq == 0 {
		sw.nextSeq = 1
	}
	if beforeWrite != nil {
		beforeWrite(seq)
	}
	var payload []byte
	if len(plain) > 0 {
		payload = sw.outState.Encode(plain)
	}
	hdr := FrameHeader{
		Type:     msgType,
		Length:   uint32(len(payload)),
		Sequence: seq,
		Flags:    FlagFinal,
	}
	if err := WriteFrame(sw.w, hdr, payload); err != nil {
		return seq, err
	}
	return seq, nil
}

// SendKeepalive sends a 9-byte zero-payload Type 0x0A keepalive frame.
func (sw *StreamWriter) SendKeepalive() (uint16, error) {
	return sw.SendFrame(TypeKeepalive, nil, nil)
}

// SendMaintenance sends a 9-byte zero-payload Type 0x1F periodic maintenance frame.
func (sw *StreamWriter) SendMaintenance() (uint16, error) {
	return sw.SendFrame(TypeMaint1F, nil, nil)
}

// DemuxedMessage is one fully reassembled, decrypted, and decompressed inbound MT5 message.
type DemuxedMessage struct {
	Type     uint8
	Sequence uint16
	Payload  []byte
}

type demuxKey struct {
	msgType uint8
	seq     uint16
}

// FrameDemuxer decodes every inbound post-auth frame strictly in wire order
// through InState.Decode and reassembles multi-fragment messages by (Type, Sequence).
// It MUST be owned by a single read goroutine.
type FrameDemuxer struct {
	inState   *RollingPayload
	pending   map[demuxKey][]byte
	framesIn  uint64
}

// NewFrameDemuxer constructs a FrameDemuxer bound to an authenticated InState.
func NewFrameDemuxer(inState *RollingPayload) *FrameDemuxer {
	return &FrameDemuxer{
		inState: inState,
		pending: make(map[demuxKey][]byte),
	}
}

// FramesRead returns the total number of raw wire frames decoded so far.
func (d *FrameDemuxer) FramesRead() uint64 {
	return d.framesIn
}

// NextMessage reads frames from r until one complete message is reassembled.
// Every inbound frame passes through InState.Decode unconditionally.
func (d *FrameDemuxer) NextMessage(r io.Reader) (DemuxedMessage, error) {
	for {
		hdr, err := ReadHeader(r)
		if err != nil {
			return DemuxedMessage{}, err
		}
		raw, err := ReadFramePayload(r, hdr.Length)
		if err != nil {
			return DemuxedMessage{}, err
		}
		d.framesIn++

		compressed := (hdr.Flags & FlagCompressed) != 0
		var plain []byte
		if len(raw) > 0 {
			plain = d.inState.Decode(raw, compressed)
		}

		if hdr.Type == TypeKeepalive {
			if hdr.Length != 0 {
				return DemuxedMessage{}, &ParseDetailError{Reason: "keepalive_nonzero_payload", Err: ErrProtocolMismatch}
			}
			return DemuxedMessage{Type: TypeKeepalive, Sequence: hdr.Sequence}, nil
		}

		if compressed {
			plain, err = DecompressLZO(plain)
			if err != nil {
				return DemuxedMessage{}, err
			}
		}

		key := demuxKey{msgType: hdr.Type, seq: hdr.Sequence}
		limit := MaxFrameSize
		if hdr.Type == TypeHistory {
			limit = MaxHistoryReplySize
		}

		existing, hasPending := d.pending[key]
		if !hasPending && (hdr.Flags&FlagFinal) != 0 {
			if len(plain) > limit {
				return DemuxedMessage{}, ErrFrameTooLarge
			}
			return DemuxedMessage{
				Type:     hdr.Type,
				Sequence: hdr.Sequence,
				Payload:  plain,
			}, nil
		}

		if !hasPending && len(d.pending) >= maxPendingMessages {
			return DemuxedMessage{}, &ParseDetailError{Reason: "demux_pending_limit", Err: ErrFrameTooLarge}
		}
		if len(existing) > limit-len(plain) {
			delete(d.pending, key)
			return DemuxedMessage{}, ErrFrameTooLarge
		}
		combined := append(existing, plain...)
		if (hdr.Flags & FlagFinal) != 0 {
			delete(d.pending, key)
			return DemuxedMessage{
				Type:     hdr.Type,
				Sequence: hdr.Sequence,
				Payload:  combined,
			}, nil
		}
		d.pending[key] = combined
	}
}
