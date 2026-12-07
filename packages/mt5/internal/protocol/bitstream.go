package protocol

import (
	"math"
	"math/bits"
)

const (
	bitStreamHdrBits = 2
	bitStreamMaxVal  = 3
)

var pow10Table = [12]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5,
	1e6, 1e7, 1e8, 1e9, 1e10, 1e11,
}

// ScalePrice converts an MT5 fixed-point integer price to float64 matching 0x10015e768.
func ScalePrice(raw uint64, digits uint32) float64 {
	idx := int(digits)
	if idx >= len(pow10Table) {
		idx = len(pow10Table) - 1
	}
	return float64(int64(raw)) / pow10Table[idx]
}

// BitStreamReader decodes LSB-first MT5 BitStream payloads (hdr_bits=2, max_val=3).
type BitStreamReader struct {
	data    []byte
	bitLen  int
	bitPos  int
	hdrBits int
	maxVal  uint64
}

// NewBitStreamReader constructs an MT5 BitStreamReader with verified parameters (2, 3).
func NewBitStreamReader(data []byte) *BitStreamReader {
	return &BitStreamReader{
		data:    data,
		bitLen:  len(data) * 8,
		hdrBits: bitStreamHdrBits,
		maxVal:  bitStreamMaxVal,
	}
}

// BitsRemaining reports unread bits remaining in the stream.
func (r *BitStreamReader) BitsRemaining() int {
	return r.bitLen - r.bitPos
}

// ReadBits reads count bits in LSB-first order (0 <= count <= 64).
func (r *BitStreamReader) ReadBits(count int) (uint64, error) {
	if count == 0 {
		return 0, nil
	}
	if count < 0 || count > 64 || r.bitPos+count > r.bitLen {
		return 0, &ParseDetailError{Reason: "bitstream_truncated", Err: ErrTruncatedFrame}
	}
	var value uint64
	for outBit := range count {
		byteIdx := r.bitPos >> 3
		bitIdx := uint(r.bitPos & 7)
		if (r.data[byteIdx]>>bitIdx)&1 != 0 {
			value |= 1 << uint(outBit)
		}
		r.bitPos++
	}
	return value, nil
}

// ReadVarUint reads an MT5 variable-length unsigned integer bounded by maxBytes.
func (r *BitStreamReader) ReadVarUint(maxBytes int) (uint64, error) {
	maxBits := maxBytes * 8
	var pairs int
	for {
		part, err := r.ReadBits(r.hdrBits)
		if err != nil {
			return 0, err
		}
		pairs += int(part)
		if part != r.maxVal {
			break
		}
		if pairs*2 > maxBits {
			return 0, &ParseDetailError{Reason: "bitstream_varint_width", Err: ErrProtocolMismatch}
		}
	}
	bitWidth := (pairs << 1) & 0xFE
	if pairs*2 > maxBits || bitWidth > maxBits {
		return 0, &ParseDetailError{Reason: "bitstream_varint_width", Err: ErrProtocolMismatch}
	}
	return r.ReadBits(bitWidth)
}

// AlignNextByte advances bitPos to the next byte boundary matching 0x100122244.
func (r *BitStreamReader) AlignNextByte() bool {
	nextPos := (r.bitPos &^ 7) + 8
	if nextPos > r.bitLen {
		return false
	}
	r.bitPos = nextPos
	return true
}

// BitStreamWriter encodes LSB-first MT5 BitStream payloads (hdr_bits=2, max_val=3).
type BitStreamWriter struct {
	buf     []byte
	bitPos  int
	hdrBits int
	maxVal  int
}

// NewBitStreamWriter constructs an MT5 BitStreamWriter with verified parameters (2, 3).
func NewBitStreamWriter() *BitStreamWriter {
	return &BitStreamWriter{
		hdrBits: bitStreamHdrBits,
		maxVal:  bitStreamMaxVal,
	}
}

// WriteBits writes the lowest count bits of value in LSB-first order.
func (w *BitStreamWriter) WriteBits(value uint64, count int) {
	for i := range count {
		byteIdx := w.bitPos >> 3
		bitIdx := uint(w.bitPos & 7)
		if byteIdx >= len(w.buf) {
			w.buf = append(w.buf, 0)
		}
		if (value>>uint(i))&1 != 0 {
			w.buf[byteIdx] |= 1 << bitIdx
		}
		w.bitPos++
	}
}

