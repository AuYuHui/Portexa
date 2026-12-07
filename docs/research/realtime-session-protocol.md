# MT4 / MT5 原生只读长连接与推送帧实时采集技术规范

编写日期：2026-12-07。本文为 Portexa 第三阶段“MT4 / MT5 原生只读长连接与推送帧实时采集”的决策级技术蓝图，严格遵循仓库工程约定与脱敏红线：全部结论均基于固定哈希官方二进制的静态反汇编、历史离线抓包的脱敏帧统计及仓库已有协议源码，**不包含任何真实账户登录号、密码、接入点 IP、经纪商专有明细或真实业务报文**；本文编写期间未向任何线上真实经纪商发起连接或登录。

## 一、证据来源、分级标准与安全红线

### 1.1 证据分级

本文所有协议细节均显式标注证据级别，严禁将推断写成实网实证：

- **[静态已证实]**：直接来自以下固定哈希官方可执行文件的未重定位虚拟地址反汇编，未读取任何用户应用数据或运行时进程内存：
  - MT4 参考二进制：`MetaTrader4Terminal` 4.0.1478 / build 5048（arm64），SHA-256 `8a8e4693f10e13f450fb69999af110f006b26d3d4a142962e83ffbab5b7feb7a`（见 [MT4 移动客户端静态分析](mt4-mobile-auth-static.md)）。
  - MT5 参考二进制：`MetaTrader5Terminal` build 6300（arm64），SHA-256 `02b9f6103789bc652eb179264e99d8697b2a33d97ed6f06dabef3e83fc28a161`（见 [MT5 原生握手研究](mt5-native-handshake.md)）。
- **[历史样本已证实]**：来自本仓库历史阶段记录或本地忽略目录中已有官方客户端抓包的**纯协议帧头脱敏统计**（消息类型、长度分布、序列号规律、帧间相对时间），重用历史证据时均注明来源，不冒充本次线上实测。
- **[合成离线已验证]**：通过本仓库 `research/realtime-stream/` 纯离线编码/解码单元测试验证的帧边界与位流算法，仅使用本地合成数据。
- **[待实网只读验证]**：服务端运行时行为、经纪商策略差异、跨 build 兼容性或实网长连接存活上限，**必须在获得协调者批准后**，由受控只读探针在线核验。

### 1.2 只读与纯净工程红线

1. **严格只读边界**：MT4/MT5 长连接只允许发送已审计的只读查询、保活与行情订阅命令；**严禁构造或发送任何交易下单、改单、平仓、改密或资金操作命令**。
2. **协议包纯净性**：`packages/mt4` 与 `packages/mt5` 生产代码不得依赖主工程、业务模型、SQLite 存储、日志库或 CLI；必须在 `GOWORK=off` 下独立编译测试。
3. **无敏感持久化**：长连接内存状态（流密钥、滚动表、设备标识）仅驻留内存，错误与诊断事件严禁携带明文凭据、IP、账户余额或原始载荷。

---

## 二、核心决策结论摘要

| 维度 | MT4 原生移动协议（build 1478） | MT5 原生协议（build 6300） |
| --- | --- | --- |
| **认证后能否维持长连接** | **可以**[静态已证实]：主连接完成 `0x1e` 后切入状态 4 事件循环 `0x100038f7c` | **可以**[静态已证实][历史样本已证实]：完成 `0x0C` 初始同步后持续收发（历史样本持续 120s+ 无断连） |
| **加密流状态持续方式** | `Tx`/`Rx` 各自维护连续明文反馈流 `StreamState`（密钥 `Kc`），**跨所有命令/推送永不重置**[静态已证实] | `OutState`/`InState` 各自维护 256B `RollingPayload`；**所有入站帧无论 Type 必经 `InState.Decode`**[静态已证实] |
| **心跳/保活机制** | 双向 1B **`0x02`**；写周期 **20s**，读空闲 20s 补发 `0x02`，累计 **40s** 无入站判死；优雅断开 **`0x0d`**[静态已证实] | 双向 9B 零载荷 **`Type 0x0A`**（`Length=0, Flags=0x02`）；客户端 **10s** 发，服务端 **20s** 发，读写 **60s** 判死[静态已证实][历史样本已证实] |
| **同连接能否重发全量刷新** | **强烈不建议重发 `0x1e`**[静态已证实]：无帧头与 Sequence，进入推送态后与异步推送字节必然发生不可逆流帧失步 | 官方未在同连接重复发 `0x0C`[历史样本已证实]；因具备 `(Type, Sequence)` 显式帧头，可同连接复用 **`0x65`** 历史查询[静态已证实] |
| **实时报价推送通道** | **同一条已认证主连接**[静态已证实]：发 **`0x96`** 订阅品种索引，收 **`0x97`**（14B/条 Tick） | **同一条已认证主连接**[静态已证实][历史样本已证实]：发 **`0x69`** 订阅 `symbol_id`，收 **`0x32`**（BitStream Tick）与 **`0x33`**（初始快照） |
| **持仓/订单/余额实时推送** | **同一条主连接**：收 **`0x9b`**（LZO 压缩 `N * 272B`，含 action、`balance`/`credit` 及完整 224B `TradeRecord`）[静态已证实] | **同一条主连接**：收 **`0x37`** Pumping（压缩，首字节子 Tag：`0x13` 账户、`0x1F` 挂单、`0x21` 成交+持仓联动）[静态已证实][历史样本已证实] |
| **本地重算浮盈可行性** | 可行（官方 `0x1000a51d0` 收到 `0x97` 即重算），但跨币种换算需同步订阅交叉盘报价[静态已证实][待实网只读验证] | 可行（官方 `0x1003381a4` 收到 `0x32` 即通知持仓引擎重算），跨币种同样需换算汇率报价[静态已证实][待实网只读验证] |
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

