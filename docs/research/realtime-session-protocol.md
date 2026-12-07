# MT4 / MT5 原生只读长连接与推送帧实时采集技术规范

编写日期：2026-12-07。本文为 Portexa 第三阶段“MT4 / MT5 原生只读长连接与推送帧实时采集”的技术规范与实证总结，严格遵循仓库工程约定与脱敏红线：静态与历史结论来自固定哈希官方二进制反汇编与离线脱敏统计；实网只读结论来自获批后执行的受控只读探针（MT4 Phase A1 三独立源四轮实测、MT5 Phase A2 双独立源实测）之脱敏协议统计，**不包含任何真实账户登录号、密码、接入点 IP、服务器名、经纪商专有明细或真实业务报文**。

## 一、证据来源、分级标准与安全红线

### 1.1 证据分级

本文所有协议细节均显式标注证据级别，严禁将推断写成实网实证：

- **[静态已证实]**：直接来自以下固定哈希官方可执行文件的未重定位虚拟地址反汇编，未读取任何用户应用数据或运行时进程内存：
  - MT4 参考二进制：`MetaTrader4Terminal` 4.0.1478 / build 5048（arm64），SHA-256 `8a8e4693f10e13f450fb69999af110f006b26d3d4a142962e83ffbab5b7feb7a`（见 [MT4 移动客户端静态分析](mt4-mobile-auth-static.md)）。
  - MT5 参考二进制：`MetaTrader5Terminal` build 6300（arm64），SHA-256 `02b9f6103789bc652eb179264e99d8697b2a33d97ed6f06dabef3e83fc28a161`（见 [MT5 原生握手研究](mt5-native-handshake.md)）。
- **[历史样本已证实]**：来自本仓库历史阶段记录或本地忽略目录中已有官方客户端抓包的**纯协议帧头脱敏统计**（消息类型、长度分布、序列号规律、帧间相对时间），重用历史证据时均注明来源，不冒充本次线上实测。
- **[合成离线已验证]**：通过本仓库 `research/realtime-stream/` 纯离线编码/解码单元测试及 `packages/mt4`/`packages/mt5` 合成回环 TCP 测试验证的帧边界与位流算法，仅使用本地合成数据。
- **[实网只读已证实]**：来自 2026-12-07 获批后执行的受控只读探针实测脱敏结论：
  - MT4 Phase A1：3 个独立只读账户、4 轮 65~80s 实网验证（覆盖 `server_build=1470` 与 `1492`，含 1 个活跃持仓样本捕获 `0x9b` 实盘开/平仓推送）；
  - MT5 Phase A2：2 个独立只读账户（均 `server_build=6230`，分别持续 85.0s 与 70.0s，含活跃持仓与同连接 `0x65` 历史共存验证）。
- **[待实网只读验证]**：尚未实网触发的低频分支或超长周期行为（如周末跨日维护、罕见扩展 opcode）。

### 1.2 只读与纯净工程红线

1. **严格只读边界**：MT4/MT5 长连接只允许发送已审计的只读查询、保活与行情订阅命令；**严禁构造或发送任何交易下单、改单、平仓、改密或资金操作命令**。
2. **协议包纯净性**：`packages/mt4` 与 `packages/mt5` 生产代码不得依赖主工程、业务模型、SQLite 存储、日志库或 CLI；必须在 `GOWORK=off` 下独立编译测试。
3. **无敏感持久化**：长连接内存状态（流密钥、滚动表、设备标识）仅驻留内存，错误与诊断事件严禁携带明文凭据、IP、账户余额或原始载荷。

---

## 二、核心决策结论摘要

| 维度 | MT4 原生移动协议（build 1478） | MT5 原生协议（build 6300） |
| --- | --- | --- |
| **认证后能否维持长连接** | **可以**[静态已证实][实网只读已证实]：单连接 `flags=2` 完成 `0x1e` 后切入推送态，3 独立源 65~80s 零断连 | **可以**[静态已证实][实网只读已证实]：完成 `0x0C` 初始同步后持续收发，双源 70~85s 零断连 |
| **加密流状态持续方式** | `Tx`/`Rx` 各自维护连续明文反馈流 `StreamState`（密钥 `Kc`），**跨所有命令/推送永不重置**[静态已证实][实网只读已证实] | `OutState`/`InState` 各自维护 256B `RollingPayload`；**所有入站帧无论 Type 必经 `InState.Decode`**[静态已证实][实网只读已证实] |
| **心跳/保活机制** | 双向 1B **`0x02`**；客户端 20s 发、服务端实测 3~8s 主动发，累计 **40s** 无入站判死；发 **`0x0d`** 服务端 180~310ms 回显但不发 FIN[静态已证实][实网只读已证实] | 双向 9B 零载荷 **`Type 0x0A`**（`Length=0, Flags=0x02`）；客户端 **10s** 发，服务端实测精确 **20.0s** 发，读写 **60s** 判死[静态已证实][实网只读已证实] |
| **同连接能否重发全量刷新** | **严禁重发 `0x1e`**[静态已证实]：无帧头与 Sequence，进入推送态后与异步推送字节必然发生不可逆流帧失步 | 官方未在同连接重复发 `0x0C`；因具备 `(Type, Sequence)` 显式帧头，已证实可同连接复用 **`0x65`** 历史查询且不打断 `0x32`[静态已证实][实网只读已证实] |
| **实时报价推送通道** | **同一条已认证主连接**[实网只读已证实]：按 `0x08` `+0x74` 索引发 **`0x96`**，收 **`0x97`**（14B/条，含 `time==0` 定点日高低价） | **同一条已认证主连接**[实网只读已证实]：按 `0x07` `+1444` `symbol_id` 发 **`0x69`**（回执 `seq=1`），收 **`0x33`** 与 **`0x32`**（BitStream 增量合并） |
| **持仓/订单/余额实时推送** | **同一条主连接**[实网只读已证实]：实盘捕获 **`0x9b`**（LZO 压缩 `N * 272B`，含 `action`、`balance`/`credit` 及 224B `TradeRecord`） | **同一条主连接**[实网只读已证实]：实盘捕获 **`0x37`** Pumping（`0x13` 3217B、`0x1F`/`0x20` 793B、`0x21` 恒定 1765B） |
| **本地重算浮盈可行性** | **已证实误差 `0.000000`**[静态+实网只读已证实]：基于 `ConSymbol+0x654 profit_mode`（`+0x678` 为 `spread`）、品种货币换算规则及 `ConGroupSec.spread_diff` 修正 | **已证实误差 `0.000000`**[实网只读已证实]：基于 `0x24` 原生 `rateProfit@240`、`contractSize@360` 及自动订阅交叉盘汇率刷新 |
| **第三阶段推荐落地策略** | **单连接推送（`0x96`+`0x97`+`0x9b`+`0x02`）为主 + 周期短连对账兜底**；未就绪或异常立即无感切回 `TableCache` 短连接对冲 | **优先落地长连接**：显式 9B 帧头天然抗失步，`0x69`+`0x32`+`0x37`+`0x0A` 闭环最清晰；异常时无感切回 `MarketCache` 短连接对冲 |

