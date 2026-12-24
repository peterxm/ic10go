# 游戏内测试台（testbench）：mod + Go harness + VSCode

> 目标：把 [`ingame-test-plan.md`](ingame-test-plan.md) 里「编译 → 手动粘贴 → 拧旋钮 →
> 看 LED → 记表」的真机验证，变成**可脚本化、可回归、可在编辑器里一键跑**的自动化流程。
> 同时给日常 `.icg` 开发提供「把代码推到游戏里的芯片、实时看寄存器 / 栈 / 设备」的能力。

![IC10 Go 测试台：VSCode 视图 + `.icg` 编辑 + Chip State 面板](images/testbench.png)

本文既是设计文档，也是使用说明：下面的**快速上手**与**故障排查**面向使用，§1–§9 讲设计，实现分 M1–M6，见 §9。

---

## 快速上手

前置：Stationeers（本机 Proton / Steam）；BepInEx 5 + StationeersLaunchPad（随游戏装好即可）；编译 mod 需要 .NET SDK。

### 1. 装 `ic10c`
```bash
./build.sh install          # 或解压 release 里的 ic10c-* 到 PATH
ic10c -v
```

### 2. 编译并安装 mod
```bash
cd tools/ingame-testbench
dotnet build -c Release -p:StationeersDir="/path/to/Stationeers"
# 把 About/ 与 ic10go-testbench.dll 放进游戏 mods 目录：
#   …/Documents/My Games/Stationeers/mods/ic10go-testbench/
```
（Proton 下是 `…/Steam/steamapps/compatdata/544550/pfx/drive_c/users/steamuser/Documents/My Games/Stationeers/mods/`。）

### 3. 配置 `testbench.json`
`…/Documents/My Games/Stationeers/ic10go/testbench.json`：
```json
{ "host": "127.0.0.1", "port": 7800, "autoload": "testbench", "autoloadDelay": 90 }
```
`autoload` 填 `saves/` 下的存档名（留空则不自动载入）。载入在**主菜单场景出现后**才做（避免启动崩溃），`autoloadDelay` 只是最早尝试时间。

### 4. 搭测试台存档

回归场景的规范接线（`A CHIP` 为主测试芯片）：

| 端口 | 设备 | 用途 |
|---|---|---|
| `d0` | LED Display | 输出断言（全部场景） |
| `d1` | Logic Dial | 只读物理输入（旋钮 `Setting` 不可写） |
| `d2` | 备用 / 按钮 | 可空 |
| `d3` | ElectronicsPrinter | 打印机/槽位/内存协议场景（缺失时这些场景会被接线预检点名拒绝） |
| `d4` | Logic Memory | 可写数值输入（大部分场景） |
| `d5` | 另一块 IC host（`B CHIP`） | 多芯片 `db:0` 通道互相通信 |

- **不要用旋钮 / 按钮当输入**：物理输入（Dial / Button）的 `Setting` 只读，写不进去。
- 设备 host（空调等）用 `db` 控制宿主本身。

### 5. 启动游戏
mod 加载后日志出现 `[ic10go-testbench] listening on 127.0.0.1:7800`；配置了 `autoload` 会在进主菜单后自动载入测试存档，无需手动点。

### 6. 用起来
CLI：
```bash
ic10c testbench ping
ic10c testbench list
ic10c testbench push test.icg --chip "A CHIP"
ic10c testbench set d4.Setting=42 --chip "A CHIP"   # 逻辑内存做输入
ic10c testbench step 2 --chip "A CHIP"
ic10c testbench state --chip "A CHIP" --all
ic10c testbench run testdata/bench/ingame/s1_semantics.json --diff
```
VSCode（可选，`sh editors/vscode/install.sh` 后重载窗口）：左侧 **IC10** 视图 → 点 host 选中 → **Chip State** 面板；`.icg` 标题栏上传（`Ctrl+Alt+U`）、跑场景（`Ctrl+Alt+T`）。

### 7. 不接游戏先预跑
内置 VM：`ic10c run test.icg`；场景加 `--diff` 会同时跑真机与 VM 并对比。

---

## 1. 现状与可复用件

| 资产 | 位置 | 复用方式 |
|---|---|---|
| 无 patch 的游戏内导出器 | `tools/ingame-exporter/` | mod 的 csproj / `About.xml` / 编译安装流程直接照抄 |
| `build --json` 机器接口 | `docs/plugin-api.md` | `lines` + `data.loaders[]` 就是要推给芯片的内容 |
| 内置 VM | `internal/vm/` | 同一场景先在 VM 跑，再在真机跑，做差分 |
| 纯 Go ECMA-335 reader | `tools/genenums/main.go` | 抽出 `tools/dumpgameapi`，游戏更新后一键核对字段 |
| VSCode 扩展 | `editors/vscode/` | 复用 `execCli()`、输出面板、`withTempFile()`，新增 bench 客户端与视图 |
| 真机测试用例 | `docs/ingame-test-plan.md` | 直接转成场景文件，形成回归集 |

### 1.1 环境（本机已确认）

- Stationeers 由 Proton 运行：`~/.local/share/Steam/steamapps/common/Stationeers`。
- **BepInEx 5.4.23.5 + StationeersLaunchPad 0.5.1 已安装**；
  mods 目录：`.../compatdata/544550/pfx/drive_c/users/steamuser/Documents/My Games/Stationeers/mods/`。
- Proton 共用主机网络栈，mod 监听 `127.0.0.1:7800`，宿主机的 `ic10c` / VSCode **loopback 直连**。
- 需一次性安装 **.NET SDK**（本机尚无）才能编译 mod。

### 1.2 已确认的游戏 API（从 `Assembly-CSharp.dll` 读出）

真实芯片 `Assets.Scripts.Objects.Electrical.ProgrammableChip`：

| 成员 | 签名 | 用途 |
|---|---|---|
| `Execute` | `public void Execute(int)` | 单步入口（参数为指令预算；正常 tick 为 128） |
| `ReadMemory` | `public double ReadMemory(int)` | 读栈 / 内存槽 |
| `WriteMemory` / `ClearMemory` | public | 写 / 清内存 |
| `GetStackSize` | `public int` | 栈大小 |
| `SetSourceCode` / `GetSourceCode` | public | 设置 / 读取程序 |
| `get_LineNumber` | `public double` | 当前 PC / 行号 |
| `Reset` | `public void` | 复位 |
| `_Registers` | `private readonly double[]` | r0–r15 / sp / ra（反射读；`[16]` 是 sp） |
| `_Stack` | `private readonly double[]` | 512 槽栈（反射读，或用 `ReadMemory`） |
| `_StackPointerIndex` / `_ReturnAddressIndex` | private int | sp / ra 在 `_Registers` 里的**下标**（默认 16 / 17；见文末那一节） |
| `_executeIndex` | private int | 执行用 PC（反射读） |

- 全集/单步：`Assets.Scripts.Objects.Electrical.CircuitHolders` 的 `AllCircuitHolders` / `Execute()`。
- 主板：`ProgrammableChipMotherboard.InputFinished(string)` / `SetSourceCode` / `GetSourceCode`。
- 端口：`ICircuitHolder.GetLogicableFromIndex(int)` / `GetLogicableFromId` / `GetLogicBindings`。
- 暂停：`WorldManager.IsGamePaused`。

> 结论：**推代码、读寄存器 / 栈、手动单步**都有公开方法兜底，只有 `_Registers`/`_Stack`
> 需要反射。这也是本方案把「确定性单步」从高风险降为中风险的原因。

### 1.3 多人 / 权威写入相关 API（mod 0.5.4 起）

游戏把「本地是否跑模拟」放在 `GameManager.RunSimulation`：单人 / 多人主机为 `true`，纯客户端为 `false`。
客户端很多操作不是本地执行，而是把请求发给主机：

| 行为 | 客户端 API | 主机侧 | 备注 |
|---|---|---|---|
| 交互类 logic（`Open`/`Mode`/`Activate`/`Lock`/`On`/`Color`） | `NetworkClient.Interact(interactable, state)` | `RequestInteractionToServer` → `OnServer.Interact(interactable, state)` | `Device.SetLogicValue(Open)` 在客户端走 `OnServer.Interact`，而它 `if(!RunSimulation) return`，**是空操作**；必须发交互消息 |
| 普通值 logic（`Setting` 等） | `NetworkClient.SendToServer(new SetLogicFromClient{LogicId,LogicType,Value})` | 校验 `ISetable` + `CanLogicWrite` 后 `SetLogicValue` | 仅 **`ISetable` 设备**（Stacker / Transformer / Suit / LogicUnitBase …）；打印机等不实现 |
| 推芯片源码 | `ProgrammableChip.SendUpdate()` | 分片消息 `IntegratedCircuitHeader` + `IntegratedCircuitUpdate`，收齐后 `SetSourceCode` 并同步 | 客户端还要发 loader 后**等主机跑一拍**再发 runtime |
| 网络通道（`dN:<conn> ChannelM`） | **无** | 只有主机在跑仿真 | `CableNetwork` 不是 `ISetable`，上面那条 `SetLogicFromClient` 收不到，所以客户端写通道**没有原生路子**，返回 `needs-host`。纯客户端要影响通道，只能让**芯片程序**去写（芯片在主机执行）；主机（含带客户端的房主）直接本地写即可 |

