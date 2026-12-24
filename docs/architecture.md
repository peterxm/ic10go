# 编译器架构与路线图

> 本文描述 `ic10go` 编译器的内部架构、关键算法与里程碑。
> 语言语法见 [`spec.md`](./spec.md)，IC10 目标细节见 [`target-ic10.md`](./target-ic10.md)。

---

## 1. 目标

将 `.icg` 源码编译为满足 Stationeers IC10 硬约束的机器码：

- ≤ 128 行、≤ 4096 字节、≤ 90 字符/行
- 输出**不可读但高效**：无 alias / define / 注释 / 空行 / 标签
- 基于活跃性的寄存器复用，最小化栈溢出
- 编译期完成一切可完成的工作（常量、哈希、内联）

---

## 2. 编译管线

```
.icg 源码
  │
  ▼
┌─────────┐   ┌─────────┐   ┌─────────┐
│  lexer  │──▶│ parser  │──▶│  AST    │
└─────────┘   └─────────┘   └────┬────┘
                                 ▼
                          ┌─────────────┐
                          │    sema     │  名字解析 / 类型检查 / 内建表校验
                          └──────┬──────┘
                                 ▼
                          ┌─────────────┐
                          │   lower     │  AST → 三地址 IR
                          └──────┬──────┘
                                 ▼
                          ┌─────────────┐
                          │     opt     │  常量折叠/传播/DCE/CSE/内联+外提/...
                          └──────┬──────┘
                                 ▼
                          ┌─────────────┐
                          │  regalloc   │  活跃性 + 图着色 + 合并 + 溢出
                          └──────┬──────┘
                                 ▼
                          ┌─────────────┐
                          │    isel     │  IR → IC10 指令选择
                          └──────┬──────┘
                                 ▼
                          ┌─────────────┐
                          │    asm      │  布局 / 行号回填 / 限额校验
                          └──────┬──────┘
                                 ▼
                           ┌─────────────┐
                           │    emit     │  IC10 文本
                           └─────────────┘
```

**多芯片**：源码可含 `chip 名字 { ... }` 块（见 [`multichip.md`](multichip.md)）。
`parser` 只解析一次；`sema → lower → opt → regalloc → isel → asm → emit` 对**每块
芯片各跑一遍**（顶层 `const`/`data`/`func` 作为公共区合并进每块芯片，chip 内声明可
遮蔽），产物是每芯片一份 IC10 + 各自的一次性 loader。`pkg/ic10.CompileResult` 返回
`Result.Chips`。

---

## 3. 各阶段职责

### 3.1 lexer / parser / ast

- 手写递归下降解析器（错误恢复好、无第三方依赖）。
- **语法已冻结**（自 `ic10c 0.8.23`，见 [`spec.md`](spec.md)）：不再新增关键字 / 语法形式，
  也不做破坏性改动；新增内建、枚举、设备表属于实现层，不受影响。
- 位置信息贯穿所有节点，供诊断与源码映射使用。
- 设备端口 `d0..d5` / `db` 在词法层识别为专用 token。
- 字符串保留原始值，供 `hash()` 与逻辑类型名使用。

### 3.2 sema（语义分析）

- 作用域链与符号表；检测未定义变量、重复声明。
- 顶层声明校验 + **函数体类型检查**：推断并记录表达式类型
  （`Info.ExprTypes` / `VarTypes`），报告未知类型名、同块重复声明、
  非 void 函数缺返回、把 device/data/str/void 当数值用等。
  未定义标识符与未标注（设备/data）参数按 `Any` 处理，保持保守。
- 内建表校验（可开关 `-no-check`）：
  - 设备逻辑类型名合法性
  - 槽位类型名合法性
  - 批量模式名合法性
- 标记常量、内联 / 外提候选函数。
- **多芯片**：`Info.Buses`（`bus` 契约：槽位 → 通道号）与 `Info.BusBindings`
  （本芯片 `use` 的访问点）。每块芯片的 `Info` 都并入顶层公共区。
- sema 报错会短路 lower，因此类型检查与 lower 的诊断不重复。

### 3.3 lower（AST → IR）

- 生成三地址码，虚拟寄存器无限。
- 基本块划分；`if` / `for` / `switch` 展开为分支与块。
- 函数调用点按内联 / 外提策略展开（按体积取短）。
- 生成短路的 `&&` / `||` 分支。

### 3.4 opt（优化）

- pass 注册表 + 固定点迭代；`IC10C_DUMP_PASSES=1` 打印每轮哪个 pass 变化，
  并在每个 pass 后校验 IR。
- 每轮开始/结束用 `ir.Verify` 检查结构不变量（终结符、块引用、可达性）。
- 见第 5 节。

### 3.5 regalloc（寄存器分配）

见第 6 节。

### 3.6 isel（指令选择）

- 把 IR 操作映射为 IC10 指令。
- 比较-分支融合、`select` 化、立即数选择。
- 处理 IC10 操作数限制（如 `select` 4 操作数、`s` 的源可为立即数）。

### 3.7 asm（汇编 / 布局）

- 线性布局，每条指令占 1 行。
- 计算绝对行号，回填所有跳转目标。
- **分支目标有两种编码，别混淆**：`j` / `jal` / `b<cond>`（如 `bgtz`）用**绝对行号**（默认）；
  `jr` / `br<cond>`（如 `brgtz`）用**相对偏移**（`--rel-jump` 在相对形式更短时才用）。
  反编译时分别按绝对 / 相对解析（见 §14）。
- 统计行数 / 字节数 / 单行长度，超限报错。

### 3.8 emit

- 输出纯 IC10 文本，无任何装饰。

---

## 4. IR 设计

采用**非 SSA 三地址码**（程序规模小，数据流迭代足够；后续可升级 SSA）。

```go
type Value interface{} // Const | VReg | Device | Label

type Instr struct {
    Op   Op
    Dst  *VReg
    Args []Value
}

type Block struct {
    Instrs []Instr
    Succs  []*Block
    Preds  []*Block
}
```

- **终结符统一接口**（`internal/ir/term.go`）：每个终结符实现
  `Successors / Uses / Redirect / RewriteUses / Key`，`BuildCFG`、
  opt、regalloc、codegen 均走该接口，不再各自 switch。
- **校验器**（`internal/ir/verify.go`）：`Verify` 检查结构不变量，
  并拒绝**读取从未被赋值**的寄存器（垃圾值）；pass 预定义的值登记在
  `Function.Params`（函数参数由调用点写入、mem2reg 的 `slotinit` 代表入口栈值）。
  `VerifyReachable` 另查可达性；`Optimize` 前后运行。
- **共享分析**（`internal/ir/analysis.go`）：`DefUse` / `TermUses` /
  `Liveness` / `Successors` / `Preds` / `Dominators` 由 opt 与
  regalloc 共用，避免两份实现分歧。