---

## 三、MT4 原生只读长连接与推送帧协议

### 3.1 现有实现审计与连续流状态

当前 `packages/mt4/client.go` 与 `packages/mt4/internal/protocol/session.go` 为一次性短连接快照模型：每次 `Fetch` 完成 `C28 -> S首响应 -> 0x18认证 -> 0x10配置 -> 0x08品种 -> 0x0a分组 -> 0x21可选表 -> (可选0x22历史) -> 0x1e账户` 后立即关闭 TCP 套接字。

**[静态已证实]** 根据 `MetaTrader4Terminal` 网络主循环 `0x100038904`：
1. 登录 `0x100038654`、初始化 `0x100038e58`（`0x10/0x08/0x0a/0x21/0x22`）及账户同步 `0x100038f18`（`0x1e`）成功后，连接状态设为 4（`0x10003becc(conn, 4)`），随即直接进入**长连接事件循环 `0x100038f7c`**。
2. **连续流状态规则**：进入长连接后，读写继续使用连接对象 `+0x25` 的 16 字节挑战派生密钥 `Kc` 与独立的 `Rx`（`+0x48 prevPlain`, `+0x4c counter`）、`Tx`（`+0x50 prevPlain`, `+0x54 counter`）：
   - 解码（`0x100037378`）：`P[i] = C[i] ^ ((Kc[counter & 15] + prevPlain) & 0xFF)`，`prevPlain = P[i]`，`counter++`；
   - 编码（`0x1000373ec`）：`C[i] = P[i] ^ ((Kc[counter & 15] + prevPlain) & 0xFF)`，`prevPlain = P[i]`，`counter++`。
   - **关键不变量**：`Rx` 与 `Tx` 的 `counter` 和 `prevPlain` 在整个 TCP 生命周期内单调延续、**永不重置**。任何 1 字节的遗漏读取、多读或未按真实布局消费，都将导致该连接后续全部解密永久乱码。

### 3.2 心跳（Ping/Pong）与断连机制

**[静态已证实]** 事件循环 `0x100038f7c` 与断开函数 `0x10003bf38` 精确定义了保活与断开协议：

1. **心跳命令 `0x02`**：
   - 客户端出站：经 `StreamWrite(0x1000373ec)` 发送 **1 字节明文 `0x02`**（无包体）。
   - 服务端入站：经 `StreamRead(0x100037378)` 读到 **1 字节明文 `0x02`**（无包体），分发器 `0x1000399a8` 直接返回 `1`（继续循环）。
2. **双 20 秒计时器状态机**（`0x100038fb8..0x1000391e4`）：
   - `txDeadline`（初始 `now + 20.0s`）：每次到期即发送 1B `0x02` 并重置为 `now + 20.0s`。
   - `rxDeadline`（初始 `now + 20.0s`）配合标志位 `pingPending`（初始 `0`）：
     - 只要从 socket 读到任意 1B 有效推送 opcode 并完成处理，立即重置 `rxDeadline = now + 20.0s` 且 `pingPending = 0`。
     - 若 socket 无可读数据且 `rxDeadline` 到期：
       - 当 `pingPending == 0`：立即补发 1B `0x02`，置 `pingPending = 1`，重置 `rxDeadline = now + 20.0s`（再给 20s 宽限期）。
       - 当 `pingPending == 1`（连续 **40 秒**未收到服务端任何字节）：跳出循环触发断线重连。
3. **优雅断开 `0x0d`**：
   - 客户端主动退出时，`0x10003bf38` 使用当前 `Tx` 状态编码 1B **`0x0d`** 发送后短暂休眠并关闭 socket。
   - 服务端主动终止会话时，会下发 1B **`0x0d`**，分发器 `0x1000399a8` 返回 `0` 立即退出循环。

**[实网只读已证实]**（MT4 Phase A1 三独立源四轮实测，`server_build=1470/1492`）：
- **保活稳定性**：65~80s 全程零断连、`Rx` 连续解密计数单调增长至 19,269+ 零失步；客户端每 20s 发送 1B `0x02`，服务端以 **3~8s**（随经纪商配置）周期主动下发 1B `0x02`。
- **`0x0d` 优雅关闭行为（重要修正）**：客户端发送 1B `0x0d` 后，服务端排空在途 `0x97` 并在 **180~310ms** 内回发 1B `0x0d`，但**回显后不主动发送 TCP FIN**。因此 `Session.Close()` 发送 `0x0d` 后等待回显或短超时（默认 `400ms`）即须主动关闭 socket，不可无限等待 EOF。
- **[待实网只读验证]**：单条长连接跨交易日/周末维护时的最大存活时长。

### 3.3 同连接能否反复发送 `AccountRequest(0x1e)` 刷新持仓与余额？

**[静态已证实]** 全面检索反汇编中 `0x10003d7e8`（`0x1e` 构造与读取函数）的全部调用点，**全程序仅两处调用**：主连接初始化 `0x100038f3c` 与可选第二连接初始化 `0x100039f3c`。官方客户端进入 `0x100038f7c` 后**从不重发 `0x1e`**。