mod 按 `RunSimulation` 自动分流：主机 / 单人走原来的直接调用，客户端才走上面这些网络路径。

---

## 2. 总体架构

```text
┌───────────────────────────── 宿主机（Linux） ─────────────────────────────┐
│                                                                            │
│   editors/vscode  ──(net)──┐                                               │
│                           ▼                                                │
│   ic10c testbench ──► internal/testbench ──(NDJSON/TCP 127.0.0.1:7800)     │
│        │                        │                                          │
│        └─ build --json          └─ 复用 internal/vm 做差分                  │
│                                                                            │
└──────────────────────────────────┬─────────────────────────────────────────┘
                                   │ loopback（Proton 与宿主共用网络栈）
┌──────────────────────────────────▼─────────────────────────────────────────┐
│  游戏内 mod  tools/ingame-testbench（BepInEx + LaunchPad）                 │
│   BenchServer(TcpListener, NDJSON) ──► 主线程队列 ──► 游戏 API              │
│   chip 定位 / push / set / get / state / run / watch                       │
└────────────────────────────────────────────────────────────────────────────┘
```

- **编译器永远在宿主机**（mod 不内嵌 ic10c）；mod 只负责「把编译好的行写进芯片 + 跑 + 读状态」。
- **协议是唯一契约**：三方（mod / harness / VSCode）都只说 §4 的 NDJSON。

---

## 3. 目录结构

```text
tools/ingame-testbench/          # C# mod（StationeersLaunchPad 加载；WriteTrace 用 Harmony 记录设备写）
  About/About.xml
  Ic10GoTestbench.csproj
  README.md
  TestbenchPlugin.cs             # 入口、配置(host/port/autoload/autoloadDelay)、主线程队列
  BenchServer.cs                 # TcpListener + NDJSON 编解码 + 连接管理
  BenchCommands.cs               # 命令实现（ping/chip.*/push/state/set/step/ports/pause/run/watch/world.*）
  GameApi.cs                     # 游戏 API 封装（含反射读私有字段 / 私有属性）
tools/dumpgameapi/main.go        # 从 Assembly-CSharp.dll 核对 API（-check）
internal/clr/clr.go              # 共享的 ECMA-335 reader（genenums + dumpgameapi）
internal/testbench/              # Go 客户端 + 场景模型
  client.go                      # NDJSON 客户端（请求/响应/事件）
  scenario.go                    # 场景 schema + 断言 + Runner
  client_test.go                 # 假服务器单元测试
cmd/ic10c/testbench.go           # ic10c testbench 子命令（含与 internal/vm 的差分）
editors/vscode/bench.js          # VSCode 侧客户端 + 视图 + 面板（无 npm 依赖）
editors/vscode/extension.js      # 注册命令 / 激活
editors/vscode/package.json      # commands / views / configuration 贡献点
testdata/bench/                  # 回归场景（counter / mem / ac / link + 对应 *.json）
```

---

## 4. 协议（NDJSON over TCP）

传输：TCP，UTF-8，**每行一个 JSON 对象**（`\n` 分隔）。mod 是服务端，harness / VSCode 是客户端。
地址默认 `127.0.0.1:7800`。

### 4.1 消息

```jsonc
// 连接后服务端先发（无 id）
{"event":"hello","mod":"ic10go-testbench","version":"0.5.14"}

// 请求
{"id":1,"cmd":"ping","args":{}}

// 成功
{"id":1,"ok":true,"result":{...}}

// 失败（code 稳定、不本地化）
{"id":1,"ok":false,"error":{"code":"no-chip","message":"no chip selected"}}

// 事件（无 id，仅订阅后发送）
{"event":"state","seq":42,"state":{...}}
```

### 4.2 命令

| cmd | args | result |
|---|---|---|
| `ping` | `{}` | `{version, gameVersion, paused, chips}` |
| `chip.list` | `{}` | `{chips:[{id, name, prefab, line, lines, programmable, fp?, powered?, power?, pos?{x,y,z,yaw}}]}` |
| `chip.select` | `{target:{id?|name?|index?}}` | `{chip}` |
| `push` | `{code, loaders?:[string], reset?:bool}`（`reset` 默认 `true`） | `{chip, lines, loaders, loaderOps, compileError?}`（`loaders`=运行的分块数，`loaderOps`=执行的 loader 指令数） |
| `state` | `{include?:["registers","stack","devices","program","errors"]}` | `state`（见 §4.3） |
| `set` | `{writes:[{port?,id?,conn?,logic,slot?,value}], force?:bool, pulse?:bool}` | `{applied:n}` |
| `get` | `{reads:[{port?,id?,conn?,logic,slot?}]}` | `{values:[...]}` |
| `device` | `{ids:[...]}` | `{devices:[{id,logic,slots,…}]}`（按 ReferenceId） |
| `find` | `{name?, prefab?, max?}` | `{devices:[{id,name,prefab,logic,slots,…}]}`（扫世界设备；过滤用 `Thing.CustomName`，输出全 logic + 槽位） |
| `net` | `{chip?}` | `{devices:[...]}`（**该芯片数据网络**的设备：`Device.DataCableNetwork.DataDeviceList`，即 `lb`/`lbn` 视角，接不接端口都能看） |
| `writes` | `{clear?:bool, from?:int}` | `{writes:[{seq,id,device,logic,slot,value}], count}` |
| `trace` | `{n:int}` | `{steps, hitCount, hits:[{pc,text,regs}], error?}`（逐条 `Execute(1)`，只回存储指令；芯片出错后立即停并返回 `error`，不重复执行故障指令） |
| `program` | `{}` | `{lines, code}`（芯片当前 IC10 源码） |
| `hud` | `{on?, clear?, offset?, target?:{x,y,z,label?}|{chip}|{player}|{id,label?}}` | `{on, offset, player?{x,y,z,yaw,pitch}, target?{x,y,z,label?,entity?}}`（`target.player` 可为在线玩家的 Human，也可是**离线但角色还在**的 Human 或**尸体袋**） |
| `players` | `{}` | `[{name, self, online, body?, trackable?, dist?, pos?{x,y,z}}]`（来自 `Brain.PlayerBrains`，含**离线**玩家；`body:true` = 尸体袋，`trackable` = 世界里能找到实体可被 HUD 追踪；排序：**你 → 在线 → 离线(角色在) → 尸体袋 → 无实体**，同组按名字，再按距离） |
| `run` | `{ticks:n, mode?:"step"}`（`ticks` ≤ 10000；`mode:"realtime"` 暂返回 `bad-request`） | `{ticks, requestedTicks?, line, error?}`（`ticks` 为实际执行数；芯片出错时提前停并带 `error`） |
| `step` | `{ticks:n, mode?:"step"}` (alias of `run`) | `{ticks, line}` |
| `runTo` | `{line:int, max?:int}` | `{steps, line, reached, error?}`（逐条 `Execute(1)` 直到 `LineNumber == line`，`max` 默认 20000；编辑器「运行到光标」用，一次往返替代 N 次。**芯片出错时立即停**——错误态下 `Execute` 不推进、且重跑出错指令有副作用（实测 `pop` 下溢会一直改目标寄存器）；`reached:false` 表示没走到该行。与 `trace` 一样，**只有能驱动该芯片的一方**才有效） |
| `setreg` | `{reg?:"r0".."r15"\|"sp"\|"ra", stack?:int, value:number}` | `{reg\|index?, stack?, value}`（暂停时就地改 `r0..r15`、`sp`/`ra` 或栈槽，程序下一条指令即可见）。`sp`/`ra` 写的是 `_Registers[下标]` 这个值槽（mod ≥ 0.5.10；**绝不能写 `_StackPointerIndex`/`_ReturnAddressIndex` 本身**，那会把 sp 挪到普通寄存器上） |
| `ports` | `{chip?}` | diagnostic: `Devices[]`, ids, labels, lookups |
| `reset` | `{}` | `{ok:true}` |
| `pause` | `{on:bool}` | `{paused:bool, requested:bool}` — `paused` 是**实际**状态（见下） |
| `watch` | `{on:bool, include?:[...], all?:bool}` | `{watching:bool}` |
| `world.saves` | `{}` | `{saves:[name,...]}` |
| `world.load` | `{save:name}` | `{result:"..."}`（非主菜单状态返回 `not-at-menu`，不会卡死游戏） |
| `world.state` | `{}` | `{state, world, paused}` |

