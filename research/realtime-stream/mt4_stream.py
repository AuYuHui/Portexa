"""Offline read-only MT4 continuous-stream push frame parser and encoder (synthetic POC).

Models the verified static wire layouts observed in MetaTrader4Terminal build 1478
after authentication and initial account sync (0x1e):
  - 0x02: keepalive ping/pong (1 byte, bidirectional)
  - 0x0d: graceful disconnect (1 byte, bidirectional)
  - 0x96: client symbol quote subscription (1B + u16 count + u16[] indices)
  - 0x97: server real-time tick batch (1B + u8 count + count * 14B tick)
  - 0x9b: server real-time trade/balance update (1B + LZO block -> count * 272B)
  - 0x9a / 0xab / 0x9c: symbol config, group config, and chart rate push framing

No network I/O, no credentials, and no trading commands are implemented here.
"""

from __future__ import annotations

from dataclasses import dataclass
import math
import struct
from typing import Callable


TRADE_RECORD_SIZE = 224
TRADE_UPDATE_SIZE = 272  # 0x110 = 0x30 header + 224B TradeRecord
TICK_RECORD_SIZE = 14
SYMBOL_CONFIG_SIZE = 1936
GROUP_CONFIG_SIZE = 13712  # 0x3590
RATE_INFO_SIZE = 28
MAX_LZO_PAYLOAD = 16 * 1024 * 1024


class ProtocolFrameError(ValueError):
    """Raised when a stream frame violates verified structural bounds."""


class StreamState:
    """MT4 continuous outer stream cipher (plain-feedback byte rolling XOR)."""

    def __init__(self, key: bytes, counter: int = 0, previous: int = 0) -> None:
        if len(key) != 16:
            raise ValueError("MT4 stream key must be 16 bytes")
        self.key = bytes(key)
        self.counter = counter
        self.previous = previous & 0xFF

    def encode(self, data: bytes) -> bytes:
        out = bytearray(len(data))
        key = self.key
        cnt = self.counter
        prev = self.previous
        for i, p in enumerate(data):
            out[i] = p ^ ((key[cnt & 15] + prev) & 0xFF)
            prev = p
            cnt += 1
        self.counter = cnt
        self.previous = prev
        return bytes(out)

    def decode(self, data: bytes) -> bytes:
        out = bytearray(len(data))
        key = self.key
        cnt = self.counter
        prev = self.previous
        for i, c in enumerate(data):
            p = c ^ ((key[cnt & 15] + prev) & 0xFF)
            out[i] = p
            prev = p
            cnt += 1
        self.counter = cnt
        self.previous = prev
        return bytes(out)


@dataclass(frozen=True)
class TickEvent:
    symbol_index: int
    time: int
    bid: float
    ask: float


@dataclass(frozen=True)
class TradeRecordBrief:
    ticket: int
    symbol: str
    digits: int
    command: int
    volume_hundredths: int
    open_time: int
    close_time: int
    open_price: float
    close_price: float
    sl: float
    tp: float
    commission: float
    swap: float
    profit: float
    taxes: float


@dataclass(frozen=True)
class TradeUpdateEvent:
    header_id: int
    action: int  # 0=add, 1=delete/close, 2=modify
    balance: float
    credit: float
    updates_balance: bool
    trade: TradeRecordBrief


@dataclass(frozen=True)
class ParsedPushFrame:
    opcode: int
    kind: str
    payload: object


def build_ping_command() -> bytes:
    return b"\x02"


def build_disconnect_command() -> bytes:
    return b"\x0d"


def build_subscribe_command(symbol_indices: list[int]) -> bytes:
    """Build MT4 0x96 quote subscription command with sorted uint16 symbol indices."""
    if len(symbol_indices) > 0xFFFF:
        raise ValueError("too many symbol indices")
    unique_sorted = sorted(set(symbol_indices))
    for idx in unique_sorted:
        if not 0 <= idx <= 0xFFFF:
            raise ValueError(f"symbol index out of uint16 range: {idx}")
    buf = bytearray(struct.pack("<BH", 0x96, len(unique_sorted)))
    for idx in unique_sorted:
        buf.extend(struct.pack("<H", idx))
    return bytes(buf)