**架构级风险结论（强烈不建议在推送态重发 `0x1e`）**：
1. MT4 连续流协议**没有任何统一帧头、长度前缀或请求-响应 `Sequence` 编号**。客户端命令（如 `0x1e`）的同步回包以单字节 `status`（`0x00`）开头，而服务端推送帧以单字节 `opcode`（`0x02/0x97/0x9b/...`）开头，二者共用同一条无分帧字节流。
2. 一旦完成首次 `0x1e`，服务端即可随时异步推送 `0x02` 心跳、`0x9b` 持仓变更或 `0x9a/0xab` 配置变更（即使客户端未发 `0x96` 订阅报价，也不能保证无后台推送）。若客户端此时强行重发 `0x1e` 并调用 `ReadAccount` 读取首字节，一旦中途插队到达任意推送帧，首字节被误读为 `status` 或压栈错位，立刻引发**不可逆的流帧失步**。
3. 历史研究（[MT4 移动客户端静态分析](mt4-mobile-auth-static.md) §7.4）已确认：短连接高频轮询的正确加速方向是**携带真实 16B MD5 摘要请求 `0x08`/`0x0a`（服务端返回 `status=1` 零包体复用本地缓存，由第二阶段 `TableCache` 覆盖）**；而长连接实时刷新的正确协议路径是**事件流推送（`0x96` + `0x97` + `0x9b`）**，而非在同连接上轮询重发 `0x1e`。
4. **[待实网只读验证]** 仅作协议边界摸底（不作生产推荐）：可在受控探针中测试“初始化阶段跳过 `0x08/0x0a/0x21` 直接发 `0x10 -> 0x1e`”是否被服务端接受，以评估短连接极端轻量兜底的可行性。

### 3.4 MT4 实时订阅命令与服务端推送帧完整布局

**[静态已证实]** 在单连接主循环 `0x100038f7c` 中，客户端通过 `0x1000397f4 → 0x10003debc` 发送订阅命令，通过 `0x1000399a8` 分发全部服务端主动推送帧（官方双连接 `mode=1` 在此循环中并非必需；此前 [MT4 只读验收](mt4-readonly-acceptance.md) 已证实单连接 `flags=2` 可独立完成三家平台同步）。

#### 1) 客户端行情订阅命令 `0x96`（`0x10003debc`）

| 偏移 | 长度 | 类型 | 含义 |
| ---: | ---: | --- | --- |
| `0` | 1 | `uint8` | 命令字节 `0x96`（经 `StreamWrite` 连续流发送，**无独立 status 回包**） |
| `1` | 2 | `uint16 LE` | 订阅品种数量 `count`（升序去重后的数组长度） |
| `3` | `2 * count` | `uint16 LE[]` | 待订阅的品种索引数组 `symbol_index[0..count-1]` |

> **[实网只读已证实 / 重要修正]**：`0x96` / `0x97` 的 `symbol_index` 为 `0x08` 1936B `ConSymbol` 记录偏移 **`+0x74`** 处的 `uint32 LE`（`ConSymbol.count`，截断为 `uint16`），**绝非**数组下标，也非 `+0x78`（`count_original`；对照实验反证用数组下标会收到错误品种报价，改用 `+0x74` 后 3 台独立服务器 9/9 品种 100% 命中）。同时 `0x96` 具有**替换语义**：完成 `0x1e` 后至 `0x96` 到达前的首个 RTT 内服务端可能先推默认品种 `0x97`，生产 `Session` 须静默消费并忽略未订阅索引的早期在途 `0x97` 帧。

#### 2) 服务端推送帧全集（`0x1000399a8` 完整分发 switch 表）

| Opcode | Handler 地址 | 证据级别 | 线格式（均在 `Rx` 连续流解码后） | 语义与处理策略 |
| --- | --- | --- | --- | --- |
| `0x02` | `0x100039a54` | [静态+实网已证实] | 无后续字节（共 1B） | 服务端心跳/Pong（实测 3~8s 周期）；刷新活跃读时间 |
| `0x0D` | `0x100039a74` | [静态+实网已证实] | 无后续字节（共 1B） | 服务端关闭回显或主动断开（回显后不发 FIN，须主动关 socket） |
| **`0x97`** | `0x10003e034` | [静态+实网已证实] | `count(u8)` + `count * 14B`（无 LZO，实测 1~6 条/帧） | **实时报价 Tick 批量推送**（须区分 `time==0` 定点日高低价，详见下表） |
| **`0x9B`** | `0x10003e558` | [静态+实网已证实] | `LZO块`（上限 16 MiB），解压长度必为 `272` 整数倍 | **持仓/订单/余额实时变更推送**（实盘捕获 5 帧全 272B，含开仓/平仓） |
| `0x9A` | `0x10003e16c` | [静态已证实] | `LZO块`（上限 16 MiB），解压长度必为 `1936` 整数倍 | 品种配置动态更新；更新内存品种表并重算保证金 |
| `0xAB` | `0x10003e2d0` | [静态已证实] | `LZO块`（上限 16 MiB），解压长度必为 `13712 (0x3590)` 整数倍 | 账户组配置动态更新（`+0x10` 为 16B 组名） |
| `0x9C` | `0x10003e66c` | [静态已证实] | `24B 头`（`+0x14` 为 `u32 count`，要求 `1..65535`）+ `count * 28B` | 图表 K 线（`RateInfo`）推送；只读采集可消费后丢弃 |
| `0x99` | `0x10003eef8` | [静态已证实] | `LZO块`（上限 512 KiB），`224B 头`（`+0xd4` 为 `u32 bodyLen`）+ `bodyLen` | 内部邮件推送；消费后丢弃 |
| `0x98` | `0x10003f4e4` | [静态已证实] | build ≥ 716（`0x10003f2ec`）：`6B 头`（`+0` 为 `u32 len ≤ 8MiB`）+ `len B` | 新闻推送（`flags=2` 已禁用，但必须实现消费防失步） |
| `0x9D` | `0x10003f0e8` | [静态已证实] | build ≥ 716：先读 1B status；0 走 `0x10003f2ec`（6B+体），非 0 读 `4B`+`LZO块`(256KiB) | 新闻正文推送（同上，必须能消费） |
| `0xBE`, `0xD1` | `0x1000c45b0` | [静态已证实] | 交由 `0x1000c4640` 消费（含多段流读与 LZO） | 扩展通知/消息通道；未实现精确消费前遇到即主动断开降级 |
| 其他未知字节 | `0x100039a8c` | [静态已证实] | 未知长度 | **无法安全跳过**，官方客户端同样直接记录错误并断连 |

#### 3) `0x97` 实时报价 Tick（14 字节/条，`0x100045684` & `0x1000a51d0`）[静态已证实][实网只读已证实]