> **端口操作数**分两族。**设备本身**用 `dN` / `db` / `id:<ref>`；**电缆网络通道**再加一层连接号：
> `dN:<conn>`、`db:<conn>`、`id:<ref>:<conn>`（或用请求里的 `conn` 字段）。`d1:0 Channel0`
> 读写的不是内存设备自己的逻辑，而是该设备**连接 0 那条网络**（`CableNetwork`）的通道 0 ——
> 8 条 `Channel0..7`，同一条线上的设备共享，IC10 写作 `l/s d1:0 ChannelN`。连接号含义随设备而定
> （IC 外壳 `0` = 数据口、`1` = 电源口，故 `db:1 ChannelN` 是**电源网络**的通道）。
>
> id 只到「设备」这一层：`id:<ref>` 指到设备本身，而**游戏对 id 操作数只认纯整数**
> （`id:<ref>:<conn>` 在芯片里会被 `int.TryParse` 拒掉，报 `InvalidInteger`；`s <ref> Channel0`
> 报 `IncorrectLogicType`）。要写通道只能按端口 / 连接。
>
> `pause` 回的是**实际**暂停状态：游戏的 `InputSourceCode.PauseGameToggle` 只在
> `!NetworkManager.IsClient && Clients.Count == 0`（单人 / 无客户端的房主）时才真的暂停，
> 其余情况静默无效。mod 试过切换后**回读** `WorldManager.IsGamePaused`，没变就回退
> `WorldManager.SetGamePause`，并把 `requested` 一起返回，调用方据此提示。

> `state` also carries `paused` so a UI can show Pause/Resume. Save loading uses
> `LoadHelper.LoadGame(path, station)` (the main-menu "load latest" path), not the
> `loadgame` console command; it is only safe from the main menu.

> `chip.list` 每个芯片还带 `pos`（host 的世界坐标 + `yaw`，供“去现场找这块芯片”）
> 和 `fp`（程序源码的短哈希，**重启不变**）。`fp` 归一化规则：CRLF/CR→LF、去掉末尾空白，
> 再取 SHA‑1 前 4 字节（8 位十六进制）。client 端 `ic10c testbench locate --program FILE`
> 用同一算法匹配，便于把本地 `.ic` 对到服务器上正在跑它的芯片。`pos` 需要 mod 能读到
> host 的 `Transform`；读不到就不输出该字段。
>
> `powered` / `power` 是 host 的 `Thing.Powered` / `PoweredValue`，仅作提示：**「未通电」和
> 「程序为空」是两回事**（实测有未通电但仍有 25 行程序的芯片）。芯片读出来 `lines: 0`、
> `code: ""` 时就是游戏对象本身没有源码（`ISourceCode.SourceCode` 为空），不是下载失败。
>
> 注：游戏在**加入世界时**会把 `SourceCode` 随对象下发给客户端（`ProgrammableChip.SerializeOnJoin`），
> 之后靠 `NetworkUpdateFlags |= 256` 推送。若某些芯片客户端始终读不到源码，先确认在游戏里
> 用 IC 编辑器打开它是否也显示为空。

> 端口设备用 `CircuitHousing.Devices[portIndex]`（已确认）；`ICircuitHolder.GetLogicableFromIndex`
> 返回的是 `CableNetwork`，不是物理设备。`set` 默认校验 `CanLogicWrite`，`force:true` 跳过。

错误 code：`bad-request`、`no-chip`、`no-device`、`no-player`、`unknown-logic`、`slot-unsupported`、
`loader-error`、`not-at-menu`（`world.load` 必须在主菜单）、`not-paused`（`mode:"step"` 需先暂停）、
`needs-host`（客户端写网络通道/槽位，见 §1.3）、`internal`。

### 4.3 state 结构

```jsonc
{
  "chip": {"id":3,"name":"TestChip"},
  "registers": {"r0":1,"r1":0,"ra":0,"sp":4},   // 仅 include 时出现
  "stack": {"size":512,"sp":4,"values":{"0":10,"1":20,"2":30,"3":40}},
  "pc": 12, "line": 13,
  "devices": [
    {"port":"d0","prefab":"StructureLogicDisplay","logic":{"Setting":105}},
    {"port":"d1","prefab":"StructureLogicMemory","logic":{"Setting":0},
     "channels":[                                  // 仅 IConnected 设备有
       {"port":0,"net":12240,"channels":[0,null,null,null,null,3,null,null]},
       {"port":1,"net":12334,"channels":[null,null,null,null,null,null,4,null]}
     ]}
  ],
  "program": {"lines":37,"current":13},       // current = 当前 PC 所在行（四舍五入）
  "paused": true,
  "errors": {"code":"","compilation":false,"line":-1,"lineText":""}
}
```

- `channels` 是**电缆网络通道**：设备每个数据连接（Logic Memory 有 2 个）对应一条网络，
  8 个 `Channel0..7` 值；`null` = 从没写过（quiet NaN，不是 0）。IC10 用 `dN:<conn> ChannelM` 读写。
  连接号含义随设备而定（IC 外壳 `0` = 数据口、`1` = 电源口）；通道**易失**——电缆网络增删改或退出
  世界都会清空。panel 的 DEVICES / NETWORK DEVICES 会按端口折叠出来，点击 / ⚡ 即可写（写路径同 `set`）。
- 栈默认只回 `0..sp`（外加少量上下文），避免一次传 512 个值；`--all` 可要全量。
- `registers` 里 `r0..r15` 来自 `_Registers[0..15]`；`sp`/`ra` 来自 `_Registers[16]/[17]`，
  而 16/17 是 `_StackPointerIndex` / `_ReturnAddressIndex` 的值（下标，见文末那一节）。

---

## 5. 游戏内 mod 设计

- **入口**：照抄 exporter——`OnLoaded(List<Assembly>)` + `Awake()` 兜底，`_initialized` 去重。
- **配置**：`Documents/My Games/Stationeers/ic10go/testbench.json` 的 `host` / `port` /
  `autoload`（启动后自动载入的存档名）/ `autoloadDelay`（秒，默认 90，作为最早尝试时间）。
  载入走 `LoadHelper.LoadGame(path, station)`（与主菜单「载入最新」同路径），**不是**
  `loadgame` 控制台命令（后者参数是世界 id，如 `Mars2`）。为避免在 `GameManager.Start`
  期间载入导致崩溃，会**等主菜单场景 `Base` 出现**后才载入（`autoloadDelay` 只是下限）。
- **基础 API（v1）**：只用公开 API + 反射读私有字段；`Execute(int)` 用于单步，暂停用游戏自身暂停流程。
- **设备写追踪**（v2）：唯一的 Harmony 用途——给全部 `ILogicable.SetLogicValue`
  实现挂前缀，记录每条 logic 写（`writes` 命令），用于对拍只写 logic
  （`Setting`/`Color`/`Mode`）的脚本。它也会记录**游戏自身**的写入（传感器等在
  tick 时被写），所以只在暂停下单步时用，或按目标设备 id 过滤。
- **线程**：`BenchServer` 在后台线程收请求，入队；`TestbenchPlugin.Update()` 在主线程出队执行，
  结果回写并发回。所有游戏 API 只在主线程调用。
- **chip 定位**：遍历 `CircuitHolders.AllCircuitHolders`（`ICircuitHolder`），拿 `ProgrammableChip`；
  名字用挂载的 `CircuitHousing` / `Thing` 的昵称或预制体名。`chip.select` 设默认。
- **push**：`Reset()`（`reset:false` 时跳过）→ `SetSourceCode(code)` → 先逐个跑 `loaders`
  （逐条 `Execute(1)`，按 PC 回绕/越过源码/错误判定结束，并设安全预算兜底）→ 再写 runtime。
  **客户端（`!RunSimulation`）**：改为 `SetSourceCode` + `ProgrammableChip.SendUpdate()` 把源码分片发给主机；
  loader 先发、等约 0.8s（延迟动作调度，不阻塞主线程）让主机跑一拍，再发 runtime
  （`SetSourceCode` 只复位代码、保留内存，数据段得以留存）。
- **set/get**：`GetLogicableFromIndex(port)` → 按 logic 名读 / 写；logic 名到 `LogicType`
  用内置表（与编译器同一份枚举）。槽位走 `slot` 参数。设备可来自端口，也可按 `ReferenceId`
  （`id`）——见 `device`/`find`/`net`。
- **set（多人客户端）**：交互类 logic → `NetworkClient.Interact`；普通值（`ISetable`）→
  `SetLogicFromClient`；主机 / 单人直接 `SetLogicValue`。
- **state**：反射读 `_Registers` / `_Stack` / `_StackPointerIndex` / `_ReturnAddressIndex`，
  `get_LineNumber()`，`GetSourceCode()`；设备值经 `ICircuitHolder.GetLogicBindings()` 或逐端口读。