// WriteVarUint encodes value as an MT5 variable-length unsigned integer.
func (w *BitStreamWriter) WriteVarUint(value uint64, maxBytes int) error {
	bitsNeeded := bits.Len64(value)
	pairs := (bitsNeeded + 1) / 2
	if pairs*2 > maxBytes*8 {
		return &ParseDetailError{Reason: "bitstream_varint_width", Err: ErrProtocolMismatch}
	}
	rem := pairs
	for rem >= w.maxVal {
		w.WriteBits(uint64(w.maxVal), w.hdrBits)
		rem -= w.maxVal
	}
	w.WriteBits(uint64(rem), w.hdrBits)
	w.WriteBits(value, pairs*2)
	return nil
}

// AlignNextByte pads zero bits to the next byte boundary matching 0x100122244.
func (w *BitStreamWriter) AlignNextByte() {
	nextPos := (w.bitPos &^ 7) + 8
	for w.bitPos < nextPos {
		w.WriteBits(0, 1)
	}
}

// Bytes returns the encoded bitstream bytes.
func (w *BitStreamWriter) Bytes() []byte {
	out := make([]byte, len(w.buf))
	copy(out, w.buf)
	return out
}

// TickRecord represents one decoded tick from an MT5 Type 0x32 BitStream frame.
type TickRecord struct {
	SymbolID    uint32
	TimeSec     uint64
	TimeMS      int64
	Mask        uint64
	HasBid      bool
	HasAsk      bool
	HasLast     bool
	HasVolume   bool
	BidRaw      uint64
	AskRaw      uint64
	LastRaw     uint64
	VolumeExt   uint64
	BankOrFlags uint16
	Field3C     uint64
	Field44     uint64
}