| 偏移 | 长度 | 类型 | 含义 |
| ---: | ---: | --- | --- |
| `0x00` | 2 | `uint16 LE` | `symbol_index`（对应 `0x08` `ConSymbol+0x74`） |
| `0x02` | 4 | `uint32 LE` | 报价时间戳（经纪商墙钟秒）；**`time == 0` 为日高低价特殊帧** |
| `0x06` | 4 | `float32 LE` 或 `uint32 LE` | 当 `time != 0` 为 `float32` `bid`（须结合 `ConGroupSec.spread_diff` 修正并按 `digits` 归一化）；**当 `time == 0` 为 `uint32 LE` 定点日最高价（`u32 / 10^digits`）** |
| `0x0A` | 4 | `float32 LE` 或 `uint32 LE` | 当 `time != 0` 为 `float32` `ask`；**当 `time == 0` 为 `uint32 LE` 定点日最低价（`u32 / 10^digits`）** |

> **[实网只读已证实 / 重要新发现]**：三台独立服务器共 1,929 帧 / 2,145 条 `0x97` 实测证实，紧随 `0x96` 以及流中周期性会出现 `time == 0` 记录，其 `+0x06`/`+0x0A` 为 `uint32` 定点日高/日低价。若误按 `float32` 解码会产生次正规极小数（归零并倒挂）；生产解码器必须按 `time == 0` 分流，绝不覆盖 `Bid`/`Ask`。

#### 4) `0x9B` 持仓/订单/余额实时变更（272 = `0x110` 字节/条，`0x1000a1a9c`）

| 偏移 | 长度 | 类型 | 含义 |
| ---: | ---: | --- | --- |
| `0x00` | 4 | `uint32 LE` | 记录头字段（保留/标识） |
| `0x04` | 4 | `uint32 LE` | `action`：**`0` = 新增（Add/开仓或新挂单）**、**`1` = 删除/平仓（Delete/Close，同时移入历史）**、**`2` = 修改（Modify，如 SL/TP/状态变更）** |
| `0x08` | 16 | bytes | 保留/扩展区 |
| `0x18` | 8 | `float64 LE` | 最新账户 **`Balance`**（余额） |
| `0x20` | 8 | `float64 LE` | 最新账户 **`Credit`**（信用） |
| `0x28` | 8 | bytes | 保留/标志位 |
| `0x30` | 224 | `TradeRecord` | **与 `0x1e`/`0x22` 完全同构的 224 字节订单记录**（`+0x00` Ticket、`+0x08` Symbol、`+0x18` Command、`+0x40` CloseTime、`+0x80` Profit 等） |

**[静态已证实] 余额更新精确条件**（`0x1000a1b4c..0x1000a1b78`）：仅当 `action == 1`、`Command ∈ {0:buy, 1:sell, 6:balance, 7:credit}`（位掩码 `0xC3`）且 `CloseTime != 0` 时，客户端直接用 `0x18`/`0x20` 处的 `balance` 和 `credit` 覆盖本地账户余额与信用，随后调用 `0x1000a4c0c` 重算净值与保证金。

### 3.5 MT4 本地浮盈重算与实网核验结论

- **[静态已证实][实网只读已证实]** `0x1000a51d0` 收到 `0x97` Tick 后，对 `buy(0)` / `sell limit(3)` / `sell stop(5)` 将 `ClosePrice`（`+0x78`）更新为 `bid`，其余（含 `sell(1)`）更新为 `ask`；随后重算持仓 `Profit` 并汇总净值。
- **[实网只读已证实] `0x08`（1936B `ConSymbol`）与 `TradeRecord` 关键偏移核验**：
  - `ConSymbol`：`+0x00` `char[12]` symbol、`+0x58` `char[12]` currency（CFD/Futures 盈利币种）、`+0x64` `u32` group type、`+0x68` `i32` digits、`+0x6c` `u32` trade mode、**`+0x74` `u32` `symbol_index (count)`**、`+0x78` `u32` `count_original`、**`+0x654` `u32` `profit_mode`（`0=Forex, 1=CFD, 2=Futures`，由 `0x1000a40b0`/`0x1000a4288` 静态证实；注意 `+0x678` 为 `spread`、`+0x6c0` 为 `stops_level`）**、`+0x6a8` `f64` contract_size、`+0x6b0` `f64` tick_value、`+0x6b8` `f64` tick_size、`+0x6c8` `u32` margin_mode、`+0x6f0` `f64` point、`+0x718` `char[12]` margin_currency。
  - `TradeRecord`（224B）：**`+0x50` `float64`（`conv_rates[0]`）**直接携带盈利货币→账户货币换算系数（含美分账户 `USC` 的 `100.0`）。采用 `dir * (closePrice - openPrice) * (volume_hundredths/100) * contract_size * conv_rate`（`profit_mode==2` 使用 `tick_value/tick_size`），在活跃实盘账户 9 笔持仓上与 `0x1e` 服务端 `Profit` 对账**误差 `0.000000`**。
- **[实网只读已证实] `ConGroupSec.spread_diff` 组点差修正**：`0x97` 原始报价未含账户组点差偏移；须从 `0x1e` 账户基块内 `ConGroupSec[symbol.type]`（`account.Raw[0x2f0 + type*0x70 + 0x2c]`）解析 `spread_diff` / `spread_diff_balance` 对 `Bid`/`Ask` 做点差偏移修正，并与 5 分钟周期短连对账兜底配合。

---

## 四、MT5 原生只读长连接与推送帧协议

### 4.1 帧结构、`RollingPayload` 规则与现有代码审计

当前 `packages/mt5/internal/protocol/wire.go`、`crypto.go` 与 `sync.go` 已实现了完整的 9 字节帧头与滚动加解密，但面向短连接设计：

- **9 字节明文帧头（不加密）**：`Type (uint8) || Length (uint32 LE) || Sequence (uint16 LE) || Flags (uint16 LE)`，其中 `Flags & 0x01 = FlagCompressed`（单帧 LZO 压缩），`Flags & 0x02 = FlagFinal`（消息尾片）。
- **`RollingPayload` 核心约束**[静态已证实][历史样本已证实]：
  - 认证回复 `0xFC` 偏移 `0xE0..0x1DF` 经 AES-256-CBC（零 IV，密钥为 32B `PasswordDigest`）生成 256 字节滚动表后，出站 `OutState` 与入站 `InState` 各自独立演进 `offset`（mod 256）和 `previous`。
  - **不可跳过原则**：TCP 流上到达的**每一个认证后入站帧**，无论其 `Type` 或 `Sequence` 是什么，都**必须先执行 `InState.Decode(rawPayload, compressed)`** 推进状态；若跳读不解码，后续所有帧的 `offset`/`previous` 将永久错位。
  - **压缩帧特殊性**：当 `FlagCompressed` 置位时，`InState.Decode` 走双半段前向/后向修正解码，之后再执行 `DecompressLZO`（前 8 字节为 `expandedSize(u32) + compressedSize(u32)`）。