**[待实网只读验证]**：各经纪商服务端在无 `0x02` 心跳时的实际空闲断连时间、是否对每条客户端 `0x02` 严格回复 `0x02`、以及单条长连接在跨交易日/周末维护时的最大存活时长。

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

> **[待实网只读验证]**：`0x100043260` / `0x100043374` 证实 `symbol_index` 通过已排序索引表映射到 `0x08` 下载的 1936 字节品种配置记录（其 `digits` 字段已静态确认为记录偏移 `+0x68` 处 `int32`）；`symbol_index` 与 `0x08` 品种数组序号或结构内字段的精确一一对应关系须在实网只读探针中对照验证。

#### 2) 服务端推送帧全集（`0x1000399a8` 完整分发 switch 表）

| Opcode | Handler 地址 | 证据级别 | 线格式（均在 `Rx` 连续流解码后） | 语义与处理策略 |
| --- | --- | --- | --- | --- |
| `0x02` | `0x100039a54` | [静态已证实] | 无后续字节（共 1B） | 服务端心跳/Pong；刷新活跃读时间 |
| `0x0D` | `0x100039a74` | [静态已证实] | 无后续字节（共 1B） | 服务端主动断开；立即结束会话触发重连 |
| **`0x97`** | `0x10003e034` | [静态已证实] | `count(u8)` + `count * 14B`（无 LZO） | **实时报价 Tick 批量推送**（详见下表） |
| **`0x9B`** | `0x10003e558` | [静态已证实] | `LZO块`（上限 16 MiB），解压长度必为 `272` 整数倍 | **持仓/订单/余额实时变更推送**（详见下表） |
| `0x9A` | `0x10003e16c` | [静态已证实] | `LZO块`（上限 16 MiB），解压长度必为 `1936` 整数倍 | 品种配置动态更新；更新内存品种表并重算保证金 |
| `0xAB` | `0x10003e2d0` | [静态已证实] | `LZO块`（上限 16 MiB），解压长度必为 `13712 (0x3590)` 整数倍 | 账户组配置动态更新（`+0x10` 为 16B 组名） |
| `0x9C` | `0x10003e66c` | [静态已证实] | `24B 头`（`+0x14` 为 `u32 count`，要求 `1..65535`）+ `count * 28B` | 图表 K 线（`RateInfo`）推送；只读采集可消费后丢弃 |
| `0x99` | `0x10003eef8` | [静态已证实] | `LZO块`（上限 512 KiB），`224B 头`（`+0xd4` 为 `u32 bodyLen`）+ `bodyLen` | 内部邮件推送；消费后丢弃 |
| `0x98` | `0x10003f4e4` | [静态已证实] | build ≥ 716（`0x10003f2ec`）：`6B 头`（`+0` 为 `u32 len ≤ 8MiB`）+ `len B` | 新闻推送（`flags=2` 已禁用，但必须实现消费防失步） |
| `0x9D` | `0x10003f0e8` | [静态已证实] | build ≥ 716：先读 1B status；0 走 `0x10003f2ec`（6B+体），非 0 读 `4B`+`LZO块`(256KiB) | 新闻正文推送（同上，必须能消费） |
| `0xBE`, `0xD1` | `0x1000c45b0` | [静态已证实] | 交由 `0x1000c4640` 消费（含多段流读与 LZO） | 扩展通知/消息通道；未实现精确消费前遇到即主动断开降级 |
| 其他未知字节 | `0x100039a8c` | [静态已证实] | 未知长度 | **无法安全跳过**，官方客户端同样直接记录错误并断连 |