- **run**：`mode:"step"` 时确认 `WorldManager.IsGamePaused`，循环 `chip.Execute(128)` N 次；
  `mode:"realtime"` 时确保未暂停，按 tick 计数等待。
- **watch**：在 `Update()` 里按节流周期发 `state` 事件。

---

## 6. Go harness 设计（`ic10c testbench`）

```text
ic10c testbench list                       # 列出芯片（含位置 pos 与程序指纹 fp）
ic10c testbench players                    # 列出玩家（在线/离线，按到你的距离，标出自己）
ic10c testbench ping                        # 连接自检
ic10c testbench server|serverlist|netdump   # 当前网络会话 / 服务器列表 / 网络诊断转储
ic10c testbench locate [--chip NAME]        # 这块芯片在哪（世界坐标）
ic10c testbench locate --program <file.ic>  # 哪块芯片在跑这份程序（按源码指纹匹配）
ic10c testbench locate --at X Y Z [--range N]  # 按坐标找：精确（四舍五入，忽略小数）+ N 格内的大致位置
ic10c testbench hud [on|off|clear|X Y Z]    # 游戏内 HUD：自身坐标/朝向 + 追踪目标（--chip 追踪芯片；--player 追踪玩家；--offset 校准朝向）
ic10c testbench program [--chip N]          # 打印芯片当前 IC10 源码（可重定向到文件）
ic10c testbench push <file.icg> [--chip N] [--as NAME] [--stable-ins] [--nan-safe]  # 编译 + 上传
ic10c testbench state [--chip N] [--all] [--json]
ic10c testbench set d1.Setting=10 [...]      # 设置输入；也可按 ReferenceId：id:7030.Setting=2
                                             # 槽位写：dN.slot[i].On=1 / db.slot[i].Open=1 / id:N.slot[i].Mode=1
                                             # --force 跳过只读校验；--pulse 先写 0 再写值，触发瞬态逻辑
ic10c testbench stackids --slot 3=NAME       # 把宿主栈里的设备 id 按名字/值解析出来
ic10c testbench step [N]                     # 推进芯片 N 个 tick（自动暂停，结束后恢复）
ic10c testbench trace [N]                    # 逐条执行 N 条指令并返回存储指令命中
ic10c testbench runto --line N               # 运行到指定 IC10 行（逐条，自动暂停）
ic10c testbench setreg --reg r3=5 ...        # 就地改寄存器/栈（--reg 或 --stack）
ic10c testbench ports                        # 诊断：端口/设备接线映射
ic10c testbench devices [--name F]           # 列出设备（id/预制体/名字/Setting），区分同名
ic10c testbench device --ids 1,2             # 按 ReferenceId 读设备（readById），接不接端口都行
ic10c testbench net [--chip N]               # 该芯片数据网络上的设备（lb/lbn 视角，无需接线）
ic10c testbench find [--name F] [--prefab P] # 扫描世界设备（类似 lb/lbn）
ic10c testbench pause [on|off]               # 暂停 / 恢复游戏（确定性）
ic10c testbench saves                        # 列出存档（协议命令 world.saves）
ic10c testbench load <name>                  # 载入存档（LoadHelper.LoadGame；仅主菜单安全）
ic10c testbench world                        # 游戏状态 / 当前世界 / 暂停
ic10c testbench run <scenario.json> [--diff] # 跑场景并断言（会先暂停，结束后恢复运行前状态）
ic10c testbench watch [--json]               # 持续打印 state 事件
```

> **暂停状态会恢复**：`run` / `step` / `trace` / `runto` 为保证确定性会先暂停世界，
> 结束后恢复运行前的暂停状态（如果运行前本来就是暂停则保持暂停）。`step` / `trace` / `runto`
> 的协议 `step`/`run mode:"step"` 在未暂停时会返回 `not-paused`；CLI 已自动暂停。

连接地址：`--addr 127.0.0.1:7800` 或环境变量 `IC10_BENCH_ADDR`。

### 6.0 游戏内 HUD（定位）

mod ≥ 0.3.0 在屏幕左上角画一个小面板：自身 **X / Y / Z** 与 **朝向 / 俯仰**；设了目标时再显示**目标名（过长会省略号截断）、距离、方向词（正前/右前/…）和一个指向目标的罗盘箭头**，三者各占一行（芯片名很长也不会把距离/方向挤出面板）。它就是为“跟着箭头走到刚 `locate` 出来的那块芯片”准备的：

- 开关 `F8`，清目标 `F9`。
- 设目标：`ic10c testbench hud --chip 118`（用该 host 的世界坐标）或 `ic10c testbench hud 669 192 -627`（直接给坐标）；`hud off` / `hud clear` / `hud`（查状态）。
- 朝向与游戏内罗盘一致：`CameraController.CurrentCamera.transform.eulerAngles.y + 180`（这就是 StationeersUIMod 的 `HeadingDeg` 公式，用的也是它的 `CurrentCamera`；不要用 `Camera.main`，可能命中对着角色脸的人像相机）。若你的 HUD 用别的零度，`ic10c testbench hud --offset N` 可现场校准（只影响**朝向数字**，不影响箭头）。
- **箭头是纯几何的**：由摄像机的世界朝向与目标方向算相对角，**不含**罗盘那 +180（否则箭头会正好指反 180°、提示“正前”却越走越远）。所以 `--offset` 无论怎么调，箭头方向都不变。
- VSCode：在「IC10 测试台」树里**右键一块 host → Track in Game**，等价于 `hud --chip`；标题栏 **More Testbench Actions（⋯）** 菜单里的 **Find Hosts by Position** 输入 `X Y Z`（+可选半径）即可按坐标找芯片（精确=四舍五入忽略小数，大致=半径内的按距离排序）。
- 只画在**运行 mod 的那个进程**上，且仅在进入世界后出现（主菜单不画）。若 mod 跑在无头服务端，客户端看不到这个面板。

### 6.1 场景文件（JSON）

```jsonc
{
  "program": "rel.icg",
  "args": ["--rel-jump"],              // 传给 ic10c build
  "chip": "TestChip",                  // 可选：选择芯片
  "ports": {"d0":"LED","d1":"Dial"},   // 可选：喂给 VM 差分
  "reset": true,
  "cases": [
    {
      "name": "knob 0..2",
      "set": {"d1.Setting": 0},
      "run": 5,
      "expect": {"d0.Setting": 105},
      "expectReg": {"r0": 105}         // 可选
    }
  ]
}
```

### 6.2 差分（真机 vs VM）

`--diff`：同一份编译产物 + 同一 `ports` 映射，在 `internal/vm` 里跑相同 `set/run`，
逐 case 比较：真机与 VM 的通过/失败、失败详情（含 `expect` 容差与 `expectReg`）、以及按
场景 `ports` 过滤后的设备写入序列。比较前会按设备/逻辑/槽位折叠“值未变化”的重复写
（游戏 store 路径不会重复写同值，而 VM 的 `OnWrite` 记录每条 store 指令）；这样不会把
无状态变化的重复写误报成差异。用途：

1. 验证真机与 VM 语义一致（发现 VM 偏差）；
2. 验证优化不改变行为（回归安全网）。

### 6.3 退出码

`0` 真机断言全部通过且 `--diff` 与 VM 完全一致；`1` 有断言失败、VM 失败或真机/VM 差异；
`2` 连接 / 编译 / IO / 接线预检失败。输出人读摘要 + `--json` 机器格式（`--diff` 时保留
顶层 `cases/passed/failed/envFailed`，并附加 `vm`、`diff` 与 `vmError?`）。

---

## 7. VSCode 扩展设计（易用 + 美观）

目标：**零 npm 依赖**（与仓库现状一致，用内置 `net`），观感完全用 VS Code 原生主题变量，
在浅色 / 深色 / 高对比下都好看。

### 7.1 信息架构

```text
Activity Bar「IC10」
└─ Testbench 视图（TreeView）
   ├─ ● Connected  127.0.0.1:7800          （绿=已连接，灰=断开；点击连接/断开）
   ├─ TestChip        d0 LED · d1 Dial     （选中芯片）
   │  ├─ Registers    r0..r15, ra, sp
   │  ├─ Stack        sp 高亮，0..sp
   │  └─ Devices      d0.Setting = 105
   └─ LED             d0                     （同网络其它可逻辑设备，可选）
```

- 状态栏项（右下）：`$(circuit-board) IC10: TestChip`，已连接绿色；点击弹 QuickPick
  （Connect / Push / Open Panel / Refresh）。
- 编辑器标题栏（`.icg`）：`$(cloud-upload)` 上传、`$(cloud-download)` 下载芯片源码、`$(beaker)` 跑测试台。
- 图标统一用 codicon（`$(circuit-board)`/`$(symbol-number)`/`$(database)`/`$(server-process)`），
  颜色用 `ThemeIcon` + `ThemeColor`（`testing.iconPassed` / `charts.orange` / `descriptionForeground`）。