def encode_tick_batch(ticks: list[TickEvent]) -> bytes:
    """Encode synthetic 0x97 server tick push (plaintext stream layer)."""
    if len(ticks) > 255:
        raise ValueError("0x97 batch count fits in uint8")
    out = bytearray([0x97, len(ticks)])
    for t in ticks:
        out.extend(struct.pack("<HIff", t.symbol_index, t.time, t.bid, t.ask))
    return bytes(out)


def parse_trade_record_224(raw: bytes) -> TradeRecordBrief:
    if len(raw) != TRADE_RECORD_SIZE:
        raise ProtocolFrameError(f"expected {TRADE_RECORD_SIZE}-byte TradeRecord, got {len(raw)}")
    ticket = struct.unpack_from("<i", raw, 0x00)[0]
    symbol = raw[0x08:0x14].split(b"\x00", 1)[0].decode("ascii", errors="replace")
    digits, command, volume = struct.unpack_from("<iii", raw, 0x14)
    open_time = struct.unpack_from("<I", raw, 0x20)[0]
    open_price, sl, tp = struct.unpack_from("<ddd", raw, 0x28)
    close_time = struct.unpack_from("<I", raw, 0x40)[0]
    commission = struct.unpack_from("<d", raw, 0x60)[0]
    swap = struct.unpack_from("<d", raw, 0x70)[0]
    close_price, profit, taxes = struct.unpack_from("<ddd", raw, 0x78)
    for v in (open_price, sl, tp, close_price, commission, swap, profit, taxes):
        if not math.isfinite(v):
            raise ProtocolFrameError("non-finite float in TradeRecord")
    return TradeRecordBrief(
        ticket=ticket,
        symbol=symbol,
        digits=digits,
        command=command,
        volume_hundredths=volume,
        open_time=open_time,
        close_time=close_time,
        open_price=open_price,
        close_price=close_price,
        sl=sl,
        tp=tp,
        commission=commission,
        swap=swap,
        profit=profit,
        taxes=taxes,
    )


def parse_trade_updates_272(data: bytes) -> list[TradeUpdateEvent]:
    """Parse decompressed 0x9b payload containing N * 272-byte TradeUpdate items."""
    if len(data) % TRADE_UPDATE_SIZE != 0:
        raise ProtocolFrameError(f"0x9b payload length {len(data)} is not a multiple of {TRADE_UPDATE_SIZE}")
    events: list[TradeUpdateEvent] = []
    for off in range(0, len(data), TRADE_UPDATE_SIZE):
        row = data[off : off + TRADE_UPDATE_SIZE]
        header_id, action = struct.unpack_from("<II", row, 0x00)
        balance, credit = struct.unpack_from("<dd", row, 0x18)
        if not (math.isfinite(balance) and math.isfinite(credit)):
            raise ProtocolFrameError("non-finite balance or credit in 0x9b update")
        trade = parse_trade_record_224(row[0x30:0x110])
        # Static rule from 0x1000a1b4c..0x1000a1b74: action==1, cmd in {0,1,6,7}, close_time!=0.
        updates_balance = (
            action == 1
            and trade.command in (0, 1, 6, 7)
            and trade.close_time != 0
        )
        events.append(
            TradeUpdateEvent(
                header_id=header_id,
                action=action,
                balance=balance,
                credit=credit,
                updates_balance=updates_balance,
                trade=trade,
            )
        )
    return events