指令集（示意）：

```
Const    t = k
Move     t = v
BinOp    t = op a b        // add/sub/mul/div/mod/and/or/xor/sll/sra...
UnOp     t = op a          // neg/not/seqz...
Cmp      t = cmp a b
Select   t = select c a b
Load     t = l dev logic
Store    s dev logic v
LoadSlot t = ls dev idx logic
StoreSlot ss dev idx logic v
Batch    ...
Push/Pop/Peek/Poke
Call     // 外提函数的 jal / ra 调用
Yield/Sleep/Hcf
Br       j label
BrCond   b<cmp> a b label
Ret
```

数据流分析（反向）：

- `live-out[b] = ∪ live-in[s]`
- `live-in[b] = use[b] ∪ (live-out[b] \ def[b])`

---

## 5. 优化通道

> **2026-10-18 复核**：本节逐条对照了 `internal/opt` 的管线、`pkg/ic10` 的候选选择与
> `testdata/bench/fast` 的复现。另外用 `IC10C_SKIP_PASS=<pass>` 在 30 份真实语料上逐个
> 关闭 pass 测量贡献：最大的是 `dce`（+38 行）、`select`（+10）、`threadBranches`（+4）、
> `fuseBranches`（+2）；其余 pass 在语料上没有命中（没有那种形状），不代表没实现。

| 通道 | 作用 |
|------|------|
| 常量折叠 | 编译期计算常量表达式、`hash()` |
| 块内拷贝/常量传播 | 把已知常量、拷贝代入使用点；只代入可重物化（常量）或在该点仍存活的源，避免拉长活跃区间、逼出溢出 |
| 全局常量传播 | must 分析，跨基本块传播常量；**从 ⊤ 起步 + RPO 顺序迭代**，所以事实能跨回边传播（循环里的常量会被折进循环体；用空 map 起步会让未算出的回边抹掉事实、收敛不到） |
| 代数化简 | `x*1`、`x/1`、`x+0`、`x&0`、`min(x,x)`、`select c x x` 等恒等式 |
| 冗余读消除 | 复用更早的设备/槽位/批量读；含跨基本块 CSE 与 `put`→`get` 存储转发。**精确栈失效**：常量 `put db N`/`poke N` 只失效槽 N，`yield`/`sleep` 保留栈读（设备读仍失效）；`push`/`pop` 会移动 `sp`，故让缓存的 `sp` 读失效（全局 CSE 亦然） |
| 公共子表达式消除 | 复用相同表达式（基于可用表达式的全局 CSE，跨基本块，含设备读、交换律归一） |
| 常量分支折叠 | 条件恒真/恒假或两分支相同 → 跳转，未走分支可删（两分支相同这条覆盖 `Br`、`BrSet`、`BrValid`、`BrApprox*`——只查 `Br` 时，`if isUnset(d1)` 这类收敛的分支会留下一条跳向下一行的 `bdns`）。常量传播**也会代入分支终止符**的操作数（`a := 1; if a < 5` → 无条件），否则条件里的变量常量到不了 `foldBranches` |
| 循环不变量外提 | **纯计算**（`Assign`/`Bin`/`Un`/`Cmp`/`Select`）提到 preheader（前置块必须**支配循环头**，否则跳过：入口即循环头、或唯一「外部」前驱是回边时，提前读会读到未定义值）。外提会新增一个 preheader 块，可能**变长**，所以编译器试「开/关」两种取更短（有循环时才试，`NoLICM`）。**设备读不外提**：设备值是外部状态（另一块芯片、玩家、设备自身）随时会变，等待循环靠每次迭代重新读；循环还可能跨 tick（每 128 条暂停），即使循环体里没有 yield/写也会看到新值。曾经按「循环内无该设备写、无 yield」外提，把 `l r0 d1 On; blez r0 wait` 编译成一次性读 + 原地自旋（2026-10-18 修正并发 `TestLICMKeepsDeviceReadsInTheLoop`） |
| 尾块合并 | 相同终结符的块共享相同的指令后缀；regalloc 后再按**物理寄存器**合并一次。默认不合并「结构相同但物理寄存器不同」的尾段；`--merge-renamed-tails` 开启后按结构合并，但要求重命名的寄存器在后缀后死亡且 live-in 读同色（见 [`tail-merge.md`](tail-merge.md)）。**当前该开关对产物无可观测效果**（IR 会合并，但 codegen 布局已复用尾段；2026-10-18 复核：30 份真实语料开/关产物逐字节一致） |
| 死存储消除 | 覆盖前无读取的芯片栈写（`put`/`poke`，常量地址）；跨基本块用栈槽活跃性分析。默认栈持久故退出时全部存活；`private-stack` 下放宽（`yield` 不再是屏障，退出不必存活） |
| 死代码消除 | 活跃性驱动的纯指令删除、不可达块删除 |
| 分支融合 | 块终止 `Br` 的条件若由同块单次使用的 `Cmp` 定义，则折进分支并删 `Cmp`（`seq`/`seqz` + 分支 → `beq`/`bne`/`beqz`/`bnez`） |
| 分支目标穿透 | 条件分支的后继若是「空块 + 无条件跳转」，就把边直接指到最终目标。`if cond { goto L }` 落到 lowering 里正是这种空块；不穿透时回边会编译成 `b<反向> 跳过` + `j L` 两条（前向目标因为落在 fall-through 上已经被吸收）。实测：一份 119 条指令的圆盘控制脚本反编译→重编译多出 7 条 `j`，穿透后与手写版持平 |
| 跳转穿透 | 只有 `j` 的空块链（`j` 到 `j`）直接指到最终目标；与「分支目标穿透」互补：这条管无条件跳转，那条管条件分支的后继 |
| 非负事实折叠 | 由分支守卫推得 `x >= 0` 后，可省掉被判据蕴含的比较：`x >= 0 && x > y`（已知 `y >= 0`）只留后者，`x >= 0` / `x < 0` 在已知非负时折成常量 |
| 常量查表内联 | `T[const]` 直接内联为字面量；与不折叠的产物比较取 runtime 更短者（`--unsafe`/`--no-data-check` 下不折叠） |
| 用户栈提升（mem2reg） | 仅 `private-stack`：常量用户槽提升为虚拟寄存器，删除其 `get`/`put`/`poke`；寄存器与栈一样跨 tick 保留。**别名安全**：`pop`/`peek` 按 `sp-1` 读栈，与绝对用户槽共用同一内存，所以先对 `sp` 做常量传播（`sp = N` / `push` / `pop`；算不出则放弃提升），并**不提升**被 `push` 写过的槽；若某个 `pop` 会在该槽**已写入之后**读到它，则该槽留在内存（`peek` 出现时仍整体保守禁用） |
| push/pop 消除 | 仅 `private-stack`：同块内成对 `push`/`pop` 删除并把被压值转发给 `pop` 目标（块内不得有 `peek`/动态栈访问） |
| pop 批量折叠（bank） | 连续 **≥5** 个 `pop()` 时降为 IC10 `rrN` 惯用法：占一段连续物理寄存器，发 `move rC start` / `pop rrC` / `add rC rC 1` / `ble rC last body`（4 行，任意 N）。只对**单函数**程序生效（无外提函数）——`reserveRegs` 是按函数记录的，别的函数分配器不会知道要避开。寄存器保留可能加重另一些值的溢出，故编译器比较两种产物取更短者（内部 `NoPopBank`） |
| 重复设备写消除 | `--redundant-device-writes`（默认关闭）：删除同一段直落代码内重复的同值常量设备写；改变可观测写序列 |
| 小循环展开 | 常量次数、无调用、体小的 `for` 循环展开，使 `Table[i]` 等常量下标折叠为单条 `get` |
| 跳转表派发 | `--jump-table`（默认关闭）：稠密整数 `switch`（≥8 case、单一语句体）降为界检查 + `jr` 计算跳转 + `j` 表。**它换的是派发速度，不是行数**：每 case 的 `j` 表项加上界检查，行数通常持平或更贵（实测 10 case：链 32 行/最坏 14 → 跳表 38 行/最坏 11）；`fast-statemachine.md` 也因此不推荐在 `--fast` 下用它 |
| 状态机派发（`--fast`） | 常量 case 按体估计成本**降序**排（minimax 最坏路径）；≥5 个整数常量 case 的 tag switch 降为**平衡比较树**（序比较节点复用分支融合、每叶等值复核 → 小数/NaN/越界照旧落 default）。两种形态都是 `--fast` 候选池的独立维度，由 tick 评分择优；range/重复值不触发（docs/fast-statemachine.md P3） |
| `--fast` 模式 | 优先**每 tick 速度**而非体积：候选按「两次 yield 间最坏指令数 → 未证明的间接跳转数 → 每轮 tick 数 → 行数 → 字节」评分（`internal/tick` 分析，按产物 memoize），并放宽循环展开、启用上述派发转换；激进展开超预算自动回落到入预算候选并发 `fast-fallback` 告警（docs/fast-statemachine.md P0/P2） |
| 内联 / 外提 | 按体积决策：内联调用点，或把多次调用的函数编译成 `jal` 子程序（含非叶子，D3a）；带设备实参的函数外提时端口以寄存器传递、函数体用 `drN` 访问；常量实参调用点可保持内联折叠，也可一起外提，两种形态都由大小模型取更短者 |
| 尾调用 | 返回块只做一次跳转的 `Call` 改写为「设 `ra` = 目的地 + 跳转到被调体」（`StoreSpecial ra` + `Jmp`），被调体的 `j ra` 直接回到目的地；被调体恰好紧邻布局时省掉跳转，每处省 1 行。外提体已内联其全部调用，`ra` 唯一安全 |
| 比较-分支融合 | `if a<b` → `bge`，省一条比较 |
| select 化 | 同左值赋值的 `if-else` → `select`；每个分支可以是单条赋值、拷贝链（`t = x; dst = t`，解析为 `x`）或空（值原样直通 `dst`） |
| min/max 折叠 | `if a<b { x=a } else { x=b }` 经 select 化后是 `slt`+`select` 两条，折成一条 `min`（`>` 与交换形式同理为 `max`）。**NaN 门控**：两个操作数必须在 `ir.NaNInfo` 分析下可证明非 NaN —— min/max 传播 NaN，而比较形式对 NaN 为假、落 Else。并列（±0）的取值在 VM（`math.Min`）与游戏（C# `Math.Min` 取第二个）之间可能不同，只有显式 ±0 操作数才能观察到。语料 127 份 0 命中，纯能力补充 |
| 逻辑化简 | `&&`→`min`、`||`→`max`、`!`→`seqz`（含无副作用的用户函数调用） |