### 7.2 命令

> 视图标题栏只保留 **Upload / Download / Refresh / Open Panel / More Testbench Actions（⋯）**；
> 其余操作集中在 **More Testbench Actions** 分组 QuickPick 菜单与命令面板中（下表“入口”里的
> “视图标题”泛指该菜单及其快捷入口）。

| 命令 | 标题 | 入口 |
|---|---|---|
| `icg.bench.connect` | IC10: Connect to Game | 视图 / 状态栏 |
| `icg.bench.disconnect` | IC10: Disconnect | 视图 |
| `icg.bench.push` | IC10: Upload to Game | 标题栏、`Ctrl+Alt+U` |
| `icg.bench.pushAndBreak` | IC10: Upload and Pause at First Line | 标题栏 `$(debug-alt)`（上传 → 暂停世界 → 复位 → PC 停在第一行，便于从头单步） |
| `icg.bench.pull` | IC10: Download from Game | 标题栏、`Ctrl+Alt+D`（读 `program`，可反编译为 `.icg`） |
| `icg.bench.refresh` | IC10: Refresh State | 视图标题 |
| `icg.bench.watch` | IC10: Toggle Live Updates | 视图标题 |
| `icg.bench.runScenario` | IC10: Run Testbench | 标题栏、`Ctrl+Alt+T` |
| `icg.bench.openPanel` | IC10: Open Chip Panel | 状态栏 / 命令面板 |
| `icg.bench.pause` | IC10: Pause / Resume Game | 视图标题、面板按钮 |
| `icg.bench.step` | IC10: Step One Tick | 视图标题、面板按钮、执行行 CodeLens / 行号旁 ▶、`F10`（先暂停） |
| `icg.bench.stepIns` | IC10: Step One Instruction | 执行行 CodeLens / 行号旁 ▶、`F11`（mod 的 `trace`，逐条 `Execute(1)`） |
| `icg.bench.runTicks` | IC10: Run Ticks | 视图标题、面板按钮（先暂停；tick 数见 `icg.bench.runTicks`） |
| `icg.bench.runToLine` | IC10: Run to Cursor | `Ctrl+F10`、编辑器右键（把光标所在源码行经 `lineMap` 反查成 IC10 行 → mod `runTo` 一次往返跑到那儿；先暂停；和 `trace` 一样只有在能真正驱动芯片的地方才有效——**多人在客户端上驱动不了宿主芯片**；文档没有行映射时提示先上传/拉取） |
| `icg.bench.setValue` | IC10: Change Watch Value | 点击树/面板里的变量、寄存器或栈槽（弹输入框 → mod `setreg` 就地改值，暂停下的芯片会保留） |
| `icg.bench.reset` | IC10: Reset Chip | 视图标题、面板按钮 |
| `icg.bench.ports` | IC10: Show Port Wiring | 视图标题（`ports` 诊断 → 接线表） |
| `icg.bench.writes` | IC10: Show Device Writes | 视图标题（`writes` trace → 写序列表；清空 + 单步 = 单 tick 写入；设为基线可比差异） |
| `icg.bench.compare` | IC10: Compare Chips | 视图标题（全部芯片并排：行号 / 寄存器 / sp / 设备；变化的寄存器高亮、只看差异、点列头选中） |
| `icg.bench.exportStack` | IC10: Export Stack as Loader | 视图标题（栈 → `put db`/`poke` loader，分段 ≤128 行） |
| `icg.bench.loadSave` | IC10: Load Save | 视图标题（快速选择存档） |
| `icg.bench.selectChip` | IC10: Select Chip | 树（点击某块 host） |
| `icg.bench.track` | IC10: Track in Game (HUD compass) | 树（右键 host 或设备行）→ `hud --chip` / `hud --id`；面板每张设备卡的 **📍** 走同一条路 |
| `icg.bench.actions` | IC10: More Testbench Actions | 视图标题栏 `⋯`：按连接/上传/执行/检查/定位/服务器分组的统一操作菜单 |
| `icg.bench.trackPlayer` | IC10: Track a Player | More Testbench Actions：列出玩家（按距离）→ 选中后 `hud --player`，罗盘实时指向该玩家 |
| `icg.bench.findAt` | IC10: Find Hosts by Position | More Testbench Actions 🔍：输入 `X Y Z`（+可选半径）→ QuickPick（精确忽略小数 / 大致按距离），选中即切芯片 |
| `icg.bench.filterNear` / `clearNear` | IC10: Only Hosts Near Me (±4) / Show All | More Testbench Actions 漏斗：只显示玩家 ±4 格内的 host（空心/实心图标切换） |
| `icg.bench.setDevice` | IC10: Set Device Value | 树 / 面板（点击某个 logic 值，端口或网络设备都行） |
| `icg.bench.devices` | IC10: Find Devices | 视图标题 / 面板（`find` → 设备表） |
| `icg.bench.queryIds` | IC10: Look up ReferenceIds in File | 视图标题 / 面板（扫描当前 `.icg` 里 `readById`/`writeById` 用到的 ReferenceId） |

> 编辑器键位（`.icg` / `.ic10` 内）：**`F11`** 单步 1 指令、**`F10`** 单步 1 tick、**`F5`** 运行 N tick、**`F6`** 暂停/恢复、**`Ctrl+F10`** 运行到光标。`Run` / `Step` 的步进数见 `icg.bench.runTicks`。

### 7.3 Webview「Chip State」面板

- 顶栏：芯片名 + 连接圆点 + `Pause | Step | Ins | Run | Reset | Watch | Refresh`（`Pause` 在暂停时变 `Resume`；`Run` 显示 `icg.bench.runTicks`；`Ins` 单步一条指令）。`Step` / `Run` 会先暂停世界，保证单步确定性。
- 标签页：**Overview | Devices | Network**（带数量徽标）；过滤框位于标签栏右侧，按端口/设备名/预制体/逻辑名筛选信号与设备卡片。
- **Registers**：网格（r0–r15 / ra / sp），等宽数字；值变化时短暂高亮（绿色淡出）。**点任一格可改值**（`setreg`；暂停下的芯片会保留），鼠标悬停有提示；`sp`/`ra` 写的是 `_Registers` 里对应的值槽（mod ≥ 0.5.10）。
- **Watch（变量）**：把 `.icg` 源码变量显示成 `名字 = 值 (寄存器·类型)` —— IC10 里寄存器是**复用**的，只看 `r0..r15` 读不出哪个是哪个。数据来自编译器 `build --json` 的调试表 **`vars`**（每条源码行上活跃的用户变量 → 物理寄存器），随上传记录；溢出到栈的变量不列。重新打开窗口后映射会持久化，对**已经在跑**的程序按源码**指纹**自动补全（不必重推）。原始 IC10 没有变量，回退成解析程序里已有的 `alias NAME rN`。面板里是 `Watch` 表，树里是「变量」分组。**点一行即改该变量当前所在的寄存器值**（`setreg`），和寄存器/栈格同一套交互。
- **Stack**：默认**折叠**（`<details>`），展开后显示全部 512 槽，`sp` 行加色条。**点槽位可改值**。
- **Devices / Network**：设备与网络设备分页显示；每个设备一张**可折叠卡片**（`db` + `d0..d5`，空端口灰显 `empty`），带绑定标签与该设备的 logic 数量；展开看全部 logic，避免 `db` 那种几十条一次铺开。点击树里的 logic 可改输入；**面板里 logic 行同样可点击改值，行末 `⚡` 脉冲（写 0 再写 1）**。
- **追踪设备**：每张设备卡（DEVICES 与 NETWORK DEVICES）右上角有 **📍**，点了游戏内罗盘就指向该设备 —— 按 ReferenceId（`hud {id}`）解析，且 mod 追踪的是**实体本身**（`SetEntity`），所以装在漫游车上的设备罗盘会跟着走。没有 id 的条目（旧版 mod 的端口设备）不显示这个按钮。树里的设备项右键同样有「追踪」。
- **Network Devices**：`d0..d5` 下方列出**当前选中芯片的数据网络**上的设备（mod 的 `net`，即 `lb`/`lbn` 视角，**接不接端口都能看/改**）。每台一张可折叠卡片，显示完整 logic + 槽位（`Occupied`/`Quantity`/`Class`/…）；点击值可改、行末 `⚡` 脉冲，与端口设备同一套交互（多人客户端下写入自动走主机权威路径）。在左边树里切换芯片会一并刷新。
- **通道**：`IConnected` 设备（如 Logic Memory）每个**数据连接**折叠出一组「通道」——8 个 `Channel0..7`，同一根电缆上共享。行可点击改值、行末 `⚡` 脉冲；写路径同 `set`（端口设备用 `dN:<conn>`，网络设备用 `id:<ref>:<conn>`，见 §4.2 注）。客户端写通道会返回 `needs-host`（§1.3）。
- **Program**：当前行 + `line/total`。
- **预制体名**：设备的 `PrefabHash` / `NameHash` / `OccupantHash` 值旁标注对应预制体名（反查表由 ic10c 通过 `ic10/prefabs` 请求提供）；点击名字可复制 `hash("Name")`。
- **执行行高亮 + 单步控件**：上传时记住 `build --json` 的 `lineMap`（IC10 行 → `.icg` 源码行），随 `state.line` 在 `.icg` 编辑器里高亮当前行（按指令近似），并在该行给出 **CodeLens**（`▶ 单步 1 指令` / `⏭ 1 tick` / `▶▶ 运行 N tick`）与行号旁的 **▶** 装饰；单步后自动滚到该行。`pull` 下来的原始 IC10 用身份映射，也能用。可关（`icg.bench.highlightLine`）。
- **多芯片对比**：`icg.bench.compare` 打开并排面板，每块芯片一列（行号 / `program.lines` / 寄存器 / `sp` / 设备 logic / 报错），变化的寄存器高亮、可「只看差异」、点列头选中该芯片；`Live` 定时刷新；多芯片走 `bus` 时一起看。
- **状态记忆**：选中的芯片与 `watch` 开关写入 `workspaceState`（`icg.bench.sel` / `icg.bench.watching`），重载窗口后自动恢复。
- 全部用 `var(--vscode-*)` 变量、`--vscode-editorWidget-border` 描边、`--vscode-textCodeBlock-background`
  底色，无第三方 CSS；禁用内联脚本，`webview.cspSource` 白名单。

