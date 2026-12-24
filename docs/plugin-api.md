# 插件 / 机器接口（`build --json`）

给游戏内编辑器插件（例如 BepInEx mod）或任何外部工具用的稳定、机器可读接口。
第一阶段只提供一次性命令；后续会加常驻 NDJSON 模式（`ic10c serve`）。

```
ic10c build --json <file.icg>
```

- stdout 是**单个 JSON 文档**（紧凑格式，一行）。
- 编译/IO 路径下 stdout 是合法 JSON；参数解析失败（如 `--max-lines abc`）目前仍可能只向 stderr 报错并以 2 退出。
- 退出码：`0` = 编译成功；`1` = 源码有 error 或超出限额；`2` = 调用 / IO 错误。
  桥接程序应以 `ok` 与 `diagnostics` 为准，不要依赖退出码语义。

## 文档结构

```json
{
  "apiVersion": 1,
  "ok": true,
  "code": "yield\nmove r2 0\n...",
  "lines": ["yield", "move r2 0", "..."],
  "lineMap": [0, 6, 6, 7, 7],
  "vars": [
    { "line": 6, "name": "setpoint", "reg": 2, "type": "num" },
    { "line": 7, "name": "reading", "reg": 3, "type": "num" }
  ],
  "data": {
    "needed": true,
    "setup": true,
    "loader": "put db 499 -843351598\n...",
    "loaders": ["put db 499 ...\n", "put db 600 ...\n"],
    "start": 499,
    "end": 511,
    "sentinel": 499,
    "access": "get",
    "layout": "top"
  },
  "stats":  { "lines": 53, "bytes": 1004, "maxLine": 35, "regs": 10 },
  "limits": { "lines": 128, "bytes": 4096, "maxLine": 90, "regs": 16 },
  "chips": [
    { "name": "", "code": "yield\nmove r2 0\n...", "lines": ["yield", "move r2 0", "..."], "stats": { "lines": 53, "bytes": 1004, "maxLine": 35, "regs": 10 }, "data": { "needed": true, "setup": true, "loader": "...", "access": "get", "layout": "top" }, "lineMap": [0, 6, 6, 7, 7], "vars": [] }
  ],
  "tick":   { "limit": 128, "cost": 131, "exceeds": true, "loops": 2, "segments": 3 },
  "diagnostics": [
    {
      "severity": "warning",
      "code": "unknown-logic-type",
      "file": "airlock.icg",
      "range": {
        "start": { "line": 74, "col": 5, "offset": 123 },
        "end":   { "line": 74, "col": 5, "offset": 123 }
      },
      "message": "unknown logic type \"Bogus\""
    }
  ]
}
```

### 字段

