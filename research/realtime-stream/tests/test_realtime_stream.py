"""Synthetic unit tests for offline MT4/MT5 realtime push stream codecs."""

from __future__ import annotations

from pathlib import Path
import struct
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import mt4_stream
import mt5_stream


def _fake_lzo_identity(compressed: bytes, expected_len: int) -> bytes:
    """Synthetic identity decompressor for offline framing tests."""
    if len(compressed) != expected_len:
        raise mt4_stream.ProtocolFrameError("synthetic compressed length mismatch")
    return compressed


def _build_synthetic_mt4_trade_224(
    *,
    ticket: int,
    symbol: str,
    digits: int,
    command: int,
    volume_hundredths: int,
    open_time: int,
    close_time: int,
    open_price: float,
    close_price: float,
    profit: float,
) -> bytes:
    buf = bytearray(mt4_stream.TRADE_RECORD_SIZE)
    struct.pack_into("<i", buf, 0x00, ticket)
    sym_bytes = symbol.encode("ascii")[:11]
    buf[0x08 : 0x08 + len(sym_bytes)] = sym_bytes
    struct.pack_into("<iii", buf, 0x14, digits, command, volume_hundredths)
    struct.pack_into("<I", buf, 0x20, open_time)
    struct.pack_into("<ddd", buf, 0x28, open_price, 0.0, 0.0)
    struct.pack_into("<I", buf, 0x40, close_time)
    struct.pack_into("<ddd", buf, 0x78, close_price, profit, 0.0)
    return bytes(buf)


def _build_synthetic_mt4_trade_update_272(
    *,
    header_id: int,
    action: int,
    balance: float,
    credit: float,
    trade_224: bytes,
) -> bytes:
    buf = bytearray(mt4_stream.TRADE_UPDATE_SIZE)
    struct.pack_into("<II", buf, 0x00, header_id, action)
    struct.pack_into("<dd", buf, 0x18, balance, credit)
    buf[0x30:0x110] = trade_224
    return bytes(buf)


class TestMT4RealtimeStream(unittest.TestCase):
    def test_subscribe_command_sorted_and_deduplicated(self) -> None:
        cmd = mt4_stream.build_subscribe_command([12, 3, 12, 7])
        self.assertEqual(cmd, struct.pack("<BHHHH", 0x96, 3, 3, 7, 12))

    def test_continuous_stream_ping_ticks_trade_update_and_disconnect(self) -> None:
        key = bytes(range(16))
        tx = mt4_stream.StreamState(key, counter=73, previous=0x5A)
        rx = mt4_stream.StreamState(key, counter=73, previous=0x5A)

        ticks = [
            mt4_stream.TickEvent(symbol_index=4, time=1_700_000_100, bid=1.08525, ask=1.08537),
            mt4_stream.TickEvent(symbol_index=9, time=1_700_000_101, bid=2350.15, ask=2350.45),
        ]
        trade_close = _build_synthetic_mt4_trade_224(
            ticket=100042,
            symbol="EURUSD",
            digits=5,
            command=0,
            volume_hundredths=25,
            open_time=1_700_000_000,
            close_time=1_700_000_102,
            open_price=1.08400,
            close_price=1.08525,
            profit=31.25,
        )
        upd_payload = _build_synthetic_mt4_trade_update_272(
            header_id=777,
            action=1,
            balance=10031.25,
            credit=50.0,
            trade_224=trade_close,
        )
        frame_9b = b"\x9b" + struct.pack("<II", len(upd_payload), len(upd_payload)) + upd_payload

        plain_stream = (
            mt4_stream.build_ping_command()
            + mt4_stream.encode_tick_batch(ticks)
            + frame_9b
            + mt4_stream.build_disconnect_command()
        )
        wire = tx.encode(plain_stream)
        reader = mt4_stream.PlainStreamReader(wire, rx)

        f1 = mt4_stream.read_next_push_frame(reader, _fake_lzo_identity)
        self.assertEqual(f1.kind, "keepalive")

        f2 = mt4_stream.read_next_push_frame(reader, _fake_lzo_identity)
        self.assertEqual(f2.kind, "ticks")
        self.assertEqual(len(f2.payload), 2)
        self.assertEqual(f2.payload[0].symbol_index, 4)
        self.assertAlmostEqual(f2.payload[0].bid, 1.08525, places=5)
        self.assertAlmostEqual(f2.payload[1].ask, 2350.45, places=2)

        f3 = mt4_stream.read_next_push_frame(reader, _fake_lzo_identity)
        self.assertEqual(f3.kind, "trade_updates")
        self.assertEqual(len(f3.payload), 1)
        upd = f3.payload[0]
        self.assertEqual(upd.action, 1)
        self.assertTrue(upd.updates_balance)
        self.assertAlmostEqual(upd.balance, 10031.25)
        self.assertAlmostEqual(upd.credit, 50.0)
        self.assertEqual(upd.trade.ticket, 100042)
        self.assertEqual(upd.trade.symbol, "EURUSD")

        f4 = mt4_stream.read_next_push_frame(reader, _fake_lzo_identity)
        self.assertEqual(f4.kind, "disconnect")
        self.assertEqual(reader.remaining, 0)
        self.assertEqual(tx.counter, rx.counter)
        self.assertEqual(tx.previous, rx.previous)

    def test_rejects_unknown_opcode_and_bad_272_boundary(self) -> None:
        key = bytes(range(16, 32))
        tx = mt4_stream.StreamState(key)
        rx = mt4_stream.StreamState(key)
        reader = mt4_stream.PlainStreamReader(tx.encode(b"\xff"), rx)
        with self.assertRaises(mt4_stream.ProtocolFrameError):
            mt4_stream.read_next_push_frame(reader, _fake_lzo_identity)

        with self.assertRaises(mt4_stream.ProtocolFrameError):
            mt4_stream.parse_trade_updates_272(b"\x00" * 271)