### 7.4 配置

| 设置 | 默认 | 说明 |
|---|---|---|
| `icg.bench.host` | `127.0.0.1` | mod 地址 |
| `icg.bench.port` | `7800` | mod 端口 |
| `icg.bench.autoConnect` | `true` | 激活时自动连 |
| `icg.bench.refreshInterval` | `0` | 自动刷新毫秒（0=手动） |
| `icg.bench.watchOnOpen` | `false` | 打开面板即开实时 |
| `icg.bench.runTicks` | `10` | `Step`/`Run` 之外的 tick 步进数（每 tick 128 条指令） |
| `icg.bench.highlightLine` | `true` | 上传后在 `.icg` 里高亮芯片当前执行行（按指令近似，用 `lineMap`） |

### 7.5 交互细节（易用性）

- 未连接时视图显示一个 `$(plug)` 项，点击即连；**已连接时点击该项弹出菜单**（重新连接 / 断开连接 / 打开芯片状态面板 / 刷新）。连接失败给出可点击「重试 / 查看设置」。
- `push` 成功用 `setStatusBarMessage` 显示 `✓ 37/128 lines`；编译失败复用现有诊断路径。
- `runScenario` 结果用 Webview 报告（每 case ✓/✗ + 期望/实际）。
- 所有错误走已有的 `IC10 Go` 输出面板。
- `Pause` 按钮走游戏自身暂停流程，恢复后输入/光标正常，不用再按 F1。`pause` 现在返回**实际**状态：被游戏拒绝时（联机客户端）扩展会提示「无法暂停」，而不是显示成已暂停。
- `Step` / `Run` 在未暂停时先 `pause {on:true}`（**保持暂停**便于连续单步），再 `run {ticks}`；`run` 返回当前 `line` 与芯片 `error`。`Reset` 调 `reset`（保留栈）。`Step` 的「1 指令」走 mod 的 `trace`。
- 「上传并暂停在第一行」（`pushAndBreak`）：光上传不暂停的话，芯片会立刻跑回 `for{}` 循环，单步控件永远不落在入口 —— 这条命令上传后自动**暂停 + 复位**，PC 停在第一行。
- `writes` 面板「设为基线」记录当前每个目标 `(device,logic,slot)` 的值，之后刷新会标出差异并汇总变化数，可勾「只看变化」。
- `exportStack` 读 `state.stack`，按所选范围（数据段 / `0..sp` / 非零 / 全部）生成 **loader 形式**的 `put db <槽> <值>`（上次上传用的是 `access=stack` 时改用 `poke`），每 ≤128 行一段；首段进剪贴板、每段开一个新编辑器。
- 「Load Save」从 `world.saves` 快速选择并调用 `LoadHelper.LoadGame`；mod 侧 `autoload` 可启动即进存档。

---

## 8. 版本兼容策略

- 游戏更新后用 `tools/dumpgameapi` 重新核对 `ProgrammableChip` / `ProgrammableChipMotherboard` /
  `CircuitHolders` 的字段与方法；名称变化在编译期或启动期立刻暴露。
- mod 启动时把关键 API 探测结果写日志；`ping.result` 带 `gameVersion`，harness 可据此告警。
- 反射读私有字段集中在 `GameApi.cs`，出问题只改一处。

---

## 9. 里程碑与进展

| 里程碑 | 内容 | 状态 |
|---|---|---|
| **M1 探针** | `dumpgameapi`；mod 起服务 + `ping`/`chip.list`/`push`/`state` | ✅ |
| **M2 完整 state** | 寄存器 / 栈 / PC / 错误 / 设备（含 `db` 宿主） | ✅ 真机验证 |
| **M3 Harness** | 场景 schema + `testbench run` + `internal/vm` 差分 | ✅（差分按 tick/yield 建模） |
| **M4 VSCode** | 命令 + 状态栏 + TreeView + Webview 面板 + 配置 | ✅ |
| **M5 增强** | 暂停下单步（`Execute`）、`pause`、`world.*`（列存档/载入/autoload） | ✅ |
| **M6 待办** | 多芯片场景文件（一个 scenario 驱动多块芯片）、场景自动 spawn | ⏳ |
| **M7 多人** | 客户端权威写入（交互 / `ISetable`）、芯片代码同步上传、`net`/`find`/`device` 与面板 Network Devices | ✅ 专用服务器验证 |
| **M8 调试体验** | `runTo`（运行到光标：一次往返替代逐条单步，能驱动芯片的一方才有效）、`setreg`（暂停下就地改变量/寄存器/栈值）；`stackids`（把宿主栈里的设备 id 按名字解析成 `--stack-id`，客户端可用因为走 `find`） | ✅ 已实现并真机复验（mod 0.5.8+ / 扩展 0.7.69+） |

---

## 10. 风险

| 风险 | 级别 | 缓解 |
|---|---|---|
| 暂停时游戏仍自行 tick，单步重复执行 | 中 | 先只做 `set/run/read`；M5 用 Harmony 门控 |
| 私有字段名随游戏更新变化 | 低 | `dumpgameapi` + `GameApi.cs` 单点 |
| 设备 logic 名 → enum 映射不全 | 低 | 复用 `internal/builtin` 同一份表 |
| mod 在 Proton 下绑定失败 | 低 | 配置可改 host/port；回退写文件模式 |
| 用固定存档，场景不可移植 | 低 | v1 明确接受；M5 再 spawn |
| 编译 mod 需 .NET SDK | 低 | 一次性 `dotnet-install.sh`（走代理） |

---

## 11. 真机验证记录（2026-09-26）

> **2026-12-24 复验（游戏 `0.2.6437.27829`，mod `0.5.14`）**：`WriteTrace` 脚本写入可见且
> 去重（`d4.Setting=43` → 单条 write）；`state` 含 `paused`/`program.current` 与一致 `errors`；
> `world.load` 在世界中返回 `not-at-menu` 不再卡死；`trace` 遇芯片错误停止并返回 `error`；
> `step` 自动暂停并恢复原状态。回归场景 13 通过 / 0 断言失败 / 8 因当前测试存档 `d3` 是
> LogicMemory（场景要求 ElectronicsPrinter）被接线预检拒绝；`s64` 的 loader 也因此报 `IncorrectLogicType`。

在本机 Proton（BepInEx 5.4.23.5 + StationeersLaunchPad 0.5.1，游戏 `0.2.6428.27798`）
上用两个 IC 封装（`A CHIP` / `B CHIP`，d0=LED、d1=Logic Dial、d5 互连）验证：

| 项 | 结果 |
|---|---|
| mod 加载 / 监听 127.0.0.1:7800（Proton 共用主机网络） | ✅ |
| `ping` / `chip.list` / `state`（寄存器/栈/PC/设备） | ✅ |
| 从封装取芯片：`CircuitHousing.Devices[port]`（`GetLogicableFromIndex` 返回 `CableNetwork`，不可用） | ✅ |
| `push` 单芯片（`testdata/bench/counter.icg`） | ✅ |
| `pause on` + `set d0.Setting=100` + `step N` + 读回（100→110） | ✅ |
| 场景 `run` 断言成功；`--diff` 与 VM 一致（VM 已按 tick/yield 建模） | ✅ |
| 多芯片：`push --as A/--as B`，A↔B 走 d5 通道，锁步 8 tick 后 B 的 LED = 7 | ✅ |
| `WorldManager.SetGamePause(true)` 确实停住逻辑 | ✅ |
| 可写输入 `Logic Memory`（现 A CHIP `d4`，早期在 `d3`）：`set d4.Setting=42` 读回 42，程序镜像到 d0 | ✅ |
| 设备 host（空调）：`db` 伪端口读到空调自身逻辑，`set db.On=1` 生效 | ✅ |