| 字段 | 说明 |
|------|------|
| `apiVersion` | 接口版本；破坏性变更才 +1。桥接程序启动时应校验。 |
| `ok` | 是否编译成功。`false` 时 `code` 为空，`diagnostics` 必含 error。 |
| `code` | 编译产物原文。 |
| `lines` | 产物按行拆分。**直接写芯片请用这个**，避免尾换行 / CRLF 歧义。 |
| `lineMap` | 1-based 产物行 → 1-based `.icg` 源码行的数组（下标 0 未用，长度 = `stats.lines`+1）；`0` = 未知。按**指令**记录（编译期展开/折叠新生成的指令可能为 0）。多芯片时顶层镜像 `chips[0]`，每个 `chips[]` 也各带 `lineMap`。供编辑器把芯片当前 `line` 回映到源码。 |
| `vars` | 调试表：每个**源码变量在哪些行活着、在哪个物理寄存器**（`{line, name, reg, type?}`，`reg` = `0..15` 即 `r0..r15`）。IC10 寄存器**复用**，所以只在变量的活跃行（首次被赋值 → 最后一次使用）列出；溢出到栈的变量没有寄存器就不列。编辑器拿它把 `rN` 显示回变量名（「变量 Watch」）。多芯片时顶层镜像 `chips[0]`，每个 `chips[]` 也各带一份。 |
| `chips[]` | 每块芯片的产物：`{name, code, lines, stats, loader?, loaders?, setup?, data, lineMap?, vars?}`；其中 `data` 是该芯片自己的 `DataSegment`。多芯片时以 `chips[]` 为准；顶层 `code`/`lines`/`lineMap`/`vars`/`data` 镜像 `chips[0]`（若后续芯片有 loader，请读取各自的 `chips[].data`），`diagnostics` 是全局列表。 |
| `data.needed` | 是否需要先运行一次性 loader（数据段和/或外提的设置写入）。 |
| `data.setup` | loader 里是否包含**外提的一次性设置写入**（`Mode`/`On`/常量 `Setting` 等，见下文）。 |
| `data.loader` | 一次性 loader 的完整 IC10 代码；`needed=false` 时省略。 |
| `data.loaders` | loader 拆成的**分块**（每块 ≤ 当前配置的行数上限，默认 128，按序运行）；仅当 loader 超过上限时给出，单块时省略（用 `loader`）。 |
| `data.start` / `end` | 数据段占用的栈槽范围。 |
| `data.sentinel` | 版本哨兵槽（= `start`）。 |
| `data.access` | `get`（`put/get db`）或 `stack`（`poke/peek`）。 |
| `data.layout` | `top` 或 `middle`。 |
| `stats` | 行 / 字节 / 最长行 / 引用到的寄存器数。 |
| `limits` | 编译器校验所用的 IC10 上限（默认 128 / 4096 / 90，寄存器恒为 16）。可用 `--max-lines` / `--max-bytes` / `--max-line` 或 `IC10C_MAX_LINES` / `IC10C_MAX_BYTES` / `IC10C_MAX_LINE` 覆盖，以跟随游戏变化；这里的值就是本次构建实际生效的值。 |
| `tick` | 每 tick 指令预算分析（见 [`tick-budget.md`](tick-budget.md)）：`cost` = 两个 `yield`/`sleep` 之间最坏路径的指令数（`exceeds=true` 时被预算封顶，只知超过 `limit`）；`loops` / `segments` 为识别到的循环与分段数；`ticksPerRound` = 跨 tick 循环一轮要几个 tick（1 = 一轮在一个 tick 内跑完）；`indirect`（可选，缺省 false）= 分析里遇到过**未证明界限**的计算跳转（`jr rX`），此时 `cost` 是保守上界（codegen 的跳表惯用法已能精确建模，不会置此位）。多芯片取最坏的一块。逐段提示字段（`idle`/`poll`/`writeTargets`）在 `ic10c tick --json` 的 `segments[]` 中提供，不在 `build --json` 里；`poll-loop` 会由 `build --tick-warn` 报告。 |
| `score` | 两个硬上限的分数（**取更差的一维**分档）：`lines`/`lineLimit`/`lineUsed`、`tickWorst`/`tickLimit`/`tickUsed`、`ticksPerRound`、`grade`（`D` = 超了某个上限；`A`/`B`/`C` 按余量）。它是**静态最坏**分：最坏路径可能几乎不走不到，用 `ic10c tick --run N` 看实测稳态。 |
| `diagnostics[]` | 诊断列表，按源码位置排序。 |

### 一次性设置写入（`data.setup`）

编译器会把**一次性设备写入**（`Mode`、`On`、常量 `Setting` 等，操作数全为编译期常量）外提到 loader：
设备状态是持久的，这些写入只需在安装时执行一次。范围有两类：

- **序言里**的（循环外、支配循环头）：在 runtime 超过行数上限、或程序本来就需要 loader（有 `data` 表）时自动外提；否则可用 `--extract-setup` 强制外提（会与「不拆分」产物比较取更短 runtime）；
- **循环内每轮无条件重复**的（常量的重复断言通常是冗余的）：**只在显式 `--extract-setup` 时**才做 ——
  它改变"设备被写几次"，而设备可能故意对每次写作出反应（弹簧式按钮/杆）。
  条件臂里的写**不动**（状态机 `if mode == 0 { d0.On = 1 }` 外提后再次进入该状态就不会置位），
  同一设备还有别的写者时也不动（loader 先于 runtime 运行，会改变顺序），
  **循环里读到的那个设备也不动**（外提后程序不再每轮重新断言，读到的可能是别人留下的值）。

此时 `data.needed = true`、`data.setup = true`，`data.loader` 同时包含数据段写入
（若有）与外提的设置写入；桥接程序应先跑 loader 再写 runtime。runtime 自身仍
≤128 行。loader 超过 128 行时改用 `data.loaders[]` 分块，按序全部运行。

序言外提在 runtime 超限或已有 `data` loader 时自动发生；`--extract-setup` 可强制它（并外提循环内每轮重复写），并与「不拆分」的产物比较、取 runtime 更短者。