#### 3) `0x97` 实时报价 Tick（14 字节/条，`0x100045684` & `0x1000a51d0`）

| 偏移 | 长度 | 类型 | 含义 |
| ---: | ---: | --- | --- |
| `0x00` | 2 | `uint16 LE` | `symbol_index`（品种索引） |
| `0x02` | 4 | `uint32 LE` | 报价时间戳（经纪商墙钟秒；为 0 时官方路径忽略报价更新） |
| `0x06` | 4 | `float32 LE` | `bid`（买价，经 `NormalizeDouble(double(bid), digits)` 归一化；若组配置有 `spread_diff` 需按点差偏移修正） |
| `0x0A` | 4 | `float32 LE` | `ask`（卖价，同上归一化与点差修正） |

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

### 3.5 MT4 本地浮盈重算与待验证清单

- **[静态已证实]** `0x1000a51d0` 收到 `0x97` Tick 后，遍历活跃订单：对 `buy(0)` / `sell limit(3)` / `sell stop(5)` 将 `ClosePrice`（`+0x78`）更新为 `bid`，其余（含 `sell(1)`）更新为 `ask`；随后对持仓（`cmd <= 1`）调用 `0x1000a4214` + `0x1000a4088` 重算单笔 `Profit`，最后汇总净值。
- **[待实网只读验证]**：
  1. 单连接 `flags=2`（无第二连接）下发送 `0x96` 是否立刻持续收到 `0x97`；
  2. 持仓账户在不发 `0x96` 时，发生外部平仓/改单是否仍收到 `0x9b`；
  3. `0x96`/`0x97` 的 `symbol_index` 与 `0x08` 品种记录精确映射关系；
  4. 跨币种交叉盘（盈利货币 ≠ 账户货币）的本地浮盈重算公式与官方 UI 逐分对齐精度。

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
| **Sequence 空间规则** | 客户端请求（含 `0x0A`、`0x0C`、`0x69`、`0x65` 等）共用客户端单调递增 `Sequence`；服务端回复回显请求 `Sequence`；服务端主动推送则使用独立递增 `Sequence`（`0x32/0x33/0x0A` 共享一条序列空间，`0x37` 拥有独立从 `1` 开始的序列空间） | `0x10016559c` 及 4 份历史抓包统计 |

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

#### 4.3.1 `Type 0x69` 行情订阅请求与回执（`0x100336e4c` & `0x10013316c`）

- **客户端请求（C→S，经 `OutState.Encode`）**[静态已证实][历史样本已证实]：
  `0x09 (1B subtag) || count (uint32 LE) || symbol_id[0..count-1] (count * uint32 LE)`
  （与历史抓包中 `len=13` 对应 2 品种、`len=49` 对应 11 品种、`len=53` 对应 12 品种精确闭合）。
- **服务端回执（S→C，经 `InState.Decode`）**[静态已证实][历史样本已证实]：
  `status (uint32 LE) || 0x09 (1B subtag) || count (uint32 LE) || entries[count]`（每项 8 字节，前 4 字节为确认的 `symbol_id`；与历史抓包 `len=25` 对应 2 品种 `4+1+4+2*8=25` 精确闭合）。

#### 4.3.2 `Type 0x32` 实时报价 Tick 位流协议（`0x100337fec` → `0x100338288`）

**[静态已证实][合成离线已验证]** `Type 0x32` 载荷未压缩（`Flags = 0x02`），内部为 LSB-first 的紧凑位流 `BitStream`（常量初始化地址 `0x1005d26d8`：`hdr_bits = 2`, `max_val = 3`）：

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

### 4.4 MT5 同连接多路复用与待验证清单