> **优化不保证更小**：传播/外提可能拉长寄存器活跃区间、逼出溢出。因此优化版接近
> （余量 16 行内）128 行且存在溢出、或超限/编译失败时，编译器会另行构建一份
> **未优化**版并保留更短、可编译者（`IC10C_NO_OPT=1` 时本就不优化，跳过该回退）。

> **尚未实现**：强度削弱。以**动态指令数**为目标的优化已经实现 —— `--fast`（v0.8.55）
> 把「两次 yield 之间的最坏指令数」放在第一位（见 [`fast-statemachine.md`](fast-statemachine.md)）。
> 实测：`s30_dispatch` 32 行/13 tick → 38 行/10 tick；`var12_2` 50/16 → 61/9。

> 优化目标函数**随模式而变**：默认模式**优先减少行数，其次减少字节数**（某些变换如常量提为
> `define` 会增加行但减少字节，由大小模型决策）；`--fast` 按 tick 成本优先
> （最坏每-tick 指令数 → 间接跳转 → 每轮 tick → 行 → 字节）。

---

## 6. 寄存器分配

### 6.1 活跃区间

- 每条指令的 `live-in` / `live-out`。
- 虚拟寄存器 `v` 的区间 = `[首次定义位置, 最后使用位置]`。

### 6.2 图着色（Chaitin-Briggs）

1. 由活跃性构造干涉图（同时在活的两个虚拟寄存器之间连边）。
2. 优先合并拷贝相关的寄存器（union-find，仅在不冲突时），消除 `move`。
3. 简化 / 溢出 / 着色：优先分配到编号最小的空闲物理寄存器 `r0..r15`，
   复用率最高；无法着色时按代价选择溢出。

### 6.3 合并

- 对 `move` 的源/目的，若区间不冲突则合并到同一物理寄存器。

### 6.4 溢出

寄存器压力超过可用寄存器数（16 减去 `reserveRegs` 保留的物理寄存器）时发生。
溢出槽从数据段下方固定高地址向下分配，默认用宿主栈 `get/put db` 读写：

- **`get/put db`（默认）**：每次加载 1 行，且不需要暂存寄存器，因此溢出时仍可
  用满 16 个寄存器。
- **`--spill stack`（回退）**：固定地址 `poke` 写入，读取时恢复 `sp` 后 `peek`
  （每次加载 5 行），并保留 `r15` 作暂存。

分配器按轮迭代：着色失败 → 溢出代价最低的值 → 重新着色，直到收敛。溢出过程
自身产生的短命临时值代价被抬高，避免反复溢出它们（否则不收敛）。

### 6.5 保留寄存器

- `ra`：IC10 返回地址，不参与分配。
- `sp`：栈指针，不参与分配。
- 仅当使用外提（`jal`）时才需要 `ra`。
- `reserveRegs(lo, hi)` 声明的物理寄存器不参与分配，供 `ireg`/`setIreg`
  （`rrN`）间接访问——这是安全使用间接寄存器的前提。