### 11.1 机台接线要求（场景 `ports` 声明）

`testbench run` 现在会**先核对接线**：把芯片上实际接的设备与场景里 `ports` 声明的角色比对，
不一致就报一条点名到端口的错误并以 **exit 2** 结束（`--allow-rig-drift` 可跳过）。
角色匹配规则是"设备 prefab 名里包含角色名"（`ElectronicsPrinter` → `StructureElectronicsPrinter`），
`spare`/`any` 之类的非设备角色跳过。

按 `testdata/bench/**/*.json` 的声明，`A CHIP` 需要：

| 端口 | 设备 | 依赖它的场景数 |
|---|---|---|
| `d0` | LED（`StructureConsoleLED1x3`） | 24（全部） |
| `d1` | Logic Dial（`StructureLogicDial`） | 4 |
| `d3` | **ElectronicsPrinter**（`StructureElectronicsPrinter`） | 8（`s23/s25/s61/s62/s63/s63_plain/s64/s64_plain`） |
| `d4` | Logic Memory（`StructureLogicMemory`） | 16 |

> ⚠ **`d3` 必须是 ElectronicsPrinter。** 2026-10-14 复核时本机 `d3` 是"逻辑内存 B"，
> 于是那 8 个场景全部失败 —— 以前表现为 7 条"断言失败"+1 条杂错，看起来像编译器回归
> （见 `docs/review-2026-10-14.md` §1.2）；加了预检后只剩一条点名的接线错误。
> 复核那轮的结果是 **16 通过 / 0 断言失败 / 8 接线错误**。
| `state` 全量栈（`all:true`）：512 槽 | ✅ |
| 暂停恢复可操作性：改用 `InputSourceCode.PauseGameToggle`（反射），不再直接写 `IsGamePaused` | ✅（用户确认） |
| 自动载入存档：`autoload`+`autoloadDelay`，门控在主菜单场景 `Base` 之后走 `LoadHelper.LoadGame`，真机免手动进存档 | ✅ |
| 芯片放在槽位里的 host（AdvancedSuit/HardSuit）：从 `ChipSlot.Occupant` 解析，`state`/`push` 可用（`Slot.Get()` 有歧义） | ✅ |
| 固定端口绑定（宇航服/平板）：`GetLogicableFromIndex` 返回绑定设备（`db`/`d0..d5` = SUIT/HELMET/BACKPACK/…），不再误用 `Devices[]` 顺序；`state` 带 `binding` 标签 | ✅ |
| `ingame-test-plan.md` §1/2.1/2.3/2.5/3.1/3.2/4.1/4.3 转为可跑场景（`testdata/bench/ingame/`，数值输入用 Logic Memory `d4`，打印机栈指令用 `d3`，另有 `printer.*` 构建器用例），真机 + VM 全通过（9/9） | ✅ |
| 场景 `mem.json`（memory→LED，两个 case）+ `--diff` | ✅ 真机与 VM 都通过 |
| 按钮 `Logic Button`（d2）：`Setting` 只读，随物理按下变化 | 只读（观察用） |

**多人验证（2026-10-06，专用服务器 `CN MOMO GAMES`，客户端）**

| 项 | 结果 |
|---|---|
| `net --chip 打印机momo` 列出该芯片数据网络 23 台设备（7 台打印机 + 堆垛机 + 灯 + 宿主） | ✅ |
| 客户端 `push` 4 行测试程序 → 主机执行（Autolathe A `Open 0→1`、`Reagents 327→0`） | ✅ |
| 客户端 `push` 恢复备份 → 回到 `122 lines fp=42974d46` | ✅ |
| 客户端 `set id:264519.Open=1` → `Electronics A` `Open=1`、`Reagents 482→88`（交互通道生效） | ✅ |
| 单人 `set id:1228.Open=1` → `Open=1` 保持、`Reagents 998→0` | ✅ |

**已知限制**

- **物理输入设备不能用 `set` 驱动**：Logic Dial 的 `Setting`、Logic Button 的 `Setting`
  由物理旋钮/按键决定，写入不报错但读回不变。测试输入请用 **Logic Memory**（`Setting` r/w，
  已真机验证）、**Logic Switch**，或芯片间 **bus 通道**（见 `testdata/bench/link.icg`）。
  LED 等输出设备的 `Setting` 写入正常。`set --force` 可跳过 `CanLogicWrite` 校验。
- `state.registers` 里 `r0..r15` 来自 `_Registers[0..15]`；`sp`/`ra` 来自
  `_Registers[_StackPointerIndex]` / `[_ReturnAddressIndex]`（默认下标 16/17）。2026-10-12 真机复核
  确认了下标模型，也确认了「不能写下标字段」这个坑（见文末那一节）。
- **设备 host**（如空调）：程序用 `db` 控制宿主本身。`state` 会列出 `db` 设备；`set db.On=1`
  等生效。给设备 host 推送带 `data` 表的程序要用 `--data-access stack`。
- **暂停/恢复**走游戏自己的 `InputSourceCode.PauseGameToggle(bool)`（社区 IC10 编辑器同款），
  避免只写 `WorldManager.IsGamePaused` 导致恢复后输入卡死。
- **多芯片**：`chip.list` 返回全部 host；`push --as` 选编译块；多芯片场景文件尚未实现。

**网络通道（2026-10-11，本机 host；开关 / 灯两块芯片共用一块 Logic Memory）**

| 项 | 结果 |
|---|---|
| `state.devices[].channels`：Logic Memory `d1` 两个连接（net 12240 / 12334）各 8 个通道 | ✅ |
| 面板 DEVICES 与 NETWORK DEVICES 折叠出「通道」并显示实时值（没写过 = `–`） | ✅ |
| `set d1:0.Channel2=5`、`set d1:1.Channel3=7`、`set id:12327:0.Channel4=9` 写入读回一致 | ✅ |
| 端到端：暂停 → `set d1:0.Channel0=1` → 单步灯芯片 8 tick → `r0=1`、灯 `On=1` | ✅ |
| 芯片程序写通道**只能按端口**：`writeById(12327, LogicType.Channel0, v)` → `s 12327 Channel0` 报 `IncorrectLogicType`；手写 `12327:0` 报 `InvalidInteger` | 只能 `dN:conn` / `db:conn` |
| `db.channel[0][0]`（`s db:0 Channel0`）同样跨芯片共享 —— 不必拿内存当网络入口 | ✅ |
| 两块芯片各在自己的**电力**分网、中间隔 `变压器(小型)`：逻辑仍通（变压器只隔电力） | ✅ |
| 客户端写通道无原生路子（`CableNetwork` 不是 `ISetable`） | 返回 `needs-host` |

---

## 故障排查 / Troubleshooting

| 现象 | 原因 | 处理 |
|---|---|---|
| `connection refused`（CLI）/ 面板 Not connected | mod 未加载、地址/端口不对、游戏没起 | 看 `Player.log` 是否有 `[ic10go-testbench] listening`；默认 `127.0.0.1:7800`，用 `--addr` / `IC10_BENCH_ADDR` 或 `testbench.json` 对齐；确认 BepInEx + LaunchPad 已启用该 mod |
| `no-chip` / `selected holder is not a ProgrammableChip` | 选中的 host 没插芯片，或选错 host | `ic10c testbench list` 看 `programmable`；`state --chip NAME`；VSCode 里点正确 host。**游戏重启后 ReferenceId 会变**，新扩展会自动重选 |
| `Setting is not writable` | 拿物理输入（旋钮 / 按钮）当输入 | 换 **Logic Memory / Logic Switch**，或芯片间 **bus 通道**；必要时 `set --force`（但设备可能仍覆盖） |
| 写 `Activate`（喷气背包）无反应 | 游戏没把 `Activate` 接到 `JetPackActivate` | 用 `On` 控制使能；飞行状态用只读 `probe` 观察；游戏内 `s d1 Activate` 同样无效 |
| 自动载入没发生 | `autoload` 名字/路径不对，或还没到主菜单场景 | 看日志 `autoload waiting (scene=Splash)` → 到 `Base` 才载入；`autoloadDelay` 只是最早时间；存档要在 `saves/<name>/` |
| 自动载入时游戏崩溃 | 太早载入（`GameManager.Start` 期间） | 确认跑的是当前 mod（等 `Base` 场景才载入）；把 `autoloadDelay` 调大 |
| 场景 case 失败、差一 tick | `run N` 的第一 tick 常被循环开头的 `yield` 吃掉 | 用 `--diff` 对比 VM；按需把 `run` 加 1；参考 `testdata/bench/ingame/` |
| 设备端口不对（宇航服 / 平板） | 这些 host 是**固定绑定** | `ports` 看 `bindings`/`lookups`；`state` 的 `binding` 字段（`SUIT`/`HELMET`/…） |
| 树里有 host 但读不到芯片（宇航服 / 平板） | 芯片在槽位里 | 用 0.1.x+ mod（从 `ChipSlot.Occupant` 解析）；更新 mod |
| 面板 `Not connected` 但侧栏正常 / Watch 关不掉 / 展开状态被刷掉 | 旧版扩展的 webview / 渲染 bug | 装新版扩展（0.7.19+）并重载窗口 |
| 树刷新失败 `Unable to refresh tree view` | 游戏重启后 pin 的芯片失效 | 新版会自动校验并重选；否则重载窗口 |
| 设备 host 上跑带 `data` 表的程序异常 | 数据段访问方式 | 推送时加 `--data-access stack` |
| `pause` 后游戏不可操作 | 旧版/回退直接改 `WorldManager.IsGamePaused` | 更新 mod（优先 `PauseGameToggle`；失败时才回退并可能冻结输入） |
| 想禁止自动进档 | `autoload` 生效中 | 把 `autoload` 留空 / 删掉，或删 `testbench.json`；自动载入每次启动只做一次 |