- **现有代码关键现状（`packages/mt5/internal/protocol/sync.go#L248-L253`）**：
  - 当前 `PerformSync` 先调用 `inState.Decode(rawPayload, compressed)`（正确维护了滚动状态），但紧接着 `if hdr.Type != TypeInitialSync { continue }` **直接丢弃了所有非 `0x0C` 的实时帧**；`history_reply.go#L56` 亦然。
  - 在第三阶段长连接架构中，必须将帧读取抽取为统一的 **`FrameDemuxer`（单一读协程）**，按 `(Type, Sequence)` 归并分片并分发至“请求等待表”或“实时推送事件通道”，彻底替代散落在各处的同步读循环。

### 4.2 保活心跳（`Type 0x0A`）、Sequence 规则与断连阈值

**[静态已证实]**（`0x1001654e8`、`0x100192b70`、`0x1002d08c8..0x1002d0950`）与 **[历史样本已证实]**（4 份 2026-11-19/20 官方 Mac/iPhone 重连抓包脱敏统计，最长持续 127.5 秒、单流 1,533 帧无丢包）完全吻合：

| 机制 | 精确规约 | 证据来源 |
| --- | --- | --- |
| **心跳帧格式** | `Type = 0x0A`, `Length = 0`, `Flags = 0x02 (FlagFinal)`，无载荷（共 9 字节） | `0x100192b70`、`0x1001654e8` 及 4 份历史抓包 |
| **对滚动状态的影响** | `Length == 0`，**不改变** `OutState`/`InState` 的 `offset` 与 `previous`；服务端若发非零载荷 `0x0A` 视为协议错误 | `0x10016553c`、`crypto.go` |
| **客户端心跳周期** | 写空闲 **≥ 10 秒**且连接状态 ≥ 4 时发送一次 `0x0A`（历史 120s 抓包实测 12 次，精确间隔 `10.0s`） | `0x1002d08f8` (`+0xa`) 及 4 份历史抓包 |
| **服务端心跳周期** | 服务端主动下发零载荷 `0x0A`，历史抓包实测精确间隔 **20.0 秒** | 历史抓包统计（`t_rel: 29.43, 49.42, 69.42, 89.43, 109.42s`） |
| **断连判定阈值** | 客户端检查 `lastRecvTime + 60s <= now` 或 `lastSendTime + 60s <= now` 即判死断连 | `0x1002d08d0` / `0x1002d08e4` (`+0x3c`) |
| **长会话定期维护帧** | 每 **10,800 秒（3 小时）**发送一次零载荷 **`Type 0x1F`** | `0x1002d0944` (`#0x2a30`) → `0x100074b70` |
| **Sequence 空间规则（重要修正）** | **[实网只读已证实]** 服务端存在**三条独立 Sequence 空间**：① **空间 A（客户端请求）**：`1=0xFB, 2=0xFC, 3=0x0C, 4=0x69, 5..N=0x0A/0x65`，**仅 `0x0C` 与 `0x65` 的服务端回复严格回显客户端请求 `seq`**；② **空间 B（服务端行情+心跳+订阅回执）**：**`0x69` 回执恒为 `seq=1`（不回显客户端 `seq`！）**、`0x33` 恒为 `seq=2`，后续 `0x32` 与 `0x0A` 严格共享递增序列；③ **空间 C（服务端 Pumping）**：`0x36` 与 `0x37` 共享独立从 `1` 起递增的序列。生产 `FrameDemuxer` 对 `0x69` 必须按 `Type==0x69` FIFO 队列并校验 `symbol_id` 匹配，绝不可匹配 `sentSeq` | `0x10016559c`、历史抓包及 Phase A2 双账户实测 |

### 4.3 同步后服务端实时推送帧全集与二进制布局

**[静态已证实]** MT5 帧分片归并器 `0x10016559c` 完成重组后，交由主消息分发器 `0x10013283c` 按 `Type` 路由。结合 4 份历史官方抓包的脱敏帧头统计，完整清单如下：

| Frame Type | 方向 | 证据级别 | 典型 Flags / 载荷特征 | 语义与处理方式 |
| --- | --- | --- | --- | --- |
| `0x0A` (10) | 双向 | [静态+历史已证实] | `0x02` / 0 字节 | 心跳保活（前置于 `0x1001654e8` 处理，不进重组表） |
| `0x0C` (12) | 双向 | [静态+历史已证实] | `0x00/0x01/0x03` / 多片 LZO | 初始账户、持仓、挂单与品种目录同步（`0x100132a8c`） |
| `0x0D` / `0x1F` | 双向 | [静态已证实] | `0x02` / 0 字节 | 控制/周期维护帧（`0x10016552c`、`0x100074b70`） |
| **`0x32` (50)** | S→C | [静态+历史已证实] | `0x02` / 未压缩 15..40B（120s 达 1,482 帧） | **实时报价 Tick 位流推送**（`0x100337fec`，详见 §4.3.2） |
| **`0x33` (51)** | S→C | [静态+历史已证实] | `0x02` / 34..468B，紧随 `0x69` 到达 | **订阅后品种初始行情/统计快照**（`0x1003384bc`，BitStream 320B 结构） |
| `0x34` (52) | S→C | [静态已证实] | 位流 | 市场深度（DOM / Order Book）推送（`0x100273b94`，仅订阅 `0x6A` 时触发） |
| `0x35` / `0x36` | S→C | [静态已证实] | 推送通知 | 新闻（`0x100133074`）与邮件（`0x1001330f0`）Pumping；只读采集可忽略 |
| **`0x37` (55)** | S→C | [静态+历史已证实] | `0x03`（压缩+尾片）/ 220..260B+，独立 `Seq` | **Pumping 实时交易/持仓/挂单/账户变更推送**（`0x100132e40`，详见 §4.3.3） |
| `0x38` (56) | S→C | [静态已证实] | 推送通知 | 图表 K 线实时更新（`0x100529da0`） |
| `0x65` (101) | 双向 | [静态+历史已证实] | `0x00/0x01/0x02/0x03` | 历史成交（`0x21`）与历史订单（`0x20`）查询与回复 |
| `0x66` (102) | 双向 | [静态+历史已证实] | `0x00/0x02` | K 线行情历史查询与回复 |
| **`0x69` (105)** | 双向 | [静态+历史已证实] | C→S `0x02` / S→C `0x02`或`0x03` | **行情品种订阅请求与确认**（`0x100336e4c` / `0x10013316c`，详见 §4.3.1） |
| `0x6A` (106) | C→S | [静态+历史已证实] | `0x02` / 空订阅为 4 字节 `0x00000000` | 市场深度 DOM 订阅（`0x10027396c`，无深度需求可不发或发 4B 零） |
| `0x67/0x68/0x6B/0x6C/0x71` | 双向 | [静态已证实] | 辅助子系统 | 资讯/扩展/通道辅助消息；未订阅时仅消费推进 `InState` 即可 |