### 6.6 寄存器压力与栈预算报告

`stats` 输出峰值活跃寄存器数（`peak live`）与溢出槽数（`spills`），便于定位溢出。

`stats` 还把 512 槽持久栈分成两个区：

| 区 | 槽位 | 归属 |
|----|------|------|
| 用户栈 | `[0, userLimit-1]` | 用户 `push/pop`、`peek/poke`、`db.stack[addr]`、`get/put(db, addr)` |
| 编译器栈 | `[userLimit, 511]` | 数据段（栈顶）+ 寄存器溢出槽（数据段下方） |

默认**固定**用户上限 `--user-stack N`（默认 128，`icg.userStack`）；`--dynamic-stack`
则改为动态边界 `compilerBase = 512 - DataSize - Spills`（`middle` 布局为
`FixedDataBase = 256`）。报告分两行输出：

```
stack user   1 / 128 (fixed, max slot 0)
stack comp   9 @ [503..511] (data 9 + spills 0)
```

- `stack user`：**用户实际用到的槽位个数** `/` 用户上限。括号里是边界模式
  （`fixed`/`dynamic`）与最高槽位（位置约束看最高槽，个数只是用量）。
  无界（循环中 `push` 无配对 `pop`）时显示 `unbounded`。
- `stack comp`：编译器占用（数据段 + 溢出槽）及其实际槽位区间。
- 用户绝对地址落在用户上限及以上时**编译报错**；动态地址无法静态验证，
  只在报告中标记，不作为错误。
- 动态开关：CLI `--dynamic-stack`（默认关）、`--user-stack N`，环境变量
  `IC10C_DYNAMIC_STACK` / `IC10C_USER_STACK`，VS Code `icg.dynamicStack`
  （默认关）与 `icg.userStack`（默认 128），以及文件 pragma
  `// icg: dynamic-stack`（显式 `--dynamic-stack` 或**非默认** `--user-stack`
  优先；默认 128 视为未设置）。固定模式下若数据段 + 溢出放不下编译器区，
  同样报错。`ic10c decompile` 对使用高位栈槽的旧脚本会自动加上该 pragma，
  使产物无需额外开关即可编译。

### 6.7 分区带来的优化

- **常量查表折叠**：`T[const]` 编译期已知，直接内联为字面量（`get r db base`
  整行消失）；编译器同时尝试折叠/不折叠两种产物，取 runtime 行数更短者
  （`--unsafe` / `--no-data-check` 下不折叠，以保留对栈的原始读取）。
- **精确栈失效**：`put db N` / `poke N`（常量地址）只失效槽 N 的缓存读，
  不再清空所有 `db` 读；`yield`/`sleep` 只失效设备读、保留栈读（栈只由本程序
  写）。因此 `get db N` 的公共子表达式消除和 store-to-load 转发更有效。
- **分支融合**：块终止 `Br` 的条件若由同块单次使用的 `Cmp` 定义，则把比较
  折进分支并删除 `Cmp`（`seq`/`seqz`/`sne`/`snez` + 分支 → `beq`/`bne`/`beqz`/
  `bnez`）。`switch` 的 case 比较和带括号的 `if` 都受益。

### 6.8 栈私有标记

持久栈跨 tick、跨换代码保留，默认可能被后继程序（loader→runtime 交接、手动
换程序）读取，因此对栈的“删/并写入”类优化默认关闭。用**文件 pragma** 声明
用户栈只属于本程序：

```
// icg: private-stack    // 用户栈私有：允许寄存器提升
// icg: shared-stack     // 用户栈共享（保守，默认用于多芯片）
// icg: dispatch=tree    // switch 走二分比较树派发（P3b；默认模式下用行数换每-tick 最坏）
```

- 默认：**单芯片 → private**，多芯片 → shared（`chip` 块存在时）。pragma 覆盖。
- `private-stack` 下启用：
  - **mem2reg**：常量用户槽提升为虚拟寄存器，删除其 `get/put/poke`；跨 tick 状态仍正确。
    对读先于写的槽会在新的 prologue 入口显式发 `Const 0` 初始化（回边跳回原入口不会再次清零），
    不依赖寄存器初值。
  - **push/pop 消除**：同块内成对的 `push`/`pop` 删除并把被压值转发给 `pop` 的
    目标（块内不得有 `peek`/动态栈访问）。
  - **放宽 `deadStores`**：`yield`/`sleep` 不再把用户栈槽标 live（只对**芯片自己的
    `db` 栈**生效；设备栈 `d0.stack` 仍共享可观测，保持保守）。
- 这些优化都作为**候选**参与“取 runtime 行数更短者”的比较，保证不增行。

### 6.9 可选：重复设备写消除

`--redundant-device-writes`（环境变量 `IC10C_REDUNDANT_DEVICE_WRITES=1`，
VS Code `icg.redundantDeviceWrites`）会删除**同一段直落代码**内、中间无读/屏障的**同值常量
设备写**。直落代码沿「无条件跳转、且目标块只有一个前驱」的块链展开，所以**内联展开的
连续函数调用**（每个调用会被内联器放进各自的块）之间的重复写也会被删；遇到分支、汇合、
`yield`/`sleep`、设备读或非常量设备写即重置。它省行，但会改变可观测的**写序列**，与差分
测试 `TestDifferentialRandom` 的“写序列完全一致”契约冲突，因此**默认关闭**。
设备可能对重复写有边沿行为，启用前请确认对目标设备安全。

---

## 7. 指令选择要点

| 源构造 | 目标 |
|--------|------|
| `a + b` | `add d a b` |
| `if a < b { ... }` | `bge a b Lelse` + body |
| `if isSet(d) { ... }` | `bdns d Lelse` + body（`isUnset`/`!` 取反为 `bdse`；省掉一条 `sdse`）。设备实参可为运行期寄存器/id（`bdns r?`），如从栈 `pop` 出来的 ReferenceId |
| `if c { x = 1 } else { x = 0 }` | `select x c 1 0` |
| `c ? a : b` | `select d c a b` |
| `!a` | `seqz d a` |
| `a && b`（无副作用） | `min d a b` |
| `a \|\| b`（无副作用） | `max d a b` |
| `if c1 && c2` / `if c1 \|\| c2`（两侧是比较或 `isNaN`） | 短路成两条 `b<cond>`（`fuseBranches` 去掉 `min`/`max` 与比较行） |
| `if isNaN(x)` | `bnan x Lelse`（`isNotNaN`/`!isNaN` 对调目标；IC10 无 `bnanz`） |
| `d0.On` | `l d d0 On` |
| `d0.On = v` | `s d0 On v` |
| `d.slot[i].X` | `ls d d i X` |
| `d.slot[i].X = v` | `ss d i X v` |
| `d.channel[c][n]` | `l d d:c Channel<n>` |
| `d.stack[i]` / `d.stack[i] = v` | `get d i` / `put d i v` |
| `read(d, lt)` / `write(d, lt, v)` | `l r d (r_lt)` / `s d (r_lt) v` |
| `readById(id, lt)` / `writeById(id, lt, v)` | `l r (id) (r_lt)` / `s (id) (r_lt) v`（默认；`--legacy-by-id` → `ld`/`sd`） |
| `readDev(i, lt)` / `writeDev(i, lt, v)` | `l r drN (r_lt)` / `s drN (r_lt) v` |
| `readDevSlot(i, n, slt)` / `writeDevSlot(i, n, slt, v)` | `ls r drN n slt` / `ss drN n slt v` |
| `ireg(p)` / `setIreg(p, v)` | `move r rrN` / `move rrN r`（`p` 为常量时直接寻址 `rN`，需 `reserveRegs` 覆盖） |
| `batch.read(...)` | `lb ...` |
| `sorter.*` / `printer.*` | 编译期按位段打包为常量（再 `put` 到设备栈） |
| `yield()` | `yield` |