- **[静态已证实]** 得益于显式 9 字节帧头与 `(Type, Sequence)` 分片关联，MT5 单条已认证长连接天然支持：
  1. 后台持续收发 `0x0A` 心跳、接收 `0x32` 实时报价与 `0x37` 成交/持仓/挂单/账户 Pumping；
  2. 同一连接上按需发起 `0x65` 历史成交查询（递增新 `Sequence`），通过 `FrameDemuxer` 按 `(0x65, seq)` 精确分流，不会干扰实时推送；
  3. 仅订阅持仓涉及品种（及跨币种换算品种）的 `0x69` 行情流，本地按 `Bid/Ask` 与合约乘数重算浮动盈亏与净值。
- **[待实网只读验证]**：
  1. 独立 Go 客户端（当前 `packages/mt5` 握手与同步）在 `PerformSync` 后直接保持连接、每 10s 发 `0x0A` 并发送 `0x69` 订阅，服务端是否持续推送 `0x32` 与 `0x37`；
  2. `0x07` 品种目录记录中 `symbol_id`（`uint32`）的精确偏移位置（静态在 `QuoteMgr` 内存对象位于 `+0x218`，需在实网目录样本对照 `0x69` 回执确认原始 `catalog` 字节偏移）；
  3. `0x37` 中 `subtag=0x21`（成交+持仓联动）与 `subtag=0x13`（账户资金）内部各字段偏移（尤其是 152B 头部中动作码与账户最新余额位置）的实网逐项核验；
  4. 同连接重复发送 `Type 0x0C` 是否被允许（如不被允许，则全量重对账统一走短连接或重建会话）。

---

## 五、工程落地接口设计（遵循 AGENTS.md 纯净约束）

本节给出第三阶段在 `packages/mt4` 与 `packages/mt5` 中新增只读长连接 `Session` 的公开 API 草案，确保：
- **100% 向后兼容**既有 `Probe` / `Fetch` / `FetchHistory`；
- **零外部业务依赖**（不使用任何日志库、数据库、业务类型或全局后台 goroutine）；
- **与第二阶段无缝衔接**：复用 `TableCache`（MT4）、`MarketCache`（MT5）及 `NetErrorClass` / `OnPhase` 观测模型，向上接入 `internal/syncer` 的 `LiveHub` 与 SSE 流。

### 5.1 `packages/mt4` 只读长连接 `Session` 草案

```go
package mt4

// EventType 标识 MT4 长连接推送事件类别（纯数据枚举）。
type EventType string

const (
	EventKeepalive     EventType = "keepalive"      // 0x02
	EventDisconnect    EventType = "disconnect"     // 0x0d
	EventTicks         EventType = "ticks"          // 0x97
	EventTradeUpdates  EventType = "trade_updates"  // 0x9b
	EventSymbolsUpdate EventType = "symbols_update" // 0x9a
	EventGroupUpdate   EventType = "group_update"   // 0xab
)

type Tick struct {
	SymbolIndex uint16
	Symbol      string // 由会话内 Symbols 索引表解析
	Time        uint32 // 经纪商墙钟秒
	Bid, Ask    float64
}

type TradeUpdate struct {
	Action         uint32 // 0=add, 1=delete/close, 2=modify
	UpdatesBalance bool
	Balance        float64
	Credit         float64
	Trade          Trade
}

type StreamEvent struct {
	Type         EventType
	ReceivedAt   time.Time
	Ticks        []Tick
	TradeUpdates []TradeUpdate
	SymbolsCount int
}

type SessionOptions struct {
	TableCache        *TableCache        // 复用 0x08/0x0a 摘要缓存，避免重连全量下载
	KeepaliveInterval time.Duration      // 默认 20s（对齐官方 0x100038f7c）
	ReadIdleTimeout   time.Duration      // 默认 40s（20s 补 ping + 20s 宽限）
	OnPhase           func(PhaseEvent)   // 复用阶段观测回调
}

// Session 为单连接只读长会话，内部用互斥锁保护 Tx 写入；
// 由调用方协程驱动 NextEvent 读取，不私自启动难以回收的全局 goroutine。
type Session struct { /* socket, Tx/Rx StreamState, symbolIndexMap, closed */ }

func OpenSession(ctx context.Context, cfg Config, opts SessionOptions) (*Session, Result, error)
func (s *Session) SubscribeQuotes(ctx context.Context, symbols []string) error // 发送 0x96
func (s *Session) Keepalive(ctx context.Context) error                         // 发送 0x02
func (s *Session) NextEvent(ctx context.Context) (StreamEvent, error)          // 阻塞读下一推送帧
func (s *Session) Close() error                                                // 发送 0x0d 后关连接
```

