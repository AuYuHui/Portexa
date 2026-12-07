"""Offline read-only MT5 post-sync frame demuxer and Type 0x32 BitStream codec (synthetic POC).

Models the verified static wire layouts observed in MetaTrader5Terminal build 6300
after extended handshake and initial synchronization (Type 0x0C):
  - 9-byte plain frame header: Type(u8), Length(u32 LE), Sequence(u16 LE), Flags(u16 LE)
  - RollingPayload state MUST decode every post-auth frame regardless of Type/Sequence
  - Type 0x0A: zero-length bidirectional keepalive (C->S every 10s, S->C every 20s)
  - Type 0x69: symbol quote subscription (0x09 + u32 count + u32[] symbol_ids)
  - Type 0x32: real-time tick stream (BitStream varbits, hdr_bits=2, max_val=3)
  - Type 0x37: pumping notification stream (1B subtag: 0x13 user, 0x1F orders, 0x21 deals+positions, ...)

No network I/O, no credentials, and no trading commands are implemented here.
"""

from __future__ import annotations

from dataclasses import dataclass
import struct
from typing import Callable


HEADER_STRUCT = struct.Struct("<BIHH")
FLAG_COMPRESSED = 0x0001
FLAG_FINAL = 0x0002
MAX_FRAME_SIZE = 16 * 1024 * 1024

TYPE_KEEPALIVE = 0x0A
TYPE_INITIAL_SYNC = 0x0C
TYPE_TICK_STREAM = 0x32
TYPE_QUOTE_SNAPSHOT = 0x33
TYPE_ORDER_BOOK = 0x34
TYPE_NEWS_PUMP = 0x35
TYPE_MAIL_PUMP = 0x36
TYPE_TRADE_PUMP = 0x37
TYPE_CHART_UPDATE = 0x38
TYPE_HISTORY = 0x65
TYPE_BARS_HISTORY = 0x66
TYPE_SUBSCRIBE_QUOTES = 0x69
TYPE_SUBSCRIBE_BOOK = 0x6A

PUMP_SUBTAGS = {
    0x07: "symbol_configs",
    0x08: "symbol_group_configs",
    0x09: "group_configs",
    0x11: "ticker_configs",
    0x13: "users",
    0x1F: "orders",
    0x20: "order_history",
    0x21: "deals_and_positions",
    0x23: "requests",
    0x28: "spread_configs",
    0x78: "extended_notify",
    0x79: "payments",
    0x80: "payment_accounts",
    0x87: "leverage_configs",
    0x96: "credentials",
    0x9B: "extended_9b",
}

POW10 = tuple(10.0**i for i in range(12))


class MT5StreamError(ValueError):
    """Raised when an MT5 post-sync wire frame or bitstream payload is invalid."""


class RollingPayload:
    """MT5 post-auth per-direction rolling payload transform (matches packages/mt5)."""

    def __init__(self, table: bytes) -> None:
        if len(table) != 256:
            raise ValueError("expected a 256-byte rolling table")
        self._table = bytes(table)
        self.offset = 0
        self.previous = 0

    def encode(self, data: bytes) -> bytes:
        out = bytearray(len(data))
        prev = self.previous
        tbl = self._table
        off = self.offset
        for i, val in enumerate(data):
            out[i] = val ^ ((tbl[(off + i) & 0xFF] + prev) & 0xFF)
            prev = val
        self.offset = (off + len(data)) & 0xFF
        self.previous = prev
        return bytes(out)

    def decode(self, data: bytes, compressed: bool = False) -> bytes:
        size = len(data)
        if size == 0:
            return b""
        res = bytearray(data)
        tbl = self._table
        off = self.offset
        prev = self.previous
        split = (size + 1) // 2 if compressed and size >= 2 else size
        backward = 0
        for i in range(size - 1, split - 1, -1):
            backward = ((backward ^ data[i]) - tbl[(off + i) & 0xFF]) & 0xFF
            res[i - 1] = backward
        for i in range(split):
            prev = ((tbl[(off + i) & 0xFF] + prev) & 0xFF) ^ data[i]
            res[i] = prev
        if split < size:
            res[-1] = 0
            if prev == backward:
                prev = 0
            else:
                for i in range(split, size):
                    k = tbl[(off + i) & 0xFF]
                    prev_b = backward
                    backward = res[i]
                    prev = ((k + prev_b) & 0xFF) ^ ((k + prev) & 0xFF) ^ backward
                    res[i] = prev
        self.offset = (off + size) & 0xFF
        self.previous = prev
        return bytes(res)