class PlainStreamReader:
    """In-memory reader over MT4 continuous decrypted stream."""

    def __init__(self, ciphertext: bytes, rx: StreamState) -> None:
        self._buf = memoryview(ciphertext)
        self._pos = 0
        self._rx = rx

    @property
    def remaining(self) -> int:
        return len(self._buf) - self._pos

    def read_exact(self, n: int) -> bytes:
        if n < 0 or self._pos + n > len(self._buf):
            raise ProtocolFrameError(f"truncated MT4 stream: need {n} bytes, have {self.remaining}")
        chunk = bytes(self._buf[self._pos : self._pos + n])
        self._pos += n
        return self._rx.decode(chunk)

    def read_lzo_block(self, decompress: Callable[[bytes, int], bytes], max_uncompressed: int) -> bytes:
        uncomp_len = struct.unpack("<I", self.read_exact(4))[0]
        if uncomp_len > max_uncompressed:
            raise ProtocolFrameError(f"LZO declared size {uncomp_len} exceeds limit {max_uncompressed}")
        if uncomp_len == 0:
            return b""
        comp_len = struct.unpack("<I", self.read_exact(4))[0]
        if comp_len == 0 or comp_len > max_uncompressed * 2:
            raise ProtocolFrameError(f"invalid LZO compressed size {comp_len}")
        comp = self.read_exact(comp_len)
        out = decompress(comp, uncomp_len)
        if len(out) != uncomp_len:
            raise ProtocolFrameError(f"LZO output size {len(out)} != declared {uncomp_len}")
        return out


def read_next_push_frame(
    reader: PlainStreamReader,
    decompress: Callable[[bytes, int], bytes],
) -> ParsedPushFrame:
    """Read and decode one MT4 server push frame from the continuous stream."""
    opcode = reader.read_exact(1)[0]
    if opcode == 0x02:
        return ParsedPushFrame(opcode=0x02, kind="keepalive", payload=None)
    if opcode == 0x0D:
        return ParsedPushFrame(opcode=0x0D, kind="disconnect", payload=None)
    if opcode == 0x97:
        count = reader.read_exact(1)[0]
        raw = reader.read_exact(count * TICK_RECORD_SIZE)
        ticks: list[TickEvent] = []
        for i in range(count):
            sym_idx, ts, bid, ask = struct.unpack_from("<HIff", raw, i * TICK_RECORD_SIZE)
            if not (math.isfinite(bid) and math.isfinite(ask)):
                raise ProtocolFrameError("non-finite bid/ask in 0x97 tick")
            ticks.append(TickEvent(symbol_index=sym_idx, time=ts, bid=bid, ask=ask))
        return ParsedPushFrame(opcode=0x97, kind="ticks", payload=ticks)
    if opcode == 0x9B:
        plain = reader.read_lzo_block(decompress, MAX_LZO_PAYLOAD)
        return ParsedPushFrame(opcode=0x9B, kind="trade_updates", payload=parse_trade_updates_272(plain))
    if opcode == 0x9A:
        plain = reader.read_lzo_block(decompress, MAX_LZO_PAYLOAD)
        if len(plain) % SYMBOL_CONFIG_SIZE != 0:
            raise ProtocolFrameError("0x9a symbol update boundary mismatch")
        return ParsedPushFrame(opcode=0x9A, kind="symbols_update", payload=len(plain) // SYMBOL_CONFIG_SIZE)
    if opcode == 0xAB:
        plain = reader.read_lzo_block(decompress, MAX_LZO_PAYLOAD)
        if len(plain) % GROUP_CONFIG_SIZE != 0:
            raise ProtocolFrameError("0xab group update boundary mismatch")
        return ParsedPushFrame(opcode=0xAB, kind="group_update", payload=len(plain) // GROUP_CONFIG_SIZE)
    if opcode == 0x9C:
        hdr = reader.read_exact(24)
        count = struct.unpack_from("<I", hdr, 0x14)[0]
        if count == 0 or count >= 0x10000:
            raise ProtocolFrameError(f"0x9c rate count out of bounds: {count}")
        reader.read_exact(count * RATE_INFO_SIZE)
        return ParsedPushFrame(opcode=0x9C, kind="rates_update", payload=count)
    raise ProtocolFrameError(f"unsupported or unknown MT4 push opcode: 0x{opcode:02x}")