**关键约束（MT4）**：
- `OpenSession` 完成 `C28 -> 0x18 -> 0x10 -> 0x08/0x0a(带缓存摘要) -> 0x21 -> 0x1e` 并返回首份完整 `Result` 快照后，**不再关闭连接**，直接交付可推送的 `*Session`。
- `validateReadOnlyCommand`（`packages/mt4/internal/protocol/readonly.go`）白名单仅允许追加三条固定形状只读命令：`0x02`（1B）、`0x0d`（1B）、`0x96`（`3 + 2*count` 字节且 `count <= MaxSymbols`），其余命令仍在加密前拒绝。
- **严禁**在已进入事件循环的 `*Session` 上提供 `RefreshAccount(0x1e)` 方法，从 API 层面根除流帧失步风险。

### 5.2 `packages/mt5` 只读长连接 `Session` 草案

```go
package mt5

type EventType string

const (
	EventKeepalive      EventType = "keepalive"       // 0x0A
	EventTicks          EventType = "ticks"           // 0x32
	EventQuoteSnapshot  EventType = "quote_snapshot"  // 0x33
	EventAccountPump    EventType = "account_pump"    // 0x37 subtag 0x13
	EventOrderPump      EventType = "order_pump"      // 0x37 subtag 0x1F
	EventDealPump       EventType = "deal_pump"       // 0x37 subtag 0x21 (含持仓联动)
	EventConfigInvalid  EventType = "config_invalid"  // 0x37 subtag 0x07/0x08/0x09/0x28/0x87
)

type Tick struct {
	SymbolID uint32
	Symbol   string
	TimeMS   int64
	Bid, Ask float64
	Last     float64
	HasBid   bool
	HasAsk   bool
}

type StreamEvent struct {
	Type       EventType
	ReceivedAt time.Time
	Ticks      []Tick
	Subtag     uint8
	RawCount   uint32
	// 增量实体字段按 Phase B 实网验证结果补齐后强类型暴露
}

type SessionOptions struct {
	KeepaliveInterval time.Duration // 默认 10s（对齐官方 0x1002d08f8）
	ReadIdleTimeout   time.Duration // 默认 60s（对齐官方 0x1002d08d0）
	FullMarketCatalog bool          // 首次解析 symbol_id 与保证金规格时使用
}

// Session 内部运行单一 readLoop（随 Close/ctx 取消立即退出），
// 严格顺序调用 InState.Decode 并将完整消息按 (Type, Sequence) 分流到:
//   1) 同步请求 waiter 表（如 0x69 订阅回执、0x65 历史查询）
//   2) 有界事件通道 Events()（如 0x32 Tick、0x37 Pumping、0x0A Keepalive）
type Session struct { /* conn, OutState(mu), InState(readLoop-only), nextSeq, waiters, events */ }

func OpenSession(ctx context.Context, cfg Config, opts SessionOptions) (*Session, Result, error)
func (s *Session) SubscribeQuotes(ctx context.Context, symbolIDs []uint32) error            // 发送 0x69 并等待同 Seq 回执
func (s *Session) Keepalive(ctx context.Context) error                                      // 发送 0x0A (len=0)
func (s *Session) FetchHistory(ctx context.Context, window HistoryRange) ([]Deal, error)    // 同连接复用 0x65
func (s *Session) Events() <-chan StreamEvent                                               // 只读推送流
func (s *Session) Err() error                                                               // 返回断连/协议错误原因
func (s *Session) Close() error
```

**关键并发安全不变量（MT5）**：
- `OutState` 与 `nextSeq` 由单一 `writeMu` 串行保护，保证写入 TCP 的帧顺序与 `OutState.Encode` 顺序 100% 一致。
- `InState` 仅由唯一 `readLoop` 协程独占访问，杜绝并发解码竞态；若 `Events()` 下游消费过慢，对高频 `0x32` Tick 允许按 `symbol_id` 合并覆盖最新报价（丢旧保新），但对 **`0x37` 业务变更事件绝不静默丢弃**（通道满则标记 `resync_required` 触发重连/短连对账）。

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

## 六、分阶段实网只读验证计划（需 @coordinator 批准后执行）

> **执行前提**：以下所有联网验证必须先在公告板向 `@coordinator` 提交受控验证申请并获批后方可执行；全程仅使用用户已授权的投资者只读凭据，原始抓包、真实数值与接入地址仅保留在被忽略的 `.local/` 目录。