class BitStreamReader:
    """LSB-first bit reader matching MT5 build 6300 (0x10012227c / 0x1001225d4)."""

    def __init__(self, data: bytes, hdr_bits: int = 2, max_val: int = 3) -> None:
        self._data = data
        self._bit_len = len(data) * 8
        self._bit_pos = 0
        self._hdr_bits = hdr_bits
        self._max_val = max_val

    @property
    def bits_remaining(self) -> int:
        return self._bit_len - self._bit_pos

    def read_bits(self, count: int) -> int:
        if count == 0:
            return 0
        if self._bit_pos + count > self._bit_len:
            raise MT5StreamError("bitstream truncated")
        value = 0
        for out_bit in range(count):
            byte_idx = self._bit_pos >> 3
            bit_idx = self._bit_pos & 7
            bit = (self._data[byte_idx] >> bit_idx) & 1
            value |= bit << out_bit
            self._bit_pos += 1
        return value

    def read_var_uint(self, max_bytes: int) -> int:
        pairs = 0
        while True:
            part = self.read_bits(self._hdr_bits)
            pairs += part
            if part != self._max_val:
                break
        bit_width = (pairs << 1) & 0xFE
        if bit_width > max_bytes * 8:
            raise MT5StreamError(f"varint bit width {bit_width} exceeds {max_bytes * 8}")
        return self.read_bits(bit_width)

    def align_next_byte(self) -> bool:
        # Matches 0x100122244(bs, 1): pos = (pos & ~7) + 8
        next_pos = (self._bit_pos & ~7) + 8
        if next_pos > self._bit_len:
            return False
        self._bit_pos = next_pos
        return True


class BitStreamWriter:
    """Synthetic encoder counterpart for MT5 Type 0x32 BitStream unit tests."""

    def __init__(self, hdr_bits: int = 2, max_val: int = 3) -> None:
        self._buf = bytearray()
        self._bit_pos = 0
        self._hdr_bits = hdr_bits
        self._max_val = max_val

    def write_bits(self, value: int, count: int) -> None:
        for i in range(count):
            byte_idx = self._bit_pos >> 3
            bit_idx = self._bit_pos & 7
            if byte_idx >= len(self._buf):
                self._buf.append(0)
            if (value >> i) & 1:
                self._buf[byte_idx] |= 1 << bit_idx
            self._bit_pos += 1

    def write_var_uint(self, value: int, max_bytes: int) -> None:
        if value < 0:
            raise ValueError("unsigned value required")
        bits_needed = value.bit_length()
        pairs = (bits_needed + 1) // 2
        if pairs * 2 > max_bytes * 8:
            raise ValueError(f"value {value} exceeds {max_bytes} bytes")
        rem = pairs
        while rem >= self._max_val:
            self.write_bits(self._max_val, self._hdr_bits)
            rem -= self._max_val
        self.write_bits(rem, self._hdr_bits)
        self.write_bits(value, pairs * 2)

    def align_next_byte(self) -> None:
        next_pos = (self._bit_pos & ~7) + 8
        while self._bit_pos < next_pos:
            self.write_bits(0, 1)

    def to_bytes(self) -> bytes:
        return bytes(self._buf)


@dataclass(frozen=True)
class MT5Tick:
    symbol_id: int
    time_sec: int
    time_ms: int
    mask: int
    bid_raw: int | None
    ask_raw: int | None
    last_raw: int | None
    volume_ext: int | None
    bank_or_flags: int


def scale_price(raw: int, digits: int) -> float:
    """Matches 0x10015e768: double(int64(raw)) / pow10[min(digits, 11)]."""
    idx = digits if 0 <= digits < len(POW10) else len(POW10) - 1
    return float(raw) / POW10[idx]


def decode_tick_stream_0x32(payload: bytes) -> list[MT5Tick]:
    """Decode all bit-packed ticks from a Type 0x32 payload (0x100338288)."""
    reader = BitStreamReader(payload, hdr_bits=2, max_val=3)
    ticks: list[MT5Tick] = []
    while reader.bits_remaining >= 6:
        sym_id = reader.read_var_uint(4)
        time_sec = reader.read_var_uint(8)
        mask = reader.read_var_uint(8)
        bid_raw = reader.read_var_uint(8) if (mask & 0x01) else None
        ask_raw = reader.read_var_uint(8) if (mask & 0x02) else None
        last_raw = reader.read_var_uint(8) if (mask & 0x04) else None
        vol_int = reader.read_var_uint(8) if (mask & 0x08) else 0
        if mask & 0x10:
            reader.read_var_uint(8)  # field_3c
        bank = reader.read_var_uint(2) if (mask & 0x20) else 0xFFFF
        if mask & 0x40:
            time_ms = time_sec * 1000 + reader.read_var_uint(8)
        else:
            time_ms = time_sec * 1000
        if mask & 0x80:
            reader.read_var_uint(8)  # field_44
        vol_frac = reader.read_var_uint(8) if (mask & 0x100) else 0
        vol_ext = vol_int * 100_000_000 + vol_frac if (mask & 0x108) else None
        # Skip higher unknown mask bits (0x10012266c starting at bit 9 = 0x200).
        bit = 0x200
        while bit <= mask:
            if mask & bit:
                reader.read_var_uint(8)
            bit <<= 1
        ticks.append(
            MT5Tick(
                symbol_id=sym_id,
                time_sec=time_sec,
                time_ms=time_ms,
                mask=mask,
                bid_raw=bid_raw,
                ask_raw=ask_raw,
                last_raw=last_raw,
                volume_ext=vol_ext,
                bank_or_flags=bank,
            )
        )
        if not reader.align_next_byte():
            break
    return ticks