class TestMT5RealtimeStream(unittest.TestCase):
    def test_tick_bitstream_roundtrip_multi_tick_and_high_bit_skip(self) -> None:
        sample_ticks = [
            mt5_stream.MT5Tick(
                symbol_id=42,
                time_sec=1_700_000_200,
                time_ms=1_700_000_200_375,
                mask=0x01 | 0x02 | 0x40,
                bid_raw=108525,
                ask_raw=108537,
                last_raw=None,
                volume_ext=None,
                bank_or_flags=0xFFFF,
            ),
            mt5_stream.MT5Tick(
                symbol_id=305,
                time_sec=1_700_000_201,
                time_ms=1_700_000_201_000,
                mask=0x01 | 0x02 | 0x04 | 0x08 | 0x20 | 0x100,
                bid_raw=235015,
                ask_raw=235045,
                last_raw=235030,
                volume_ext=3 * 100_000_000 + 50_000_000,
                bank_or_flags=7,
            ),
        ]
        encoded = mt5_stream.encode_tick_stream_0x32(sample_ticks)
        decoded = mt5_stream.decode_tick_stream_0x32(encoded)
        self.assertEqual(decoded, sample_ticks)
        self.assertAlmostEqual(mt5_stream.scale_price(decoded[0].bid_raw, 5), 1.08525)
        self.assertAlmostEqual(mt5_stream.scale_price(decoded[1].ask_raw, 2), 2350.45)

        # Verify unknown higher mask bit (bit 9 = 0x200) is skipped cleanly.
        w = mt5_stream.BitStreamWriter()
        w.write_var_uint(7, 4)
        w.write_var_uint(1_700_000_500, 8)
        w.write_var_uint(0x01 | 0x200, 8)
        w.write_var_uint(12345, 8)  # bid
        w.write_var_uint(999999, 8)  # unknown bit 9 field
        w.align_next_byte()
        out = mt5_stream.decode_tick_stream_0x32(w.to_bytes())
        self.assertEqual(len(out), 1)
        self.assertEqual(out[0].symbol_id, 7)
        self.assertEqual(out[0].bid_raw, 12345)

    def test_subscribe_quotes_0x69_and_keepalive_0x0a(self) -> None:
        payload = mt5_stream.build_subscribe_quotes_payload([10, 20])
        self.assertEqual(len(payload), 13)
        self.assertEqual(payload, struct.pack("<BIII", 0x09, 2, 10, 20))

        ping = mt5_stream.build_keepalive_frame(1496)
        self.assertEqual(len(ping), 9)
        self.assertEqual(mt5_stream.HEADER_STRUCT.unpack(ping), (0x0A, 0, 1496, mt5_stream.FLAG_FINAL))

    def test_interleaved_frames_keep_rolling_state_in_sync(self) -> None:
        table = bytes((i * 37 + 11) & 0xFF for i in range(256))
        server_out = mt5_stream.RollingPayload(table)
        client_in = mt5_stream.RollingPayload(table)

        def pack(msg_type: int, seq: int, flags: int, plain: bytes) -> bytes:
            enc = server_out.encode(plain) if plain else b""
            return mt5_stream.HEADER_STRUCT.pack(msg_type, len(enc), seq, flags) + enc

        tick_plain = mt5_stream.encode_tick_stream_0x32(
            [
                mt5_stream.MT5Tick(
                    symbol_id=15,
                    time_sec=1_700_000_300,
                    time_ms=1_700_000_300_000,
                    mask=0x03,
                    bid_raw=150000,
                    ask_raw=150020,
                    last_raw=None,
                    volume_ext=None,
                    bank_or_flags=0xFFFF,
                )
            ]
        )
        pump_plain = struct.pack("<BI", 0x21, 1) + b"\xaa" * 32

        # Interleave a 2-fragment history reply (0x65 seq=4) with a 0x32 tick, a 0x0A keepalive, and a 0x37 pump.
        wire = (
            pack(mt5_stream.TYPE_HISTORY, 4, 0, b"HIST_PART_1_")
            + pack(mt5_stream.TYPE_TICK_STREAM, 2, mt5_stream.FLAG_FINAL, tick_plain)
            + mt5_stream.build_keepalive_frame(3)
            + pack(mt5_stream.TYPE_TRADE_PUMP, 1, mt5_stream.FLAG_FINAL, pump_plain)
            + pack(mt5_stream.TYPE_HISTORY, 4, mt5_stream.FLAG_FINAL, b"HIST_PART_2")
        )

        demux = mt5_stream.FrameDemuxer(client_in, lambda b: b)
        msgs = demux.feed_wire_bytes(wire)
        self.assertEqual([m.msg_type for m in msgs], [0x32, 0x0A, 0x37, 0x65])

        ticks = mt5_stream.decode_tick_stream_0x32(msgs[0].payload)
        self.assertEqual(len(ticks), 1)
        self.assertEqual(ticks[0].bid_raw, 150000)

        pump = mt5_stream.parse_pump_0x37(msgs[2].payload)
        self.assertEqual(pump.subtag, 0x21)
        self.assertEqual(pump.subtag_name, "deals_and_positions")
        self.assertEqual(pump.item_count, 1)

        self.assertEqual(msgs[3].payload, b"HIST_PART_1_HIST_PART_2")
        self.assertEqual(server_out.offset, client_in.offset)
        self.assertEqual(server_out.previous, client_in.previous)

    def test_rejects_nonzero_keepalive_and_truncated_bitstream(self) -> None:
        table = bytes(range(256))
        demux = mt5_stream.FrameDemuxer(mt5_stream.RollingPayload(table), lambda b: b)
        bad_ping = mt5_stream.HEADER_STRUCT.pack(0x0A, 1, 1, mt5_stream.FLAG_FINAL) + b"\x00"
        with self.assertRaises(mt5_stream.MT5StreamError):
            demux.feed_wire_bytes(bad_ping)

        with self.assertRaises(mt5_stream.MT5StreamError):
            mt5_stream.decode_tick_stream_0x32(b"\xff")


if __name__ == "__main__":
    unittest.main()