立即数策略：IC10 多数指令允许立即数操作数，常量直接内联，避免额外 `move`。

**特殊寄存器算术折叠**：`sp`/`ra` 可作为算术目标，所以 `sp = sp - 4` 直接发
`sub sp sp 4`，不经过临时寄存器。`internal/codegen` 在行号回填前把
`t = a op b; sp = t`（以及带 `sp` 读取的 `t1 = sp; t2 = t1 op b; sp = t2`）折成单条，
`<op>` 可以是二元、一元（`neg`/`not`/`seqz`）或 `select`，前提是临时寄存器/被读的
特殊寄存器**全局只有这一处使用**（见 [`backlog.md`](backlog.md) D4）。

**间接寄存器/特殊寄存器操作数折叠**：`rrN` 与 `sp`/`ra` 既是合法的目标操作数也是
合法的源操作数，所以 `t = a op b; rrP = t` 折成 `a op rrP b`，`u = ireg(rrP); d = u op b`
折成 `d = rrP op b`。源折叠同样适用于把单次使用的读直接喂给设备写（`s` / `ss` /
`sd`）、内建调用（`poke`/`put`/…）和 `select`——`u = sp; s db Setting u` 折成
`s db Setting sp`，`u = sp; poke u v` 折成 `poke sp v`。另外 `select` 也支持写 `sp`/`ra`
（`t = select c a b; sp = t` → `select sp c a b`）。**分支与比较的操作数**同样折叠：
`u = sp; bgtz u L` → `bgtz sp L`，`u = ireg(rrP); beqz u L` → `beqz rrP L`，
`u = sp; d = u > 5` → `sgt d sp 5`（分支折叠由 `codegen.foldLoadTerminator` 在终止符处完成）。
折叠会跨过 lowerer 为变量产生的一次拷贝（`v = sp; x = v; poke x 1` → `poke sp 1`），前提是该拷贝的
目标只被消费一次。前提都是临时寄存器全局单次使用、值必须紧邻其消费者（中间没有写）、且消费者确实
读它。折叠还跨过被
当作 fall-through 省掉的块边界：块 `b` 无条件跳到布局上的下一个块、且该后继只有 `b` 一个前驱
时，后继的指令会拼进折叠窗口（`select` 的结果被下一块写进 `sp` 就属于这种）。这是反编译
「间接寄存器组」与栈机器程序能压进 128 行的关键（见 [`backlog.md`](backlog.md) D6、
[`special-reg-operands.md`](special-reg-operands.md)）。

**空分支清理**：目标就是下一行的 `j`/条件分支（两支落到同一处）会被删除；条件分支按助记符前缀识别，所以没有逆指令的 `bdnvl`/`bdnvs` 也覆盖。跳转表条目
（`j <case>`，按索引寻址）和调用（`jal`、`b<cond>al`）不参与该清理；清理会迭代到不动点，
因为删行可能让别的分支的目标变到相邻行。

---

## 8. 内建表

以 Go 源码形式存放在 `internal/builtin`：

- **逻辑类型表 / 槽位类型表**：`On` `Temperature` `Setting` ... 与 `Occupied` `Mature` ...，用于校验设备属性与槽位属性。
- **批量模式表**：`Average`(0) `Sum`(1) `Minimum`(2) `Maximum`(3) `Count`(4)。
- **游戏枚举表**（`GameEnums` / `EnumConstants`）：`SorterInstruction` / `PrinterInstruction` / `SlotClass` / `GasType` / `LogicSlotType` 等；未知 `Enum.Member` 原样输出。
- **数学常量表**（`RawConstants`）：`pi` / `deg2rad` / `rad2deg` / `epsilon`，原样输出。
- **prefab hash 表**：预制体名 → 显示标题，hash 即 CRC-32。