#### 4.3.1 `Type 0x69` 行情订阅请求、回执与 `0x07` 目录二进制偏移（`0x100336e4c` & `0x10013316c`）

- **客户端请求（C→S，经 `OutState.Encode`）**[静态已证实][实网只读已证实]：
  `0x09 (1B subtag) || count (uint32 LE) || symbol_id[0..count-1] (count * uint32 LE)`。
- **服务端回执（S→C，经 `InState.Decode`，空间 B `seq=1`）**[静态已证实][实网只读已证实]：
  `status (uint32 LE) || 0x09 (1B subtag) || count (uint32 LE) || entries[count]`（每项 8 字节：`u32(symbol_id) || u32(0x000a0200)`；跨两家独立服务器 7/7 品种 100% 命中）。
- **`0x07` 品种目录可变长记录关键偏移（`row[8:72]` 为 UTF-16LE 品种名）**[实网只读已证实]：
  - `+0..+8`：`uint64 LE`（Windows FILETIME 品种修改时间戳）
  - `+1288 (0x508)` / `+1320 (0x528)` / `+1352 (0x548)`（各 32B UTF-16LE）：`currency_base` / `currency_profit` / `currency_margin`
  - `+1424 (0x590)`（`u32`）：`digits`；`+1428 (0x594)`（`f64`）：`point`；`+1436 (0x59C)`（`f64`）：`multiply`
  - **`+1444 (0x5A4)`（`uint32 LE`）：`symbol_id`**（`0x69` 订阅唯一标识）
  - `+1648 (0x670)`（`f64`）：`contract_size`；`+1660 (0x67C)`（`u32`）：`calc_mode`（`0=Forex, 4=CFD Leverage`）。
  - 仅在 `cache_flag == 0`（全量目录同步或缓存失效）下发，持久化至 `MarketCache` 后重连可直接复用。

#### 4.3.2 `Type 0x32` / `0x33` 实时报价 BitStream 协议（`0x100337fec` → `0x100338288`）

**[静态已证实][合成离线已验证][实网只读已证实]** `Type 0x32` 载荷未压缩（`Flags = 0x02`），内部为 LSB-first 紧凑位流 `BitStream`（`hdr_bits = 2`, `max_val = 3`），在双源 1,016 帧 / 1,152 条实网 Tick 上 **100% 零错、零残余 bit**：
- **局部字段合并要求**[实网只读已证实]：实测 `mask` 覆盖 `0xc3`（Bid+Ask）、`0xc1`（仅 Bid）、`0xc2`（仅 Ask）及 **`0xc0`（无 Bid/Ask，仅时间小数与扩展字段）**；生产 `Session` 必须按 `symbol_id` 缓存最新 `(Bid, Ask)` 做局部合并，严禁覆盖未携带侧；单帧可打包多条 Tick（实测最大 `448B`）。
- **`0x33` 初始快照**[实网只读已证实]：同样采用 `BitStream(hdr_bits=2, max_val=3)`，首三变长整数为 `symbol_id / mask / time_sec`，紧随定点价格字段。

1. **变长无符号整型原语 `read_var_uint(max_bytes)`（`0x1001225d4`）**：
   - 循环读取 2 bits 值 `part`（`0..3`）并累加至 `pairs`，直到 `part != 3` 停止；
   - 计算位宽 `bit_width = (pairs * 2) & 0xFE`（校验 `bit_width <= max_bytes * 8`）；
   - 按 LSB-first 从位流读取 `bit_width` 位构成小端无符号整数。
2. **单条 Tick 解码顺序（循环读取直至位流耗尽）**：
   - `symbol_id` = `read_var_uint(4)`
   - `time_sec` = `read_var_uint(8)`（经纪商墙钟秒）
   - `mask` = `read_var_uint(8)`（字段存在位掩码）：
     - `bit 0 (0x01)`：`bid_raw` (`read_var_uint(8)`)
     - `bit 1 (0x02)`：`ask_raw` (`read_var_uint(8)`)
     - `bit 2 (0x04)`：`last_raw` (`read_var_uint(8)`)
     - `bit 3 (0x08)`：`volume_int` (`read_var_uint(8)`)
     - `bit 4 (0x10)`：`field_3c` (`read_var_uint(8)`)
     - `bit 5 (0x20)`：`bank_or_flags` (`read_var_uint(2)`，缺省 `0xFFFF`)
     - `bit 6 (0x40)`：`time_ms_frac` (`read_var_uint(8)` → `time_ms = time_sec * 1000 + frac`，缺省 `time_sec * 1000`)
     - `bit 7 (0x80)`：`field_44` (`read_var_uint(8)`)
     - `bit 8 (0x100)`：`volume_frac` (`read_var_uint(8)`；当 `bit 3` 或 `bit 8` 置位时，`volume_ext = volume_int * 100_000_000 + volume_frac`)
     - `bit >= 9`：`0x10012266c` 对每个置位高 bit 调用 `read_var_uint(8)` 安全跳过，向前兼容未来字段扩展！
   - 每条 Tick 结尾调用 `align_next_byte`（`0x100122244`：`bit_pos = (bit_pos & ~7) + 8`）推进至下一字节边界。
3. **定点价格还原（`0x10015e768`）**：
   `price = float64(int64(raw)) / 10^min(digits, 11)`。

#### 4.3.3 `Type 0x37` Pumping 实时业务推送（`0x100132e40`）