> ⚠ **`--fast` 会让这些字段随候选变化**：`--fast` 按每-tick 最坏指令数为候选评分，
> 而「把设置写留在 runtime 序言里（yield 之前）」本身就缩短了 yield 之后的最坏路径，
> 所以同一份源码在 `--fast` 下**可能不再需要 loader**（`data.needed=false`，设置写内联
> 在 runtime 里），代价是 runtime 更长。实测例（`ic10code/` 的社区程序 `pid fuel mixer`）：
> 默认 119 行 + loader（`needed/setup=true`），`--fast` 124 行、`needed=false`。
> **调用方必须按 `data` 块判断**（有则先跑、无则跳过），不要假定任何一份产物一定带 loader；
> 两种产物跑完 loader+runtime 后的设备状态逐 tick 相同（已在 VM 上核对）。语义前提：这些常量写被视为一次性
初始化；若循环会改该设备、序言想每 tick 复位，则外提会改变行为。

### 栈私有 / 共享 pragma

`// icg: private-stack` / `// icg: shared-stack`（文件 pragma，见
[`spec.md` §4.6](spec.md#46-栈私有-pragma)）决定用户栈能否做“删/并写入”类优化
（常量用户槽提升为寄存器、消除成对 `push/pop`、放宽死存储消除）。**单芯片默认
`private-stack`**，含 `chip` 块的多芯片默认 `shared-stack`；pragma 优先于默认。

对桥接程序是透明的：它只改变优化强度与 `stats` 的栈用量，不新增诊断 `code`，
也不改变 `data.*` 字段的语义。用户栈地址落在编译器区的 `stack-overlap` 判定与它
无关（始终按分区检查）。

### 诊断

| 字段 | 说明 |
|------|------|
| `severity` | `error` / `warning` / `note`。 |
| `code` | 稳定、不本地化的标识符，可空。见下表。 |
| `file` | 源文件名。 |
| `range.start` / `range.end` | 1-based 行列 + 0-based 字节偏移（IO 错误的 range 目前可能为 0）；当编译器未记录 span 结束时 `end == start`。 |
| `message` | 面向人的文本；编译器诊断目前为英文，`-L` 只本地化 CLI 帮助与部分 LSP 文本（不要依赖具体文案）。 |

已定义的稳定 `code`：

| code | 级别 | 含义 |
|------|------|------|
| `unknown-logic-type` | warning | 逻辑类型不在内建表中；`message` 附带最接近的拼写建议（拼错时） |
| `unknown-slot-type` | warning | 槽位类型不在内建表中；`message` 附带拼写建议 |
| `unknown-enum` | warning | 未知 `Enum.Member`，原样输出；`message` 附带同组最接近的拼写建议（可用 `raw("...")` 显式原样输出） |
| `loop-without-yield` | warning | 无 `yield()`/`sleep()` 的无条件 `for {}`；提示加 `yield()` 以免循环空转 |
| `no-main` | error | 找不到 `main` 函数 |
| `data-too-large` | error | 数据段超出芯片栈 |
| `stack-overlap` | error | 用户栈地址落在编译器区（数据段/溢出）或 `push` 深度超过用户上限 |
| `stack-compiler-overflow` | error | 固定用户区下，数据段 + 溢出放不下编译器区 |
| `stack-addr-range` | error | 栈地址超出 `[0, 511]` |
| `codegen-error` | error | 代码生成失败（例如超出 128 行 / 4096 字节 / 90 字符） |
| `io-error` | error | 读文件失败（`--json` 下也会输出 JSON） |
| `setup-extract` | warning | 一次性设备写被外提到 loader（需先运行安装代码） |
| `tick-budget` | warning | 最坏路径超出每 tick 指令预算（`--tick-warn`） |
| `poll-loop` | warning | 无 yield 的忙等循环（含 `build --tick-warn` 与 LSP 提示） |
| `fast-fallback` | warning | `--fast` 激进候选超预算，回退到入预算候选 |
| `dispatch-tree-not-applied` | warning | `// icg: dispatch=tree` 不适用于当前 switch |

## 桥接建议

```text
1. ic10c build --json <file.icg>
2. 若 !ok：用 diagnostics[].range 画波浪线，结束。
3. 若 data.needed：先把 data.loader 跑一次（写进芯片并执行）。
4. 把 lines 逐行写进芯片。
5. 用 stats / limits 画预算条。
```

## 兼容性

- 字段只增不减；`apiVersion` 不匹配时桥应降级或提示升级。
- `message` 可能变化或本地化；**不要**用 `message` 做逻辑判断，用 `code`。
- `lines` / `code` 的内容由优化器决定，不保证跨版本稳定；请按「源码 → 产物」一次性使用。
