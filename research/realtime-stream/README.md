# MT4 / MT5 实时长连接推送帧离线解析 POC

本目录提供与 [实时长连接与推送帧协议研究](../../docs/research/realtime-session-protocol.md) 配套的**纯离线、只读、零网络依赖**帧解析与编码原型，用于以合成向量回归验证静态反汇编推导出的 MT4 与 MT5 实时推送帧边界。

## 范围与安全边界

- 仅使用 Python 标准库，无任何网络套接字、无经纪商地址、无凭据、无交易/下单命令。
- 全部单元测试位于 `tests/` 目录，仅使用本地构造的合成帧与合成密钥。
- 不替代 `packages/mt4` 或 `packages/mt5` 的生产实现；不引入任何跨模块依赖。

## 文件说明

- `mt4_stream.py`：MT4 认证后连续流状态机（`StreamState`）、心跳 `0x02`、断开 `0x0d`、行情订阅 `0x96`、实时报价 `0x97`（14B/条）、持仓与余额变更推送 `0x9b`（272B/条，内嵌 224B `TradeRecord`）以及 `0x9a`/`0xab`/`0x9c` 帧边界解析。
- `mt5_stream.py`：MT5 9 字节帧头与 `RollingPayload` 分片多路复用器（`FrameDemuxer`）、零载荷心跳 `0x0A`、行情订阅 `0x69`、`Type 0x32` 实时报价 `BitStream`（`hdr_bits=2, max_val=3`）编解码与 `Type 0x37` Pumping 子类型路由。
- `tests/test_realtime_stream.py`：全合成协议帧单元测试。

## 运行测试

```sh
python3 -m unittest discover -s research/realtime-stream/tests -v
```