**[静态已证实][历史样本已证实]** `Type 0x37` 通常带 `Flags = 0x03`（单帧压缩 + 尾片），解压后第 1 字节为子类型 `subtag`，官方日志明确命名为 `pumping`：

| Sub-Tag | Handler 地址 | 官方语义 | 结构要点与实时采集用途 |
| --- | --- | --- | --- |
| **`0x13`** | `0x100135934` | `pumping of users` | **账户资金/杠杆/权限实时变更**（Balance/Credit/权限更新） |
| **`0x1F`** | `0x100135c04` | `pumping of orders` | **活跃挂单实时变更**：`count(u32)` + `count` 条订单更新记录（`0x100212798`） |
| **`0x20`** | `0x100135eb4` | `pumping of order history` | 历史订单实时变更 |
| **`0x21`** | `0x100135d24` | `pumping of deals` | **实时成交与持仓联动变更**：`count(u32)` + `count` 条复合记录（`0x1002128a8`：每条含 **`152B` 头 + `672B` Deal + `672B` Position + `192B` 关联区 + `64B` 扩展 + 2 个计数列表**！） |
| `0x23` | `0x100135fb4` | `pumping of requests` | 交易请求状态推送（投资者只读视图可记录或忽略） |
| `0x07/0x08/0x09/0x11/0x28/0x87` | `0x100134c4c..0x1001352c4` | 品种/分组/点差/动态杠杆配置 | 触发本地 `MarketCache` / 保证金参数失效或增量刷新 |
| `0x79` / `0x80` | `0x1001354cc` / `0x10013561c` | `payments` / `payment accounts` | 出入金相关通知 |

### 4.4 MT5 同连接多路复用、浮盈重算与实网核验结论

- **[静态已证实][实网只读已证实]** 得益于显式 9 字节帧头与三条独立 Sequence 空间，MT5 单条已认证长连接已完成全链路闭环验证：
  1. **保活与行情流**：双源 70~85s 零断连，每 10s 发 `0x0A`、服务端每 20.0s 回 `0x0A`，`0x69` 订阅后紧随 `0x33` 与持续 `0x32` Tick 流。
  2. **`0x37` Pumping 精确尺寸**：活跃账户实测 24 帧（`Flags=0x03`, 空间 C `seq=1..24`）：`0x21 (deals_and_positions)` 恒定 **`1765 B`**（`1+4+152+672+672+192+64+4+4=1765` 逐字节闭合），`0x1F`/`0x20` 恒定 **`793 B`**，`0x13 (users)` 实测 **`3217 B`**。
  3. **`0x65` 历史同连接共存与 `group_mode=1`**：实测在 `0x32` 活跃流中发 `0x65`（7d 窗口返回 49 片 5.60MB / 8,189 笔成交，全回显客户端 `seq`），全程不打断 `0x32` 续流；空成交窗口返回 21B（`9B hdr + 12B group`，**`group_mode=1` 空月组**），生产解析器已兼容处理并保留截断校验。
  4. **`0x24` 672B 持仓偏移与本地浮盈重算（误差 `0.000000`）**：`openPrice@192`, `currentPrice@200`, `volumeUnits@224`, `profit@232`, `swap@240`, **`rateProfit@248`**（USC 账户直接给 `100`，交叉盘给实时盈利货币→账户货币汇率）, `contractSize@360`, `priceDigits@368`, `currencyDigits@372`。公式 `(closePrice - openPrice) * dir * (volumeUnits/1e8) * contractSize * rateProfit` 在 5 笔活跃持仓上误差 `0.000000`；非账户币种持仓同时自动订阅目录中对应交叉盘汇率刷新 `rateProfit`，并辅以 5 分钟周期对账兜底。

---

## 五、工程落地接口设计（遵循 AGENTS.md 纯净约束）

本节给出第三阶段在 `packages/mt4` 与 `packages/mt5` 中新增只读长连接 `Session` 的公开 API 草案，确保：
- **100% 向后兼容**既有 `Probe` / `Fetch` / `FetchHistory`；
- **零外部业务依赖**（不使用任何日志库、数据库、业务类型或全局后台 goroutine）；
- **与第二阶段无缝衔接**：复用 `TableCache`（MT4）、`MarketCache`（MT5）及 `NetErrorClass` / `OnPhase` 观测模型，向上接入 `internal/syncer` 的 `LiveHub` 与 SSE 流。

### 5.1 `packages/mt4` 只读长连接 `Session`（已落地）

```go
package mt4

// EventType: EventTick("tick"), EventAccount("account"), EventTrade("trade"), EventDisconnected("disconnected")
func OpenSession(ctx context.Context, config Config, options SessionOptions) (*Session, error)
func (s *Session) Subscribe(ctx context.Context, symbols []string) error   // 串行发送 0x96（替换语义）
func (s *Session) ConversionSymbols(symbols []string) []string             // 扩展跨币种换算品种
func (s *Session) Snapshot() Result                                        // 返回实时重算后的完整快照
func (s *Session) Quote(symbol string) (Quote, bool)
func (s *Session) Events() <-chan StreamEvent                              // 有界非阻塞推送通道（业务事件优先保留）
func (s *Session) Err() error
func (s *Session) Health() SessionHealth
func (s *Session) Close() error                                            // 发 0x0d 等回显(默认400ms)后关 socket
```

**关键约束（MT4）**：
- `OpenSession` 完成 `C28 -> 0x18 -> 0x10 -> 0x08/0x0a(TableCache) -> 0x21 -> 0x1e` 后直接保持连接交付 `*Session`。
- `readonly.go` 加密前白名单严格仅新增放行 `0x02`（1B）、`0x0d`（1B）、`0x96`（`3+2*count` 且 `count<=1024`）；`Tx` 写错立即熔断连接杜绝流状态失步；绝不提供推送态重发 `0x1e`。

### 5.2 `packages/mt5` 只读长连接 `Session`（已落地）

```go
package mt5

// EventType: EventTick, EventAccount, EventPosition, EventOrder, EventConfigInvalid, EventDisconnected
func OpenSession(ctx context.Context, cfg Config, opts SessionOptions) (*Session, error)
func (s *Session) Subscribe(ctx context.Context, symbols []string) error           // 增量+幂等 0x69，自动附加交叉盘汇率品种
func (s *Session) Snapshot() Result                                                // 含本地精准浮盈与交叉盘 rateProfit 重算
func (s *Session) Events() <-chan StreamEvent                                      // 慢消费者非阻塞，业务事件丢失时置 NeedsResync
func (s *Session) FetchHistory(ctx context.Context, window HistoryRange) (HistoryResult, error) // 同连接复用 0x65
func (s *Session) Health() SessionHealth
func (s *Session) SymbolSpecs() map[string]SymbolSpec
func (s *Session) SubscribedSymbols() []string
func (s *Session) Err() error
func (s *Session) Close() error
```

