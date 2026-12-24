# ic10go

用 Go 风格语法编写 [Stationeers](https://stationeers.com/) IC10 芯片程序，编译为**高效、紧凑、不可读**的 IC10 代码。

- 语言：`.icg`（见 [`docs/spec.md`](docs/spec.md)）
- 编译器：`ic10c`
- 实现：Go 1.27
- 不改动游戏：产物为可粘贴进 IC10 编辑器的纯文本

![IC10 Go：在 VSCode 里开发与真机调试（测试台视图 + `.icg` 编辑器 + Chip State 面板）](docs/images/testbench.png)

> **游戏内测试台**：用 `ic10c testbench` / VSCode 面板把编译产物推到真机芯片、从芯片下载源码、
> 暂停下**单步 / 运行 N tick / 重置**、实时查看寄存器 / 栈 / 设备、在 `.icg` 里高亮当前执行行、
> 把 `PrefabHash` 反查成预制体名，并查看**设备写序列（可对比基线）**、**端口接线**与**多芯片并排**；
> 场景文件做回归。见 [`docs/ingame-testbench.md`](docs/ingame-testbench.md)。

## 特点

- **寄存器复用**：活跃性分析 + 图着色（Chaitin-Briggs）+ 拷贝合并；寄存器不足时自动溢出到宿主栈（`get/put db`，每次加载 1 行；`--spill stack` 回退为 `peek/poke`）。
- **面向 128 行 / 4 KiB 约束**：不生成 `alias` / `define` / 注释 / 空行 / 标签，跳转默认用绝对行号（`--rel-jump` 在相对形式更短时才改用 `jr`/`br*`）。
- **现代语法**：`:=`、`if/for/switch`、`for range`（含遍历 `data` 表）、`case lo..hi` 区间、`if/switch` 初始化语句、带标签的 `break/continue`、函数（编译期内联 / 外提 / 尾调用，按体积决策；设备参数可外提为运行期端口 `drN`）、设备属性 `d0.On`、槽位 `d0.slot[i].X`、设备栈 `d0.stack[i]`、批量 IO、通道、`sorter.*` / `printer.*` 栈指令构建器、`raw("...")` 逃生口。
- **持久栈数据段**：`data` 表把大块常量 / 查表放进芯片持久栈，`switch ... table` 自动表化，突破 128 行预算。编译器还会把序言里的一次性设备写入（`Mode` / `On` / 常量 `Setting`，操作数全为常量）自动外提到一次性 loader：**超 128 行时**用来塞进预算，**程序本来就需要 loader（有 `data` 表）时**顺带复用、让 runtime 更小；也可用 **`--extract-setup`** 在 128 行以内主动外提（含把循环内每轮重复的常量设备写提升到 loader，会改变写入次数，runtime 更短，但需先运行一次 loader）。loader 超 128 行会自动拆成多块（按序运行）。
- **省行优化**：分支融合（`Cmp`+分支 → `beq`/`bne`）、常量查表内联（`T[const]` → 字面量）、精确栈失效；**单芯片默认栈私有**（`// icg: private-stack`）时还可把常量用户栈槽提升为寄存器、消除成对 `push`/`pop`。多芯片或 `// icg: shared-stack` 保持保守。这些优化只在 runtime 行数不增时才采用；优化版接近/超出 128 行或存在溢出时，编译器还会与**整体未优化**版比对取更短者。
- **`--fast` 每 tick 速度优先**：在 128 行 / 4 KiB 预算内按「两次 yield 间最坏指令数」为编译候选评分取舍（展开、内联/外提、LICM 等一律先看 tick），状态机 switch 派发自动重排或降为二分决策树（叶子等值复核保 NaN/小数语义）；激进展开超预算时自动回落到入预算候选并告警（`fast-fallback`）。实测 12 状态机最坏 tick 16→9。见 [`docs/fast-statemachine.md`](docs/fast-statemachine.md)。
- **可选 `--redundant-device-writes`**：删除同一段直落代码（无分支/汇合/屏障，含内联展开的连续调用）内重复的同值常量设备写（更短，但改变可观测写序列，默认关闭）。
- **可选 `--merge-renamed-tails`**：按结构合并「寄存器分配不同但结构相同」的尾块，仅当重命名的寄存器在后缀后死亡且 live-in 读同色时（实验性，默认关闭；见 [`docs/tail-merge.md`](docs/tail-merge.md)）。**当前实测在全部 149 个示例/语料上与默认产物逐字节一致**（pass 会合并 IR 块，但 codegen 的布局已通过 fall-through 复用相同尾段，最终无可观测效果）。
- **多芯片**：一个 `.icg` 用 `chip 名字 { ... }` 声明多块芯片，各编译成独立程序（各自 128 行 / 4 KiB 预算与 loader）；顶层 `const` / `data` / `func` 是所有 chip 共享的公共区。芯片间用 `bus 名字 { 槽位 num ... }` 声明命名网络通道（最多 8 槽，槽位下标即通道号），每个 chip 用 `use 名字 on dev:conn` 给默认访问点、每次访问也可用 `Bus.槽位[dev][conn]` 内联覆盖（唯一写者校验，`run` 按槽位自动接线）。CLI `build` 按芯片写文件，`--chip NAME` 选一个，`--json` 的 `chips[]` 列出全部；`run` 在内置 VM 里多芯片锁步运行。
- **编译期求值**：常量折叠、`hash()` 的 CRC-32、单位字面量（温度 `20c`/`68f`→K、压力 `20.1MPa`/`101.3kPa`→kPa）、逻辑类型校验。
- **快速开发工具链**：`build` / `run` / `fmt` / `disasm` / `decompile` / `stats` / `lsp`，以及内置最小解释器。

## 示例

```go
// 温控器：k 旋钮选档位，1 K 滞回防抖。
//
//   Heater = StructureWallHeater（加热器，写 On）
//   Sensor = StructureGasSensor（温度传感器，读 Temperature）
//   Dial   = StructureLogicDial（逻辑旋钮，读 Setting：0=低温、1..3=常温、其余=高温）
const (
    Heater     = d0
    Sensor     = d1
    Dial       = d2
    Hysteresis = 1.0 // 温差用普通数值；`15c` 这类单位字面量是绝对换算
)

func target(mode num) num {
    switch mode {
    case 0:      return 15c // 低温
    case 1..3:   return 20c // 常温
    default:     return 25c // 高温
    }
}

func main() {
    var heat = 0
    for {
        yield()
        t := target(Dial.Setting)
        if Sensor.Temperature < t-Hysteresis { heat = 1 }
        if Sensor.Temperature > t+Hysteresis { heat = 0 }
        Heater.On = heat
    }
}
```

编译产物（`ic10c stats`：20 行 / 225 字节 / 寄存器 4，滞回与档位都在编译期展开）：

```
move r3 0
yield
l r0 d2 Setting
bnez r0 6
move r2 288.15
j 11
blt r0 1 8
ble r0 3 10
move r2 298.15
j 11
move r2 293.15
l r1 d1 Temperature
sub r0 r2 1
bge r1 r0 15
move r3 1
add r0 r2 1
ble r1 r0 18
move r3 0
s d0 On r3
j 1
```

> 注：示例里的设备型号与用法仅为展示语法；实际基地中这样接不一定有收益，型号、阈值、接法都需按现场调整。

## 状态

**M0 已完成**：lexer / parser / AST / 诊断 / CLI 骨架。
**M1 已完成**：sema（名字解析、常量求值）、lower（AST→三地址 IR、内联 / 外提）、regalloc（活跃性 + 图着色 + 拷贝合并 + 溢出，寄存器复用）、codegen（指令选择、空块消除、逆后序布局、绝对行号、限额校验）。
**M2 已完成**：IR 优化器（块内拷贝/常量传播、全局常量传播、常量折叠、代数化简、全局 CSE（可用表达式，含跨基本块设备读 CSE）、select 转换、冗余设备/槽位/批量读消除、存储转发、常量分支折叠、循环不变量外提（含设备读）、尾块合并、死存储消除、活跃性死代码消除、不可达块删除）、比较-分支融合、`&&`/`||`→`min`/`max`（含纯函数）、**函数外提 / 特化**（内联与 `jal` 按体积取短，常量实参调用点内联折叠；设备实参外提为运行期端口 `drN`；返回块只跳转的调用转为尾调用、复用 `ra`）。**架构加固**：终结符统一接口、`ir.Verify` 校验器（含「拒绝使用从未定义的寄存器」）、`DefUse/Liveness/Dominators` 共享分析、pass 注册表 + 收敛诊断、内建语义单一来源（`builtin.Sem`）、sema 函数体类型检查。**便利语法**：`for i := range n` / `for i, v := range Table`、`case lo..hi` 区间、`if`/`switch` 初始化语句、带标签的 `break`/`continue`（`label Outer:`）。
**M3 已完成**：批量 IO（`batch.read/readName/readSlot/readNameSlot/write/writeName/writeSlot`）、网络通道 `d.channel[conn][ch]`、栈 `push/pop/peek/poke`、设备栈 `get/put/getd/putd/clr/clrById`（`get/put` 的 device 操作数接受端口 / id / 寄存器）、`dN.stack[addr]` / `id.stack[addr]` 语法糖、按 ReferenceId 读写 `readById/writeById`（`l`/`s` + ReferenceId 设备操作数；旧版 `ld`/`sd` 用 `--legacy-by-id`）、运行期端口槽位 `readDevSlot/writeDevSlot`（`ls/ss drN`）、`sorter.*` / `printer.*` 栈指令构建器（含字段位宽校验）、`raw("...")` 原样输出、未知 `Enum.Member` 原样输出、`isSet/isUnset/rmap/readReagent`、`approx/approxZero/notApprox/notApproxZero/logicalNor/isNotNaN`、`str("...")` 显示字符串、动态 logicType `read/write`、动态设备寄存器 `readDev/writeDev`（IC10 `drN`）、`LogicType.X`（逻辑类型实参用裸成员名、数值位置原样保留）、补充 logic type、游戏枚举/常量表同步（`EnumConstants`：`SorterInstruction`/`PrinterInstruction`/`SlotClass`/`GasType`/`LogicSlotType` 等；`RawConstants`：`pi`/`deg2rad`/`rad2deg`/`epsilon`）、批量模式 `Count`、**持久栈数据段**（`data` 表 / `switch ... table` / loader+runtime 两段流程 / 版本哨兵 / `--data-access` / `--data-layout` / `--unsafe` / `--auto-table`）。
**M5 已完成**：测试用最小 IC10 解释器 `internal/vm`（寄存器 / 栈 / 设备 / 槽位 / 通道 / 批量 / 分支 / 标签与绝对行号），配套端到端语义测试与常量折叠差分测试；并经 `ic10c run` 暴露给用户调试。健壮性/保真：操作数与栈越界返回错误（不 panic）、`pi`/`deg2rad` 等游戏常量、`LineNumber`、确定性 `rand`、`rmap`、可选严格设备语义（见 [`docs/vm-improvements.md`](docs/vm-improvements.md)）。
**M4 已完成**：`ic10c stats`（行/字节/寄存器/栈预算）、`ic10c graph`（源码级控制流图 → Mermaid，`--level ir` 为 IR 基本块）、`ic10c fmt`（格式化，支持 `-w`，保留注释/分组/空行/`data` 表；原生 `.ic`/`.ic10` 重排并对齐列，`--no-align` 关闭）、`ic10c disasm`（旧 IC10 反汇编注释）、`ic10c decompile`（IC10 → `.icg`，支持 `-s` 结构化）、`ic10c minify`（压缩现有 IC10 行数）、`ic10c run`（内置 VM 执行）、`ic10c lsp`（诊断 / 上下文补全 / 格式化 / hover / 定义 / 大纲 / 折叠 / 引用 / 重命名 / 参数提示 / 快速修复（`unknown logic type` / `unknown slot type` / `unknown enum` 的 did-you-mean 建议）/ 语义高亮 / 预算内联 / 预制体 hash 补全（`hash("…")` 内与 hash 型实参，参数位按类型补全）与反查 / Wiki 文档链接；`.ic`/`.ic10` 原生指令补全、说明、未知指令诊断）、VSCode 扩展（`.icg` 与 `.ic`/`.ic10` 支持、片段、编译预览并自动处理数据段安装代码、VM 运行、反编译/压缩/注释命令）。
**M6 已完成**：**多芯片**——一个 `.icg` 用 `chip 名字 { ... }` 声明多块芯片，各编译成独立程序（各自 128 行 / 4 KiB 预算与 loader；顶层 `const`/`data`/`func` 为公共区，chip 内可遮蔽）；`bus 名字 { 槽位 num ... }`（最多 8 槽，槽位下标即通道号）+ 每 chip `use 名字 on dev:conn` 默认访问点、`Bus.槽位[dev][conn]` 内联覆盖（唯一写者校验，`run` 按槽位自动接线）；CLI 按芯片写文件 / `--chip NAME` / JSON `chips[]` / `stats` 分组；VM `World` 多芯片同 tick 锁步；LSP 按光标所在 chip 隔离补全与签名，VSCode 编译命令弹芯片选择。另：超行数时把一次性设置写入外提到 loader，并支持新气体比例逻辑类型。
**每 tick 指令预算分析**：`ic10c tick`——按 `yield`/`sleep` 分段，给出每个区间**最坏路径**的指令数（游戏每 tick 最多 128 条）与每个循环的迭代次数；`.icg` 与原生 IC10 都支持，见 [`docs/tick-budget.md`](docs/tick-budget.md)。
**`--fast` 重做（每 tick 速度优先）**：候选按「两次 yield 间最坏指令数」在两轴评分（行数预算内先看 tick），状态机 switch 派发自动按体成本降序或降为**二分决策树**（叶等值复核，NaN/小数/越界照旧落 default），激进展开超预算自动回落并告警；`internal/tick` 现可精确建模 codegen 跳转表（保守上界保持）。实测 12 状态机最坏 tick 16→9；真机场景 `s30_dispatch` 链/树逐 case `--diff` 对拍通过。只要树、不想引入 `--fast` 的其它变化时，用文件 pragma `// icg: dispatch=tree`（默认模式，不适用会告警）。注意 `--fast` 会让产物**是否需要一次性 loader 也可能不同**（按产物里的 `data` 块判断，别假定）。见 [`docs/fast-statemachine.md`](docs/fast-statemachine.md)。

**测试台编辑器已完成**（VSCode）：上传 `.icg` / 从芯片**下载源码**、**单步 / 运行 N tick / 重置**、实时寄存器 / 栈 / 设备、**执行行高亮**（编译产物 `lineMap`，`build --json` 新增字段，见 [`docs/plugin-api.md`](docs/plugin-api.md)）、`PrefabHash` / `NameHash` / `OccupantHash` **反查预制体名**（LSP `ic10/prefabs`，点击复制 `hash("Name")`）、面板内**改值 / 脉冲**与过滤、**设备写序列**（Harmony trace，可设基线对比）、**端口接线**、**多芯片并排对比**；选中芯片与实时开关用 `workspaceState` 持久化。**定位**：host 悬停显示世界坐标与**程序指纹 `fp`**（重启不变）；分组预算「有芯片·有代码 / 有芯片·无代码 / 无芯片」；标题栏**按坐标找**（精确忽略小数 / 大致半径）、**只看身边 ±4**、右键 **Track in Game**（游戏内 HUD 罗盘：自身坐标/朝向 + 目标距离方向）。

当前可用：

```
ic10c build  <file.icg>       # 编译为 IC10 并输出到 stdout；需要 loader 时自动写出 <file>.data.ic
                              # loader >128 行时自动拆成 <file>.data.1.ic、.2.ic…（按序运行）
                              # 多芯片：每块芯片各写 <file>.<chip>.ic（+ 各自 .data.ic）
ic10c build --json <file.icg> # 输出机器可读的 JSON（chips[] 代码/loader/统计/data；diagnostics 在顶层）
ic10c build --chip NAME <file.icg>  # 多芯片：只输出指定芯片到 stdout
ic10c build --split-data [--data-out FILE] [--data-access get|stack] \
            [--data-layout top|middle] [--unsafe] [--auto-table] [--jump-table] \
            [--fast] [--rel-jump] [--spill db|stack] [--dynamic-stack] [--user-stack N] \
            [--max-lines N] [--max-bytes N] [--max-line N] \
            [--redundant-device-writes] [--merge-renamed-tails] [--extract-setup] <file.icg>
                              # 兼容保留；loader 现在会自动输出（默认 <file>.data.ic）
                              # --extract-setup：外提一次性常量设备写（含循环内每轮重复写；会改变写入次数，需先运行一次）
ic10c build --data-only [--chip NAME] <file.icg>  # 只输出一次性 loader（数据段 + 外提设置）
ic10c run    <file.icg>       # 编译并在内置 VM 中运行（自动先跑一次性 loader；多芯片锁步；--wire dev:conn,dev:conn 显式并网；--steps/--ticks/--set/--seed/--strict/--dump/--json/--trace）
ic10c testbench ping|list|players|locate|hud|push|state|program|set|step|ports|pause|run|watch|saves|load|world [--addr H:P] [--chip NAME] [--as NAME] [--json]
                              # 驱动游戏内测试台 mod（tools/ingame-testbench）：上传/读寄存器/栈/设备、单步/暂停/载入存档/跑场景；
                              # players：列出玩家（按距离）；locate：按 host 坐标(--at X Y Z [--range N]，精确忽略小数 + 大致半径) / 按源码指纹(--program FILE) 找芯片；
                              # hud：游戏内 HUD（自身坐标/朝向 + 追踪目标：坐标 / --chip 芯片 / --player 玩家）；见 docs/ingame-testbench.md
ic10c stats  [--data-layout top|middle] [--unsafe] [--auto-table] [--spill db|stack] [--dynamic-stack] [--user-stack N] [--max-lines N] [--max-bytes N] [--max-line N] [--redundant-device-writes] [--merge-renamed-tails] [--extract-setup] <file.icg>
                              # 行 / 字节 / 寄存器预算 + 峰值活跃 / 溢出槽（多芯片按芯片分组；含 loader 预算）+ 栈预算（stack user 个数/上限，默认固定 128；--dynamic-stack 动态边界，越界报错；--redundant-device-writes 删除重复设备写）
ic10c size   <file.icg>       # 按函数/芯片拆分行预算（找最占行数的函数）
ic10c graph  [--level source|ir] [--func NAME] [--no-lines] [-o FILE] <file.icg>
                              # 控制流图（Mermaid；默认源码级，--level ir 为 IR 基本块）
ic10c tick   [--limit N] [--run N] [--set dev.logic=v] [--path] [--strict] [--json] <file.icg|file.ic>
                               # 每 tick / 每个循环的最坏指令数（游戏每 tick 最多 128 条）：按 yield/sleep 分段统计
                               # 最坏路径指令数，标注 .icg 源码行与「撑爆的循环」；多芯片分块报告。
                               # --run N 用内置 VM 实测每 tick（--set 设初值）。.icg 与原生 IC10 都支持；
                               # VSCode 状态栏 + Information 诊断也显示。见 docs/tick-budget.md
ic10c fmt    [-w] <file>      # 格式化源码（.icg 或原生 .ic/.ic10）
ic10c disasm <file.ic>        # 反汇编注释旧 IC10
ic10c decompile <file.ic>     # 将 IC10 反编译为 .icg 源码（-o 输出到文件，-s 结构化）
ic10c minify <file.ic>        # 压缩现有 IC10 的行数（去注释/内联/去不可达）
ic10c lsp                     # 启动语言服务器（stdio）
ic10c lex    <file.icg>       # 打印词法单元
ic10c ast    <file.icg>       # 打印 AST
ic10c help   [command]        # 帮助（中英双语，-L en|zh 切换）
```

帮助默认跟随 `$LANG`，可用 `IC10C_LANG` 或全局选项 `-L/--lang en|zh` 覆盖。

> IC10 编辑器上限（默认 **128 行 / 4096 字节 / 每行 90 字符**）是可配置的：
> `--max-lines` / `--max-bytes` / `--max-line`，或环境变量 `IC10C_MAX_LINES` /
> `IC10C_MAX_BYTES` / `IC10C_MAX_LINE`。这些是**编辑器侧**限制（芯片运行时并不检查
> 脚本长度），所以改上限的**模组**可允许更大的脚本，用这些选项对齐即可。
> VSCode 对应 `icg.maxLines` / `icg.maxBytes` / `icg.maxLine`。仅影响编译期校验、
> `stats`、loader 分块与 `minify` 校验，不改变生成的机器码。

编辑器：安装 VSCode 扩展获得语法高亮、诊断与补全：

```bash
sh editors/vscode/install.sh   # 优先用 code CLI 安装 .vsix，回退到复制到 ~/.vscode/extensions
```

详见 [`editors/vscode/README.md`](editors/vscode/README.md)。

> 提示：IC10 里常见的「尾调用跳转」状态机（如 `gasHeaters` 循环后 `j greenhouseGasCheck`）在 `.icg` 中请改写为结构化循环，因为函数不支持递归（编译期展开 / 外提）。
>
> 寄存器压力超过 16 时，编译器会自动把多余的值**溢出到宿主栈**（默认 `get/put db`，每次加载 1 行；`--spill stack` 回退为固定高地址槽 + `peek/poke` 暂存寄存器），而不是报错。未知 logic type / 槽位类型 / 枚举成员会给出**警告**，并附 `did you mean "Temperature"?` 拼写建议（可用 `IC10C_NO_CHECK=1` 关闭）；内建枚举表由 [`tools/genenums`](tools/genenums) 从游戏程序集生成，无需手工维护。
>
> 反编译：`ic10c decompile` 会替换 `alias`/`define`、用 `:=` 声明首次写入的寄存器、用 `label`/`goto`/`call`/`ret` 表达控制流；配合寄存器拷贝合并，`ic10code/` 里的真实脚本都能反编译并在 128 行内重新编译（含最复杂的 Furnace，148→121 行）。加 `-s/--structured` 会基于后支配树还原 `if`/`else`/`for`；结构化失败时自动回退到 goto 形式。旧脚本若用到默认用户区以上的栈槽，产物会自动加上 `// icg: dynamic-stack`，无需再传 `--user-stack`/`--dynamic-stack`。

## 测试

```
go test ./...
```

或一次跑「Go 单测 + 二进制端到端断言」：

```bash
./build.sh assert
```

端到端断言（[`testdata/cli/run.sh`](testdata/cli/run.sh)，约 75 条断言）**黑盒校验实际二进制**：退出码、诊断码、关键指令、行数、VM 设备值；并做**优化前后**（`IC10C_NO_OPT` / `IC10C_NO_OUTLINE`，VM 设备快照必须一致）与 **D3a 非叶子外提**（产物含 `jal`、比全内联短、语义一致）的差分。任一失败即非零退出；CI 的 `cli` job 会运行它。

- golden：`testdata/programs/*.icg` → `testdata/golden/*.ic`（用 `go test ./pkg/ic10 -update` 更新）
- VM 端到端：编译后在 `internal/vm` 中执行并断言设备状态
- 差分/随机：`TestDifferentialRandom` 随机生成 2000 个 `.icg`（含 `const`、函数、`if/else`、`for`/`range`、`switch`（含区间 case）、`break/continue`（含标签）、`label`/`goto`/`call`/`ret`、栈（含 `push`/`pop` 之后的 `sp` 读）、批量、槽位、网络通道、动态 `read/write`、`ins/ext`、近似比较），分别用优化与 `IC10C_NO_OPT` 编译（并覆盖 `--stable-ins`/`--jump-table`/`--fast`/`--rel-jump` 与 `data` 表的 `--data-access`/`--data-layout`），在 VM 中运行并对比设备写入序列（优化的回归安全网）；`TestDifferentialMultiChip` 对随机双芯片 `bus` 程序做同样的优化/未优化对拍（每个芯片只访问自己的槽位，避免锁步时序差异）
- 覆盖：寄存器复用、比较融合、select、死代码消除、批量聚合、栈、通道、槽位、真实脚本 `solar_tracker`
- 前端/IR：`internal/ir` 的 `Verify`/`DefUse`/`Liveness` 单测，`internal/sema` 的函数体类型检查单测（含 `str` 显示串等不误报用例）
- 工具：`fmt` 幂等性、`stats`、`disasm`、LSP 诊断与补全
- 内建表：`internal/builtin/gameenums_test.go` 校验 `LogicTypes` / `SlotTypes` / `EnumConstants` 与游戏枚举镜像 `GameEnums`（由 `tools/genenums` 从游戏 `Assembly-CSharp.dll` 生成）一致，漂移即失败
- 真实脚本：`ic10code/` 下的每个 `.ic`/`.ic10` 都做**反编译→重编译→设备写入序列对比**（`TestIc10CodeRoundTrip` 与 `TestIc10CodeRoundTripStructured`，各自跑固定设备值 + 若干随机种子）与 **minify 等价性**（`TestMinifyIc10Code`）；每个 `.icg` 端口还会与其同目录的 `.ic`/`.ic10` 做**设备状态集合等价**（`TestIc10CodePorts`，同样多种子）。第三方脚本仅本地保留（整个 `ic10code/stationeers-workspace/` 与 `ic10code/github/` 均被 `.gitignore` 忽略），缺失时自动跳过；可用 `IC10CODE_EXTRA=/path/to/repo`（冒号分隔多个路径，类似 `PATH`）追加外部脚本仓库。`ic10code/stationeers-workspace/` 来自 [StormCircuit/Stationeers-Workspace](https://github.com/StormCircuit/Stationeers-Workspace)，`ic10code/github/` 来自另行挑选的社区仓库（drclaw1188、EkimdaBrave、scriptslol、Trante02、Anexgohan）。`knownUnsupported`（`pkg/ic10/corpus_test.go`）列出已知的无效源码 / 超预算脚本并注明原因。
- 数据段：`data` 表端到端（loader→runtime、版本哨兵、`--data-access stack`、`--data-layout middle`、`--auto-table`），见 `pkg/ic10/data_test.go` 与 `experiments/data-segment/`

## 文档

> **语法已冻结**：`.icg` 语法自 `ic10c 0.8.23` 起**不再变动**——不再新增关键字/语法形式，也不做破坏性改动；后续只接受实现修复与**不改变语法**的增强（新增内建、枚举、设备表属于实现）。见 [`docs/spec.md`](docs/spec.md)。

| 文档 | 内容 |
|------|------|
| [`TUTORIAL.md`](TUTORIAL.md) | 新手详细教程（从零到部署） |
| [`QUICKSTART.md`](QUICKSTART.md) | 5 分钟上手 |
| [`docs/spec.md`](docs/spec.md) | `.icg` 语言规范 |
| [`docs/architecture.md`](docs/architecture.md) | 编译器架构与里程碑 M0–M6 |
| [`docs/backlog.md`](docs/backlog.md) | 改进清单：零成本表达力与行数杠杆的优先级 |
| [`docs/target-ic10.md`](docs/target-ic10.md) | IC10 目标约束、指令映射与内建数据（含 `tools/genenums` 枚举表生成） |
| [`docs/device-catalog.md`](docs/device-catalog.md) | 设备目录：游戏内导出器 → `import-devices` → 编辑器按预制体收窄补全 |
| [`docs/data-segment.md`](docs/data-segment.md) | 持久栈数据段：`data` 表 / loader+runtime / 布局 / 宿主兼容 |
| [`docs/multichip.md`](docs/multichip.md) | 多芯片：`chip` / `bus` / `use`、通道分配、VM `World`、编辑器支持 |
| [`docs/plugin-api.md`](docs/plugin-api.md) | `build --json` 机器接口：字段、诊断 code、桥接流程 |
| [`docs/ingame-test-plan.md`](docs/ingame-test-plan.md) | 真机测试方案（新内建 / 优化 / `--rel-jump` 验证） |
| [`docs/ingame-testbench.md`](docs/ingame-testbench.md) | 游戏内测试台：mod + `ic10c testbench` + VSCode 集成（协议、场景、难度与里程碑） |
| [`docs/signal-invert.md`](docs/signal-invert.md) | 信号反转（0↔1）的编译研究：几种写法的产物与优化取舍 |
| [`docs/special-reg-operands.md`](docs/special-reg-operands.md) | 特殊寄存器 / `select` 操作数折叠：`reoreotest` 往返 92→95 的案例 |
| [`docs/register-banks.md`](docs/register-banks.md) | 间接寄存器（`rrN`）与「寄存器当数组」：118 案例、编译期折叠、能否自动降级 |
| [`docs/vm-improvements.md`](docs/vm-improvements.md) | 测试用 IC10 虚拟机（`internal/vm`）改进计划（P1–P5） |
| [`docs/tail-merge.md`](docs/tail-merge.md) | 尾块合并与寄存器颜色：气闸控制案例（`--merge-renamed-tails`，默认关闭） |
| [`docs/tick-budget.md`](docs/tick-budget.md) | 每 tick 指令预算分析：`ic10c tick`，按 yield/sleep 分段的最坏路径 + 循环迭代次数（含真机验证） |
| [`docs/fast-statemachine.md`](docs/fast-statemachine.md) | `--fast` × 状态机评估与改进方案：派发链成本实测、tick 感知候选评分、决策树派发（`testdata/bench/fast/`） |
| [`docs/stack-instructions.md`](docs/stack-instructions.md) | 设备栈指令：打印机栈（`PrinterInstruction`，64 槽）+ 分拣器栈（`SorterInstruction`，32 槽）：各 OP 用途、`printer.*`/`sorter.*` 构建器、用法与坑 |

> IC10 指令完整参考（`Stationeers_IC10_参考文档.md`）为第三方资料，仅本地保留、未随仓库分发。
>
> ⚠️ **游戏内测试台**（`tools/ingame-testbench` + `ic10c testbench` + VSCode 面板）能读写设备状态、暂停世界、载入存档，**仅供单人 / 本地开发调试**；请勿在多人服务器上使用（可能被视为作弊并违反游戏条款）。见 [`docs/ingame-testbench.md` §12](docs/ingame-testbench.md#12-免责声明--disclaimer)。

## 路线图

- **M0** 骨架：lexer / parser / AST
- **M1** 单函数编译：寄存器分配 + 代码生成 + 限额校验
- **M2** 优化器：常量折叠 / DCE / CSE / 内联与外提 / 分支融合
- **M3** 领域特性：槽位 / 批量 / 通道 / 栈
- **M4** 工具链：`fmt` / `disasm` / `decompile` / `run` / `stats` / LSP / VSCode 扩展
- **M5** 测试用最小解释器（VM）
- **M6** 多芯片：`chip` 块 / `bus` + `use` 通道 / 每芯片 loader / VM `World` / 编辑器