// DecodeTickStream0x32 decodes all bit-packed ticks from a Type 0x32 payload (0x100338288).
func DecodeTickStream0x32(payload []byte) ([]TickRecord, error) {
	r := NewBitStreamReader(payload)
	var out []TickRecord
	for r.BitsRemaining() >= 6 {
		symID, err := r.ReadVarUint(4)
		if err != nil {
			return nil, err
		}
		timeSec, err := r.ReadVarUint(8)
		if err != nil {
			return nil, err
		}
		mask, err := r.ReadVarUint(8)
		if err != nil {
			return nil, err
		}
		rec := TickRecord{
			SymbolID:    uint32(symID),
			TimeSec:     timeSec,
			TimeMS:      int64(timeSec) * 1000,
			Mask:        mask,
			BankOrFlags: 0xFFFF,
		}
		if mask&0x01 != 0 {
			rec.BidRaw, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
			rec.HasBid = true
		}
		if mask&0x02 != 0 {
			rec.AskRaw, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
			rec.HasAsk = true
		}
		if mask&0x04 != 0 {
			rec.LastRaw, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
			rec.HasLast = true
		}
		var volInt uint64
		if mask&0x08 != 0 {
			volInt, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
		}
		if mask&0x10 != 0 {
			rec.Field3C, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
		}
		if mask&0x20 != 0 {
			bank, err := r.ReadVarUint(2)
			if err != nil {
				return nil, err
			}
			rec.BankOrFlags = uint16(bank)
		}
		if mask&0x40 != 0 {
			frac, err := r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
			if timeSec <= math.MaxInt64/1000 {
				rec.TimeMS = int64(timeSec)*1000 + int64(frac)
			}
		}
		if mask&0x80 != 0 {
			rec.Field44, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
		}
		var volFrac uint64
		if mask&0x100 != 0 {
			volFrac, err = r.ReadVarUint(8)
			if err != nil {
				return nil, err
			}
		}
		if mask&0x108 != 0 {
			rec.VolumeExt = volInt*100_000_000 + volFrac
			rec.HasVolume = true
		}
		// Forward-compatibility: skip any unknown mask bits >= 0x200 (0x10012266c).
		for bit := uint64(0x200); bit != 0 && bit <= mask; bit <<= 1 {
			if mask&bit != 0 {
				if _, err := r.ReadVarUint(8); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, rec)
		if !r.AlignNextByte() {
			break
		}
	}
	return out, nil
}

// EncodeTickStream0x32 encodes TickRecords into a Type 0x32 BitStream payload.
func EncodeTickStream0x32(ticks []TickRecord) ([]byte, error) {
	w := NewBitStreamWriter()
	for _, t := range ticks {
		if err := w.WriteVarUint(uint64(t.SymbolID), 4); err != nil {
			return nil, err
		}
		if err := w.WriteVarUint(t.TimeSec, 8); err != nil {
			return nil, err
		}
		if err := w.WriteVarUint(t.Mask, 8); err != nil {
			return nil, err
		}
		if t.Mask&0x01 != 0 {
			if err := w.WriteVarUint(t.BidRaw, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x02 != 0 {
			if err := w.WriteVarUint(t.AskRaw, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x04 != 0 {
			if err := w.WriteVarUint(t.LastRaw, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x08 != 0 {
			if err := w.WriteVarUint(t.VolumeExt/100_000_000, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x10 != 0 {
			if err := w.WriteVarUint(t.Field3C, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x20 != 0 {
			if err := w.WriteVarUint(uint64(t.BankOrFlags), 2); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x40 != 0 {
			var frac uint64
			base := int64(t.TimeSec) * 1000
			if t.TimeMS > base {
				frac = uint64(t.TimeMS - base)
			}
			if err := w.WriteVarUint(frac, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x80 != 0 {
			if err := w.WriteVarUint(t.Field44, 8); err != nil {
				return nil, err
			}
		}
		if t.Mask&0x100 != 0 {
			if err := w.WriteVarUint(t.VolumeExt%100_000_000, 8); err != nil {
				return nil, err
			}
		}
		w.AlignNextByte()
	}
	return w.Bytes(), nil
}

// QuoteSnapshotRecord represents one symbol quote decoded from a Type 0x33 BitStream frame.
type QuoteSnapshotRecord struct {
	SymbolID uint32
	Mask     uint64
	TimeSec  uint64
	HasBid   bool
	HasAsk   bool
	HasLast  bool
	BidRaw   uint64
	AskRaw   uint64
	LastRaw  uint64
}

// DecodeQuoteSnapshot0x33 decodes initial quote snapshot entries from Type 0x33.
// Verified live layout: BitStream(2,3) with leading symbol_id, mask, time_sec,
// followed by varuint fields in mask bit order (bit 0=bid, bit 1=ask, bit 2=last).
func DecodeQuoteSnapshot0x33(payload []byte) ([]QuoteSnapshotRecord, error) {
	r := NewBitStreamReader(payload)
	var out []QuoteSnapshotRecord
	for r.BitsRemaining() >= 6 {
		symID, err := r.ReadVarUint(4)
		if err != nil {
			return out, err
		}
		mask, err := r.ReadVarUint(8)
		if err != nil {
			return out, err
		}
		timeSec, err := r.ReadVarUint(8)
		if err != nil {
			return out, err
		}
		rec := QuoteSnapshotRecord{
			SymbolID: uint32(symID),
			Mask:     mask,
			TimeSec:  timeSec,
		}
		for bit := uint(0); bit < 64; bit++ {
			if (mask>>bit)&1 == 0 {
				continue
			}
			val, err := r.ReadVarUint(8)
			if err != nil {
				return out, err
			}
			switch bit {
			case 0:
				rec.BidRaw = val
				rec.HasBid = true
			case 1:
				rec.AskRaw = val
				rec.HasAsk = true
			case 2:
				rec.LastRaw = val
				rec.HasLast = true
			}
		}
		out = append(out, rec)
		if !r.AlignNextByte() {
			break
		}
	}
	return out, nil
}

// EncodeQuoteSnapshot0x33 encodes QuoteSnapshotRecords into a Type 0x33 BitStream payload.
func EncodeQuoteSnapshot0x33(records []QuoteSnapshotRecord) ([]byte, error) {
	w := NewBitStreamWriter()
	for _, rec := range records {
		mask := rec.Mask
		if mask == 0 {
			if rec.HasBid {
				mask |= 0x01
			}
			if rec.HasAsk {
				mask |= 0x02
			}
			if rec.HasLast {
				mask |= 0x04
			}
		}
		if err := w.WriteVarUint(uint64(rec.SymbolID), 4); err != nil {
			return nil, err
		}
		if err := w.WriteVarUint(mask, 8); err != nil {
			return nil, err
		}
		if err := w.WriteVarUint(rec.TimeSec, 8); err != nil {
			return nil, err
		}
		for bit := uint(0); bit < 64; bit++ {
			if (mask>>bit)&1 == 0 {
				continue
			}
			var val uint64
			switch bit {
			case 0:
				val = rec.BidRaw
			case 1:
				val = rec.AskRaw
			case 2:
				val = rec.LastRaw
			}
			if err := w.WriteVarUint(val, 8); err != nil {
				return nil, err
			}
		}
		w.AlignNextByte()
	}
	return w.Bytes(), nil
}