| 阶段 | 验证目标 | 最小只读探针步骤 | 通过判据 | 失败/超时熔断 |
| --- | --- | --- | --- | --- |
| **Phase A1：MT4 保活与报价流** | 验证单连接 `flags=2` 长连接存活、`0x02` 心跳、`0x96` 订阅与 `0x97` Tick 解码 | 新建只读连接完成 `0x1e` 后保活 90s（每 20s 发 `0x02`）；订阅 1~3 个已知活跃品种发送 `0x96`，记录全部入站 opcode 计数、心跳往返、`0x97` 14B 边界闭合与 `symbol_index` 映射，最后发 `0x0d` 优雅关闭 | 90s 无异常断连；`0x02` 正常保活；`0x97` 成功解码为有限合理报价且 `symbol_index` 与 `0x08` 品种精确对应；`Rx` 流状态零错位 | 单次探针硬上限 120s；遇任意未知 opcode 立即记录脱敏字节并断开 |
| **Phase A2：MT5 保活与报价流** | 验证原生 Go `PerformSync` 后保活、`0x0A` 心跳、`0x69` 订阅、`0x32` BitStream Tick 与 `0x33` 快照 | 完成 `HandshakeAndAuthenticate` + `PerformSync` 后保活 90s（每 10s 发 `0x0A`）；查出目录中 1~3 个活跃品种 `symbol_id` 发 `0x69`，持续通过 `FrameDemuxer` 解码全部入站帧 | 90s 内收到服务端 20s 周期 `0x0A`、`0x69` 状态 0 回执、`0x33` 快照与持续 `0x32` 帧；`BitStream` 100% 完整消费到帧尾且还原价格与同刻基准一致 | 单次探针硬上限 120s；发生 `InState` 解压失败立即中止 |
| **Phase B：业务变更推送与浮盈对账** | 验证 MT4 `0x9b` 与 MT5 `0x37`（`0x13/0x1F/0x21`）结构字段，及本地浮盈重算精度 | 在活跃账户/演示账户窗口只读监听，对比同步期间自然发生的持仓/挂单变化（**严禁探针自身下单**），并同步对比短连 `Fetch` 快照与本地基于 Tick 重算的浮盈、净值、保证金 | `0x9b` 272B 与 `0x37` `0x21`/`0x1F`/`0x13` 字段偏移逐项核对闭合；直盘与交叉盘本地浮盈误差在显示精度内（≤ 0.01） | 发现未知子 Tag 或浮盈偏差超阈值时自动标记回退短连 |
| **Phase C：单连接复用与压力稳定性** | 验证 MT5 同连接复用 `0x65` 历史查询、跨小时存活、休市行为与自动降级切换 | 长连接稳定运行 30 分钟期间穿插 2 次 `0x65` 历史请求；模拟人工拔网线/读超时测试降级至短连接对冲与冷却恢复 | `0x65` 与 `0x32`/`0x37` 交错零错位；模拟断线 ≤ 5s 内无感切回短连对冲；无 goroutine 或 socket 泄漏（`-race` 通过） | 压测限单账户单连接，不触发经纪商高频建连限流 |

---

## 七、配套离线 POC 与回归证据

本规范配套的离线帧解析原型与合成回归测试位于 [`research/realtime-stream/`](../../research/realtime-stream/README.md)：

- [`mt4_stream.py`](../../research/realtime-stream/mt4_stream.py)：实现 MT4 连续流状态 `StreamState`、`0x02`/`0x0d`/`0x96` 编码与 `0x97`（14B Tick）、`0x9b`（272B 含 224B `TradeRecord` 与平仓余额更新规则）、`0x9a`/`0xab`/`0x9c` 解码。
- [`mt5_stream.py`](../../research/realtime-stream/mt5_stream.py)：实现 MT5 9 字节帧多路复用器 `FrameDemuxer`、`RollingPayload` 跨帧状态同步、零载荷心跳 `0x0A`、`0x69` 订阅、`Type 0x32` BitStream（`hdr_bits=2, max_val=3`）编解码与 `Type 0x37` Pumping 子类型路由。
- [`tests/test_realtime_stream.py`](../../research/realtime-stream/tests/test_realtime_stream.py)：7 组全合成单元测试覆盖正常往返、分片交错、高 bit 前向兼容、非法边界与未知 opcode 拒绝，离线执行全部通过。