逻辑类型、槽位类型与游戏枚举表不是手工维护：`tools/genenums` **从游戏
`Assembly-CSharp.dll` 生成** `internal/builtin/gameenums_gen.go`（纯 Go 的
ECMA-335 解析，无需 .NET SDK、无需启动游戏），`LogicTypes` / `SlotTypes` /
`EnumConstants` 在 init 时由它派生。游戏更新后 `go run ./tools/genenums`
重新生成并提交即可，漂移由 `internal/builtin/gameenums_test.go` 拦截。详见
[`target-ic10.md` §5.8](target-ic10.md#58-枚举表同步生成器)。

---

## 9. 工具链

| 子命令 | 功能 |
|--------|------|
| `ic10c build <file.icg>` | 编译并输出 IC10 到 stdout |
| `ic10c run <file.icg>` | 编译并在内置 VM 中运行（`--steps`/`--ticks`/`--set`/`--seed`/`--strict`/`--dump`/`--json`/`--trace`） |
| `ic10c stats <file.icg>` | 行/字节/寄存器/栈预算报告 |
| `ic10c size <file.icg>` | 按函数拆分行预算（体积剖析） |
| `ic10c fmt [-w] <file.icg>` | 格式化源码（保留注释、`const`/`var` 分组、空行、`data` 表与 `switch ... table`；`-w` 原地写回） |
| `ic10c disasm <file.ic>` | 反汇编旧 `.ic`（解析跳转目标为标签） |
| `ic10c decompile [-s] [-o out.icg] <file.ic>` | 反编译为 `.icg`；`-s` 尝试结构化 |
| `ic10c minify [-w] [-o out] <file.ic>` | 压缩现有 IC10 行数（去注释/内联 define/去标签/去不可达） |
| `ic10c lex <file.icg>` | 打印词法单元（调试） |
| `ic10c ast <file.icg>` | 打印 AST（调试） |
| `ic10c lsp` | 启动 LSP（stdio） |
| `ic10c help [command]` | 帮助（中英双语） |

环境变量：`IC10C_LANG`（输出语言）、`IC10C_NO_CHECK`（关闭 logic type 校验）、`IC10C_NO_OPT`（关闭优化，调试用）、`IC10C_NO_OUTLINE`（关闭函数外提）、`IC10C_EXTRACT_SETUP`（外提一次性设置写入，同 `--extract-setup`）、`IC10C_MAX_LINES` / `IC10C_MAX_BYTES` / `IC10C_MAX_LINE`（覆盖 IC10 编辑器上限，默认 128 / 4096 / 90；也可用 `--max-lines` / `--max-bytes` / `--max-line`，VSCode `icg.maxLines` / `icg.maxBytes` / `icg.maxLine`）。

配套：

- VSCode 扩展（TextMate 语法高亮 + 无依赖 LSP 客户端），见 `editors/vscode`
- LSP：诊断、补全（逻辑类型/内建函数/设备端口/预制体，含按调用参数位置的上下文补全）

---

## 10. 目录结构

```
ic10go/
  go.mod
  README.md
  QUICKSTART.md
  docs/
    spec.md
    architecture.md
    target-ic10.md
    data-segment.md
  cmd/ic10c/
    main.go
  internal/
    source/       // 位置、文件、注释
    diag/         // 诊断
    token/
    lexer/
    ast/          // AST + 打印机/格式化
    parser/
    sema/         // 名字解析、常量求值、函数体类型检查
    ir/           // 指令、块、CFG、终结符接口、校验器、共享分析
    lower/        // AST → IR、内联 / 外提
    opt/          // 优化通道
    regalloc/     // 图着色 + 拷贝合并 + 溢出
    codegen/      // 指令选择、布局、绝对行号、限额校验
    builtin/      // logic type / 内建函数 / CRC-32
    ic10asm/      // IC10 文本共享词法（分词/分支/标签）
    disasm/       // IC10 注释清单
    decomp/       // IC10 → .icg 反编译（含结构化）
    lsp/          // 语言服务器
    vm/           // 测试用最小解释器
  pkg/ic10/       // 公开 API（Compile/Format/StatsOf/DataLoader/DataStats/MaxStackDepth）
  experiments/    // 数据段原型与真机测试脚本
  editors/vscode/ // VSCode 扩展
  testdata/
    golden/       // 源 → 期望 IC10
    programs/     // 端到端 .icg 程序
    ic10/         // 真实 .ic 脚本（反编译测试）
```

---

## 11. 里程碑（M0–M6 已实现）

### M0 骨架 ✅
- `go.mod`、`cmd/ic10c` 骨架
- token / lexer / ast / parser（表达式与基础语句）
- 诊断基础设施

### M1 单函数编译 ✅
- `const` / `var` / `:=`
- 算术、比较、位运算
- `if` / `for` / `switch` / `break` / `continue` / `return`
- 设备属性读写、`yield` / `sleep`
- 活跃性分析 + 图着色（Chaitin-Briggs）+ 拷贝合并 + 溢出
- 逆后序布局、绝对行号回填
- 128 行 / 4KiB / 90 字符校验

### M2 优化器 ✅
- 块内拷贝/常量传播、全局常量传播（⊤ 起步 + RPO，跨回边）、常量折叠、代数化简
- 冗余设备/槽位/批量读消除（含跨块 CSE、存储转发）、常量分支折叠（常量代入分支终止符）
- 循环不变量外提（纯计算；设备读不外提，开/关取更短）、尾块合并、死存储消除
- DCE、全局 CSE（可用表达式）、比较-分支融合（跨过一次拷贝；`isSet`/`isUnset` → `bdse`/`bdns`、`isLoadValid`/`isStoreValid` → `bdnvl`/`bdnvs`、`isNaN` → `bnan`，设备实参含运行期寄存器/id；`min`/`max` 的 `&&`/`||` 短路）、`select` 化、逻辑化简
- 特殊寄存器/间接寄存器操作数折叠（`sp`/`ra`/`rrN` 折进算术、设备写、内建、`select`、分支、`Cmp`）
- 用户栈提升（mem2reg，含 `pop`/`peek` 别名安全）、连续 ≥5 个 `pop` 的 `rrN` 批量折叠
- 内联 / 外提（按体积取短；设备实参可外提为 `drN`，常量实参可折叠或一起外提）
- 便利语法：`for i := range n` / `for i, v := range Table`、`case lo..hi` 区间、`if`/`switch` 初始化、带标签的 `break`/`continue`
- 单指令比较：与常量 0 比较用 `s*z`/`b*z`；近似比较在条件中融合为 `bap/bna/bapz/bnaz`；`if cond { call L }` 融合为 `b<cond>al`
- 架构加固：终结符统一接口、`ir.Verify` 校验器、`DefUse/Liveness/Dominators` 共享分析、pass 注册表 + 收敛诊断、内建语义单一事实来源（`builtin.Sem`）
- ⏳ 未实现（暂缓）：大小模型与 `define` 决策、强度削弱

### M3 领域特性 ✅
- 槽位 `ls/ss`、通道 `ChannelN`
- 批量 `lb/lbn/lbs/sb/sbn/sbs`
- 栈 `push/pop/peek/poke`、设备栈 `get/put/getd/putd/clr/clrById`（`get/put` 的 device 操作数接受端口 / id / 寄存器）、`dN.stack[addr]` / `id.stack[addr]` 语法糖
- 按 ReferenceId 读写 `readById`/`writeById`（`l`/`s` + ReferenceId 设备操作数；旧版 `ld`/`sd` 用 `--legacy-by-id`）、运行期端口槽位 `readDevSlot`/`writeDevSlot`（`ls/ss drN`）
- 设备栈指令构建器 `sorter.*` / `printer.*`（字段位宽校验）；未知 `Enum.Member` 原样输出、`raw("...")` 逃生口
- `approx/approxZero/notApprox/notApproxZero/logicalNor/isNotNaN`、`isSet`/`isUnset`/`rmap`/`readReagent`、NaN 支持、`ext/ins/sla/srl/rol/ror`
- 底层控制流：`label/goto/call/ret`、`ra/sp`、`ireg/setIreg`、`jump(expr)`
- 动态 logicType：`read(dev, lt)` / `write(dev, lt, v)`
- 动态设备寄存器：`readDev(idx, lt)` / `writeDev(idx, lt, v)`（IC10 `drN`）、`readReagent(idx, mode, key)`（IC10 `lr r? drN`）
- 相对跳转 `--rel-jump`（`jr`/`br*`，默认关闭）

### M4 工具链 ✅
- `fmt`（保留注释、分组、空行、`data` 表与 `switch ... table`；原生 `.ic`/`.ic10` 重排+列对齐）、`stats`、`disasm`
- `decompile`（IC10 → `.icg`，含 `-s` 结构化）
- `minify`（现有 IC10 → 更少行，语义不变：去注释/内联 define/去标签/去不可达）
- `graph`（控制流图 → Mermaid `flowchart`；默认**源码级**：AST 语句/条件/分支，按函数分组，`--level ir` 为 IR 基本块）
- `run`（编译后在内置 VM 中执行，`--steps`/`--set`/`--trace`）
- LSP（诊断 / 补全 / 格式化 / hover / 定义 / 预制体 / 原生 IC10）、VSCode 扩展

### M5 测试用最小解释器（VM）✅
- 主要用途是测试与开发验证，并经 `ic10c run` 暴露给用户调试
- 实现 IC10 指令解释、寄存器、栈、标签/行号
- mock 设备模型（可脚本化读写逻辑类型）
- 端到端测试：`.icg` → 编译 → VM 执行 → 断言设备状态
- 作为优化器的语义回归基准
- 健壮性：操作数 arity 与栈越界返回错误（不 panic）
- 保真：游戏常量（`pi`/`deg2rad`/…）、`LineNumber`、确定性 `rand`、`rmap`、位置无关的 `alias`/`define`、可选严格设备语义；详见 [`vm-improvements.md`](vm-improvements.md)

### M6 多芯片 ✅
- `chip 名字 { ... }`：一个源文件多块芯片，各编译成独立程序（各自 128 行 / 4 KiB 预算与 loader）
- 顶层 `const`/`data`/`func` 为公共区，chip 内声明可遮蔽；顶层 `main` 与 chip 块互斥
- `bus 名字 { 槽位 }` + 每 chip `use 名字 on dev:conn`：命名网络通道（可多连接跨 8 槽）
- `Bus.槽位` → `l/s <dev>:<conn> ChannelN`；唯一写者 / 被读却无写者 / 未绑定 / 超通道校验
- CLI 按芯片写文件、`--chip`、JSON `chips[]`、`stats` 分组；VM `World` 多芯片锁步并按 bus 自动接线
- LSP 按光标所在 chip 隔离补全/签名；VSCode 编译命令弹芯片选择
- 另：超预算时、程序本就需要 loader（`data` 段）时、或 `--extract-setup` 时，把一次性设置写入外提到 loader（`internal/opt/setup.go`）。范围含**循环内每轮无条件重复的常量写**（每 tick 重新断言同一常量通常是冗余的）；**条件臂里的常量写不动**（状态机 `if mode == 0 { d0.On = 1 }` 一旦外提，再次进入该状态就不会置位），同一设备还有别的写者时也不动（loader 先于 runtime 运行，会改变顺序）；**循环里读到的设备也不动**（外提后不再每轮重新断言，读到的可能是别人留下的值）；同步新气体比例逻辑类型
- 详见 [`multichip.md`](multichip.md)

---

## 12. 风险与对策

| 风险 | 对策 |
|------|------|
| 128 行 + 4KiB 双约束导致内联爆行 | 内联 / 外提按体积取短、`size` 体积剖析、`stats` 报告 |
| IC10 操作数限制与分配冲突 | 分配器带约束；必要时引入临时寄存器 |
| 位运算是整数语义（double 的坑） | 规范明确，VM 覆盖测试 |
| `ra` / `sp` 管理错误 | 内联为主、外提仅限叶子函数；VM 回归 |
| 游戏版本导致哈希/枚举漂移 | 内建表独立、可更新 |
| NaN / 无穷语义 | 游戏的比较是**各自独立**的 IEEE 运算（NaN 下 `!(a<b) != a>=b`），算术是纯 IEEE：`x/0 → ±Inf`、`0/0` 与 `x%0` → `NaN`。默认对 ordering 比较**自由取反**（更短）；`--nan-safe`（`Options.NaNSafe`）时只在操作数可证明非 NaN 或经 `isNaN` guard 收窄时才取反（约 +74 行）。单个设备读视为非 NaN（非法读会停机），批量读无匹配时为 NaN。常量非法数学编译期 warning（除零/模零/定义域外/`pinf-pinf`…）：`x/0` 折成 `pinf`/`ninf`，产生 **NaN** 的**不折 `nan` 字面量**（真机上裸 `nan` 取值即停机），保留为运行时指令 |
| 无 VM 时语义验证弱 | M5 最小解释器作为强制测试手段 |

---

## 13. 开发约定

- 所有包提供单元测试；黄金文件放 `testdata/golden`。
- 优化通道必须可通过 flag 单独关闭，便于定位。
- 每次改动跑 `go test ./...` 与 `go vet ./...`。
- 不引入第三方运行时依赖；标准库优先。

---

## 14. 反编译器（`internal/decomp`）

IC10 → `.icg` 的翻译分两步：

1. **扁平翻译**（`Decompile`）：**按游戏规则解析符号** —— `define` 位置无关（用在其定义之前也可，重复定义是 `ExtraDefine`）；`alias` 按源码顺序（前向引用报 `IncorrectVariable`；同名改绑只影响后面的行，运行时用 `jr` 跳过某条 `alias` 并不能"选设备"）。随后把 `r0..r15` 映射为同名变量（先读后写才发 `var`，其余首次赋值用 `:=`；注意 `var rX` 的初值是 `0` 是 `.icg` 的变量语义 —— 不是"清掉上一个程序的残留"，`clr db` 清的是宿主栈，对寄存器无效），控制流翻译为 `label`/`goto`/`call`/`ret`，手写的 `move ra <line>`（返回地址）写回为对应标签（`ra = L49`），`HASH()/STR()` → `hash()/str()`，`$hex`/`%bin` → `0x`/`0b`，已知 prefab 哈希还原为 `hash("Name")`，不支持的指令告警并留注释。
   - **操作数校验**：按游戏元数据的操作数种类（`REGISTER`/`DEVICE`/`DEVICE_ID`/`VALUE`/`LOGIC_TYPE`…）检查每个非跳转操作数；未定义设备名、试剂、越界寄存器或非法字符不再生成非法 `.icg`，而是告警并注释掉该行。被注释的指令不参与寄存器声明。
   - **设备操作数**：`d?`/`db`、端口寄存器 `drN`、ReferenceId 寄存器 `r?` 分别映射到 `read`/`readDev`/`readById`（写同理），`sdse/sdns`、`rmap`、`clr` 接受寄存器/id。
   - **标签**：非法字符替换为 `_`，与 `.icg` 关键字冲突的（如 `return`、`for`）加 `_` 后缀；每个跳转目标都登记清理后的标签名，越界/负数目标作为程序末尾停机，未定义的标签目标告警并注释。
   - **回环预算**：反编译 → 重编译的指令数不得多于原程序（`TestRoundTripInstructionCountDoesNotGrow`；语料里的真实脚本都远低于原版，只有回边曾被这条抓住）。
   - **计算跳转**：`j rX`/`jr rX`/条件分支到寄存器可表达为 `jump(expr)`；但计算**调用**（`jal rX`、`b<cond>al … rX`）没有 `.icg` 形式（`jump` 会丢 `ra`），因此告警并注释。
   - **跳转目标**：`j`/`jal`/`b<cond>` 的操作数是**绝对行号**；`jr` 与 `br<cond>` 是**相对偏移**（译回目标 = 当前行 + 偏移），两类分开解析——把 `bgtz 9`（绝对第 9 行）当成 `brgtz 9`（相对 +9）会得出错误的跳转关系。
2. **结构化**（`DecompileStructured`，`-s`）：
   - 在**分支目标处切分基本块**（保证标签落在正确指令上）。
   - 计算**支配集**与**后支配集**，用最近公共后支配点（LCA）作为 if/else 汇合点。
   - 用 `regionClosed` 校验两分支构成单入口单出口区域；否则回退条件 goto。
   - 循环：只结构化**自然循环**（`(header, end]` 的块不得有区间外前驱）；循环头是 `jal`/`-al` 目标（尾调用状态机）不结构化。回边到循环头时，闩锁块转为 `break`（条件取反），内部块转为 `continue`（无条件回边直接 `continue`）。紧跟在循环之后、恰好成为分支目标的 `-al` 条件调用保持为 `call`，不当作循环出口的 `break`。
   - 健壮性：只含自身终结符的「裸分支」块也登记行号（否则指向它的跳转解析到块 0）；落在空行/仅标签行上的分支目标同样触发切块并发射其合成标签；不退出循环的内层 `if` 在后支配关系退化（无虚拟出口）时仍结构化。
   - 若无法保证每个基本块恰好发射一次，或产物无法编译，自动回退到扁平形式（`ic10.Decompile` 封装了该策略）。
   - 结构化仍是**尽力而为**：无法结构化的循环保留为 `goto`，因此不会误编译。
   - **栈边界**：旧式手写 IC10 常用整块 512 槽栈。翻译后若只因超出默认 `[0..127]` 用户区而编译失败、加上 `// icg: dynamic-stack` 就能编译，`ic10.Decompile` 会自动加上该 pragma，使产物在 CLI 与编辑器里默认即可编译。
   - **宿主栈共享**：反编译产物总是带 `// icg: shared-stack`。原程序可能是多芯片系统里负责往 `db` 栈发布数据的一环，而编译器对单芯片程序默认 `private-stack`，会把"本程序从不读回"的宿主栈写当死存储删掉（一个 `put db N v` 装载器会编译成空程序）。
   - **间接寄存器组**：IC10 的 `rrN` 在运行期才决定寄存器号，而 `.icg` 把寄存器建模为变量、分配器可以放到任意物理寄存器，两者会不一致。`bank.go` 用小型抽象解释（寄存器取已知整数或未知，`sp` 当 16 号寄存器跟踪，条件未知的分支两条边都走）算出指针能命中的寄存器范围 `[lo, hi]`，翻译时发 `reserveRegs(lo, hi)` 并把该范围的读写写成 `ireg(N)` / `setIreg(N, v)`，与手写端口一致。任何动态间接访问的指针无法定界时报一条 warning（该程序不在往返测试的覆盖内），而不是静默产出可能错的代码。
   - **多层间接引用**：IC10 每多一个前导 `r` 就多解引用一次（`rrN` = rN 指到的寄存器，`rrrN` = 再解一层；指针值须在 0..15，否则报错——游戏文档如此，**真机已验证：`testdata/bench/ingame/s65_ireg.json`**，运行期指针 → `rrN` 写读，真机 + VM 差分 4/4）。读取写作嵌套 `ireg(...)`（`rrrN` → `ireg(ireg(rN))`），写入的指针链少一层（`rrrN` → `setIreg(ireg(rN), v)`，因为 `setIreg` 的参数是"目标寄存器号"）。bank 分析沿已知值把整条链走一遍，链上每个寄存器都要保留（都会被物理读写）。
   - **标签当值**：IC10 允许把标签当作值，取它的行号（游戏与 VM 都已验证：注释/空行都计数）。译为 `.icg` 的 `rX = <label>`（赋值）与分支条件里的标签操作数，由编译器按自己的布局解析（原程序与重编译的绝对行号可以不同，各自自洽）。标签块自己没有行时（只是跳转到下一块），`codegen.labelLine` 沿 `Jmp`/`Goto` 找到第一条真正发射的行；找不到才报 internal error。

`ic10code/` 里的真实脚本（作者自有 + 本地保留的第三方脚本，后者缺失时自动跳过）都会做**反编译 → 重编译 → 设备写入序列对比**（`TestIc10CodeRoundTrip` / `TestIc10CodeRoundTripStructured`，扁平与结构化各一遍，且各自跑固定设备值 + 若干随机种子）与 **minify 等价性**（`TestMinifyIc10Code`；minify 在展开 define 会超行宽时自动保留 define）。

---

## 15. 持久栈数据段

IC10 的栈是持久的（跨 tick、跨换代码保留），`.icg` 用它当**数据段**：

- **语法**：顶层 `data Name = [ ... ]`；元素为编译期常量（数字、`hash("...")`、
  游戏枚举名如 `LogicType.Open`，渲染成 IC10 字面量）。
- **寻址**：`Table[i]` → `get(db, base + i)`（`internal/lower`），索引可为变量。
- **布局**（`internal/sema.assignData`）：
  - `top`（默认）：数据段在栈顶 `base = 512 - size`，寄存器溢出从 `base-1` 向下；
  - `middle`：数据段固定槽 `256`，溢出从 `511` 向下，重叠则报错。
  版本哨兵占数据段首槽（`--no-data-check`/`--unsafe` 时仍写入，仅 runtime 不校验）。
- **loader**：`internal/codegen` 之外由 `pkg/ic10.DataLoader` 生成，输出
  `put db addr value`（`--data-access stack` 时为 `poke addr value`）。
- **runtime 校验**：`lower.emitDataCheck` 读哨兵并与数据内容派生的版本比对，
  不符则跳转到 `max-lines + 1`（默认 129）停机。
- **`switch ... table` / `--auto-table`**：`internal/sema.buildTableSwitch` 把
  「常量 → 常量」的密集整数分支转成数据表，lower 为边界检查 + 查表。
- **冲突检查**：`pkg/ic10.MaxStackDepth` 在 CFG 上静态求 `push` 最大深度；
  `DataStats` 提示 `poke` 越界；`ic10c stats` 汇总。
- 细节与真机验证见 [`data-segment.md`](data-segment.md) 与
  `experiments/data-segment/`。