def encode_tick_stream_0x32(ticks: list[MT5Tick]) -> bytes:
    """Encode synthetic MT5 Type 0x32 ticks for round-trip unit tests."""
    w = BitStreamWriter(hdr_bits=2, max_val=3)
    for t in ticks:
        w.write_var_uint(t.symbol_id, 4)
        w.write_var_uint(t.time_sec, 8)
        w.write_var_uint(t.mask, 8)
        if t.mask & 0x01:
            w.write_var_uint(t.bid_raw or 0, 8)
        if t.mask & 0x02:
            w.write_var_uint(t.ask_raw or 0, 8)
        if t.mask & 0x04:
            w.write_var_uint(t.last_raw or 0, 8)
        if t.mask & 0x08:
            w.write_var_uint((t.volume_ext or 0) // 100_000_000, 8)
        if t.mask & 0x20:
            w.write_var_uint(t.bank_or_flags, 2)
        if t.mask & 0x40:
            w.write_var_uint(t.time_ms - t.time_sec * 1000, 8)
        if t.mask & 0x100:
            w.write_var_uint((t.volume_ext or 0) % 100_000_000, 8)
        w.align_next_byte()
    return w.to_bytes()


def build_keepalive_frame(sequence: int) -> bytes:
    """Build MT5 Type 0x0A zero-length keepalive frame."""
    return HEADER_STRUCT.pack(TYPE_KEEPALIVE, 0, sequence & 0xFFFF, FLAG_FINAL)


def build_subscribe_quotes_payload(symbol_ids: list[int]) -> bytes:
    """Build MT5 Type 0x69 quote subscription plaintext payload (0x100336e4c)."""
    out = bytearray(struct.pack("<BI", 0x09, len(symbol_ids)))
    for sid in symbol_ids:
        out.extend(struct.pack("<I", sid))
    return bytes(out)


@dataclass(frozen=True)
class PumpNotification:
    subtag: int
    subtag_name: str
    item_count: int | None
    body: bytes


def parse_pump_0x37(payload: bytes) -> PumpNotification:
    """Parse MT5 Type 0x37 pumping notification header and subtag."""
    if not payload:
        raise MT5StreamError("empty 0x37 pumping payload")
    subtag = payload[0]
    name = PUMP_SUBTAGS.get(subtag, f"unknown_0x{subtag:02x}")
    count = None
    if subtag in (0x1F, 0x21) and len(payload) >= 5:
        count = struct.unpack_from("<I", payload, 1)[0]
    return PumpNotification(subtag=subtag, subtag_name=name, item_count=count, body=payload[1:])


@dataclass(frozen=True)
class ReassembledMessage:
    msg_type: int
    sequence: int
    payload: bytes


class FrameDemuxer:
    """Demuxes encrypted MT5 wire frames while keeping InState strictly synchronized."""

    def __init__(self, in_state: RollingPayload, decompress: Callable[[bytes], bytes]) -> None:
        self._in = in_state
        self._decompress = decompress
        self._pending: dict[tuple[int, int], bytearray] = {}

    def feed_wire_bytes(self, wire: bytes) -> list[ReassembledMessage]:
        pos = 0
        completed: list[ReassembledMessage] = []
        while pos < len(wire):
            if pos + HEADER_STRUCT.size > len(wire):
                raise MT5StreamError("truncated MT5 9-byte header")
            msg_type, length, seq, flags = HEADER_STRUCT.unpack_from(wire, pos)
            pos += HEADER_STRUCT.size
            if length > MAX_FRAME_SIZE or pos + length > len(wire):
                raise MT5StreamError(f"invalid or truncated MT5 frame length={length}")
            raw = wire[pos : pos + length]
            pos += length
            compressed = bool(flags & FLAG_COMPRESSED)
            plain = self._in.decode(raw, compressed=compressed)
            if msg_type == TYPE_KEEPALIVE:
                if length != 0:
                    raise MT5StreamError("0x0A keepalive must have zero payload")
                completed.append(ReassembledMessage(msg_type=TYPE_KEEPALIVE, sequence=seq, payload=b""))
                continue
            if compressed:
                plain = self._decompress(plain)
            key = (msg_type, seq)
            if flags & FLAG_FINAL:
                if key in self._pending:
                    buf = self._pending.pop(key)
                    buf.extend(plain)
                    completed.append(ReassembledMessage(msg_type=msg_type, sequence=seq, payload=bytes(buf)))
                else:
                    completed.append(ReassembledMessage(msg_type=msg_type, sequence=seq, payload=plain))
            else:
                self._pending.setdefault(key, bytearray()).extend(plain)
        return completed