**关键并发安全不变量（MT5）**：
- `OutState` 与 `nextSeq` 由单一 `StreamWriter` 写锁保护，出站帧加密前经 `ValidateReadOnlyOutbound` 硬白名单校验。
- `InState` 仅由唯一 `readLoop` / `FrameDemuxer` 协程独占访问，严格按三条 Sequence 空间分流（`0x0C`/`0x65` 按 `(Type, sentSeq)`、`0x69` 按 FIFO + `symbol_id` 校验、`0x32`/`0x33` BitStream 局部合并、`0x37` Pumping）。

### 5.3 断线检测、浮盈校核与自动降级切换策略

在 `internal/syncer` 层（非协议包内）以状态机编排长连接与短连接对冲，做到对上层 `LiveHub` 与前端 SSE 完全透明：

```mermaid
stateDiagram-v2
    [*] --> ShortPollHedged: 默认启动 / 无活跃前端订阅
    ShortPollHedged --> StreamConnecting: 活跃订阅数 > 0 且账户开启流模式
    StreamConnecting --> StreamActive: OpenSession + SubscribeQuotes 成功
    StreamConnecting --> ShortPollHedged: 建连失败或协议不支持(退避冷却)
    StreamActive --> StreamReconciling: 收到未知子结构 / 定时对账(5min) / 跨币种汇率缺失
    StreamReconciling --> StreamActive: 短连核对一致，继续推送
    StreamActive --> ShortPollHedged: 读超时(MT4 40s / MT5 60s) / EOF / 0x0d / 未知opcode / 休市 / 订阅归零
```

1. **按需开启、无人即收**：
   - 仅当 `LiveHub` 中该账户存在活跃页面订阅者且处于开市时段时建立长连接；页面关闭/切后台导致订阅归零并经过短延迟（如 30s）后，调用 `Close()` 优雅断开，回归常规低频短连接周期，避免长期占用经纪商连接配额。
2. **双层断线快速感知**：
   - 主动层：MT4 每 20s 发 `0x02`、MT5 每 10s 发 `0x0A`，写失败立即判死。
   - 被动层：MT4 20s 无入站补发 `0x02`、40s 判死；MT5 60s 无入站（正常每 20s 必有服务端 `0x0A`）立即判死。
3. **无感降级回短连接对冲**：
   - 长连接一旦发生断连、未知 opcode/subtag、解包错误或连续 2 次建连失败，立刻切回第二阶段已验证的**健康度评分 + 熔断 + 并发对冲短连接（2~5s 节奏）**，并对长连接通道施加退避冷却（2m → 5m → 15m）后半开探测恢复；前端 SSE 连接不中断，仅感知数据持续刷新。
4. **防漂移周期对账与落库合并**：
   - 长连接收到 `0x97`/`0x32` Tick 后仅刷新内存 `LiveHub` 并按节流（如 250~500ms 合并）广播 SSE；
   - 收到 `0x9b`（MT4）/ `0x37`（MT5）业务变更事件（开平仓、挂单变化、余额变化）时，立即触发 `WriteCoalescer` 持久化至 SQLite；
   - 每 **5 分钟**执行一次只读全量快照校验（或发生跨币种换算异常时立即触发），确保内存浮盈、保证金与服务端权威状态零漂移。

---

## 六、分阶段实网只读验证进展记录

| 阶段 | 状态 | 核心脱敏结论 |
| --- | --- | --- |
| **Phase A1：MT4 保活、报价与实盘交易流** | **[实网只读已证实]** | 3 独立源 4 轮（`build=1470/1492`，65~80s）零断连；证实 `+0x74` 索引、`time==0` 定点日高低、`0x9b` 实盘 272B、`0x0d` 不发 FIN、`ConGroupSec.spread_diff` 与 9 笔实盘持仓浮盈误差 `0.000000` |
| **Phase A2：MT5 保活、报价、Pumping 与 `0x65` 复用** | **[实网只读已证实]** | 2 独立源（`build=6230`，70~85s）零断连；证实三 Sequence 空间（`0x69` 恒 `seq=1`）、`0x07` 目录偏移、`0x32` `mask=0xc0` 局部合并、`0x37` `1765B/793B/3217B`、`0x24` 5 笔持仓浮盈误差 `0.000000` 及 `0x65` 同连接共存与 `group_mode=1` |
| **Phase C：生产长连接接入与故障降级演练** | **[合成回环 + 集成已验证]** | `packages/mt4`、`packages/mt5` 与 `internal/syncer` 已完成按需建连、亚秒节流推送、宽限期释放、5 分钟防漂移对账、断线无感降级短连对冲、退避冷却恢复与 MT5 `0x65` 同连接复用，全量 `-race` 回归通过 |

---

## 七、配套离线 POC 与回归证据

本规范配套的离线帧解析原型与合成回归测试位于 [`research/realtime-stream/`](../../research/realtime-stream/README.md)：

- [`mt4_stream.py`](../../research/realtime-stream/mt4_stream.py)：实现 MT4 连续流状态 `StreamState`、`0x02`/`0x0d`/`0x96` 编码与 `0x97`（14B Tick）、`0x9b`（272B 含 224B `TradeRecord` 与平仓余额更新规则）、`0x9a`/`0xab`/`0x9c` 解码。
- [`mt5_stream.py`](../../research/realtime-stream/mt5_stream.py)：实现 MT5 9 字节帧多路复用器 `FrameDemuxer`、`RollingPayload` 跨帧状态同步、零载荷心跳 `0x0A`、`0x69` 订阅、`Type 0x32` BitStream（`hdr_bits=2, max_val=3`）编解码与 `Type 0x37` Pumping 子类型路由。
- [`tests/test_realtime_stream.py`](../../research/realtime-stream/tests/test_realtime_stream.py)：7 组全合成单元测试覆盖正常往返、分片交错、高 bit 前向兼容、非法边界与未知 opcode 拒绝，离线执行全部通过。