---

## 真机测试调试经验（踩坑记录）

做「反编译 → 重编译 → 真机逐写对比」（`testdata/bench/ab/`）时踩到的点：

### 改 mod 必须重启游戏
BepInEx / LaunchPad 的**热加载不可靠**：换 DLL 后**没改动**的方法还能用，但**改过方法体**的
调用会报 `Method has zero rva`（Mono 解析到不一致的元数据）。所以每次改 mod 都要
重编 → 拷 DLL 到 `mods/ic10go-testbench/` → **重启游戏**（会按 `autoload` 载档）。
日志：`…/AppData/LocalLow/Rocketwerkz/rocketstation/Player.log`。

### 不要在游戏内用 `world.load` 载档
`world.load` 只在**主菜单**可靠；直接在世界里调用会让世界卡在 `Loading` 并弹「启动游戏时发生失败」。
现在的 mod 会在非主菜单状态返回 `not-at-menu` 拒绝载入（不会卡死游戏）；换档请回主菜单。

### `push` 会 `Reset()`，但 `Reset()` 保留栈
`push` 每次都 `chip.Reset()` 再 `SetSourceCode`；实测 `Reset()` **保留 512 槽栈的内容**
（寄存器 / `sp` / PC 会复位）。所以依赖栈状态的脚本，`push` 前后行为可能不同；要“同一状态跑两遍”，
只能靠主菜单重载存档，或接受状态漂移（见下面的相位问题）。

### 设备写追踪（`writes`）与 `trace`
`WriteTrace` 给全部 `ILogicable.SetLogicValue` 实现挂 Harmony 前缀，记录设备上的
logic 写（含脚本通过 `s d0 On ...` 等指令产生的写，以及游戏自身 tick 写入）。
2026-12-24 真机复核（游戏 `0.2.6437.27829`，mod `0.5.14+`）确认脚本写可被记录；
需要逐条 PC / 寄存器命中时仍用 `trace`（逐条 `Execute(1)` + PC + 寄存器）。

### sp / ra 在 `_Registers` 里，位置由下标字段给出（2026-10-12 复核）

`_Registers[0..15]` 是 `r0..r15`。**sp / ra 也在 `_Registers` 里**，但位置由另两个私有字段
`_StackPointerIndex` / `_ReturnAddressIndex` 给出 —— 它们是**下标**（默认 `16` / `17`），不是指针值：

> 游戏里的 sp = `_Registers[_StackPointerIndex]`，ra = `_Registers[_ReturnAddressIndex]`

判别（本地测试存档，**每步核对 `paused=true`**，逐条 `trace`；早期几次没核对暂停，被芯片自行执行
污染，那些结论已作废）：

| 设置 | 观察 | 结论 |
|---|---|---|
| 下标 = 5，同时 `r5 = 42`；程序 `push 7` | 7 写进 **`stack[42]`** | sp 取自 `_Registers[5]` → **下标模型成立** |
| 下标 = 16（默认），`_Registers[16]` = 0 | `push` 写 `stack[0]` | 一致 |
| 程序 `move sp 3` 后 `push 5` | 写 `stack[3]` | 程序改的也是同一个槽 |

**坑（重要）**：不要写 `_StackPointerIndex` / `_ReturnAddressIndex` 本身。把下标改成 5，sp 就变成
「r5 的值」，程序随后的 `push` 会写到 `stack[42]` —— 等于把栈挪到一个普通寄存器上。0.5.8 的
`setreg sp/ra` 正是这么写的（静默，还顺手写了 `_Registers[16]`），0.5.9 改成"写下标 + 读回验证"
（更糟：验证通过但游戏读的是别的槽）。**0.5.10 起写 `_Registers[下标]` 这个值槽**，
`state.registers.sp/ra` 按同一模型读。

> 一个仍未解释的点：同一状态下程序 `move r6 sp` 读到 `0` 而不是指针值（`push` 的落点才是权威证据）。
> 所以**别拿 `move rX sp` 当探针**；`move sp N` 看起来是有效的，但也没再单独验证。

### `state` 只能读端口设备；按 id 的设备用 `device`
`state` 的设备来自 `GetLogicBindings()` / `Devices[]`（芯片的 `db` + `d0..d5`）。按
**ReferenceId** 访问的网络设备（大多数打印机 / 机械）要用 `device {ids:[…]}`（内部走
`GetLogicableFromId`）。`CanLogicRead` 为假的 logic（`Setting` / `Color` / `Mode`）**读不回来**，
只能靠写追踪 / `trace`。

### `get` 对不可读 logic 会抛 `Method has zero rva`
Mono 调接口里的空实现会报这个（`state` 的读取会 `CanLogicRead` 过滤，所以没事）。`get` 现在
先查 `CanLogicRead`，给明确报错。

### 真机 A/B 的相位问题（重要）
逐写对比是在**固定指令预算**（`--n` 条指令）内比前缀：原版与重编译每轮指令数不同，窗口会落在
**不同相位**。所以必须**先跑「原版 ×2」做确定性对照**：

- 对照 0 差异 → 原版稳定，`原版 vs 重编译` 的差异才可信；
- 对照本身就有差异 → 该芯片在窗口内**依赖变化中的设备状态**（如离心机实时 `Rpm`/`Stress`），
  此法测不了，需先固定输入或做隔离场景。

判定「效果」时：`s <reg> …` ≡ `sd <reg> …`（都是按 ReferenceId 写）；枚举 `Color.Green` 与
`2` 用 `testdata/bench/ab/enums.json` 归一化（`go run ./tools/dumpenums` 更新）。

### 选芯片
`list --json` 看每块芯片的 `lines` / `programmable`；空转（窗口内不写）的芯片看不出差异；
事件驱动的芯片（等占用传感器 / 按钮 / 拉杆）要先触发再跑。

---

## 12. 免责声明 / Disclaimer

本测试台（`ic10c testbench` + `tools/ingame-testbench` mod + VSCode 面板）与
`tools/dumpgameapi` 都是**开发 / 测试工具**，用于调试 IC10 程序
（上传程序、读写设备、暂停下单步、读寄存器 / 栈、自动载入存档）。

- **单人 / 本地**：全部功能可用，直接操作本机游戏实例。
- **多人（含专用服务器）**：客户端支持读写设备与上传芯片代码——写入按游戏**自身的权威
  路径**（`RequestInteractionToServer` / `SetLogicFromClient`）交给主机执行，`push` 用
  `ProgrammableChip.SendUpdate()` 把源码同步给主机。**但这会真实改动服务器上的设备与芯片**：
  请只在你**有权限**的服务器 / 自己的测试环境里使用；在公共服务器批量操作他人设备可能被
  视为作弊或违反服务器规则。风险自负，作者不承担后果。
- **不修改游戏本体、不注入网络协议**；mod 只在本机运行、只监听 `127.0.0.1`，跨主机通信走的是
  游戏自带的网络消息，没有自定义协议。
- `tools/dumpgameapi` 只在本地读取 `Assembly-CSharp.dll`（离线），不进入游戏、不影响任何会话；
  它的用途是让工具链在游戏更新后核对 API，**并非**用于作弊。
- 作者不对因使用本工具导致的封禁、存档损坏或其它后果负责；使用即表示自行承担风险，并遵守
  Stationeers 的使用条款。本项目为**非官方**项目，与 RocketWerkz / Stationeers 无任何关联。
