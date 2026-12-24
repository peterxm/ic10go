# Quickstart

本指南带你从零开始用 `.icg` 编写并编译 Stationeers IC10 程序。约 5 分钟。

## 1. 环境要求

- Go 1.27+
- Stationeers 游戏（可选，用于实际粘贴运行）

## 2. 构建

```bash
git clone https://github.com/peterxm/ic10go
cd ic10go
go build -o ic10c ./cmd/ic10c
```

或直接运行：

```bash
go run ./cmd/ic10c build examples/hello.icg
```

## 3. 第一个程序

新建 `blink.icg`（仓库内已有同样的 [`examples/hello.icg`](examples/hello.icg)）：

```go
// 每 tick 把电池电量写入显示屏
func main() {
    for {
        yield()
        d1.Setting = d0.Ratio
    }
}
```

编译：

```bash
./ic10c build blink.icg
```

输出（可粘贴进游戏内 IC10 编辑器）：

```
yield
l r0 d0 Ratio
s d1 Setting r0
j 0
```

## 4. 常用命令

```bash
ic10c build  <file.icg>        # 编译并输出 IC10 到 stdout（需要 loader 时自动写 <file>.data.ic）
ic10c run    <file.icg>        # 编译并在内置 VM 中运行（无需进游戏）
ic10c stats  <file.icg>        # 行/字节/寄存器 + 用户/编译器栈预算报告
ic10c graph  <file.icg>        # 源码级控制流图（Mermaid，可粘贴/预览）
ic10c fmt    [-w] <file.icg>   # 格式化源码（-w 原地写回）
ic10c disasm <file.ic>         # 反汇编注释旧 IC10
ic10c decompile <file.ic>      # 将 IC10 反编译为 .icg（-o 输出到文件）
ic10c minify <file.ic>         # 压缩现有 IC10 的行数（去注释/内联/去不可达）
ic10c lsp                      # 启动语言服务器
ic10c lex / ast <file.icg>     # 调试：打印词法单元 / AST
```

帮助支持中英双语（默认跟随 `$LANG`，也可用 `IC10C_LANG` 或 `-L` 指定）：

```bash
ic10c help              # 总体帮助
ic10c help build        # 单个命令的详细帮助
ic10c build -h          # 同上
ic10c -L en --help      # 强制英文
ic10c -L zh --help      # 强制中文
```

编译到文件：

```bash
./ic10c build blink.icg > blink.ic
```

在内置 VM 中运行（无需进游戏）：

```bash
./ic10c run blink.icg
# 用 --set 预置设备值，--steps 限定步数，--trace 打印每条执行的指令
./ic10c run --steps 500 --set d0.Temperature=350 --trace ctrl.icg
```

压缩已有 IC10 脚本的行数（语义不变）：

```bash
./ic10c minify old.ic            # 输出到 stdout
./ic10c minify -w old.ic         # 原地写回
./ic10c minify --keep-defines -o small.ic big.ic
```

`minify` 只做行级压缩（删注释 / `alias` / `define` / 未用标签、内联、删不可达）。
脚本本身没有冗余时它不会更短：一份 128 行、119 条指令的圆盘控制脚本 `minify` 后仍是 119 条
—— 真正的空间在编译器的指令选择（例如回边 `if … { goto L }` 是否折成单条分支），不在 `minify`。

检查是否超出 IC10 限制：

```bash
./ic10c stats blink.icg
# lines        4 / 128
# bytes       39 / 4096
# max line    15 / 90
# registers    1 / 16
# peak live    1 / 16
# stack user   0 / 128 (fixed)
# stack comp   0 (unused)
```

## 5. 语法速览

### 常量与变量

```go
const MaxTemp = 23c       // 摄氏；编译期换算为开尔文 296.15
const MaxPre  = 20.1MPa   // 兆帕；编译期换算为千帕 20100
const (
    PreMax = 45000
    PreMin = 40000
)

func main() {
    var on = 0
    t := d1.Temperature   // := 自动推导
    on = 1
    d0.On = on
}
```

> 单位后缀（编译期换算）：温度 `c`/`f`/`k` → 开尔文；压力 `Pa`/`kPa`/`MPa`/`GPa`/`bar`/`psi` → 千帕；功率 `W`/`kW`/`MW` → 瓦；时间 `ms`/`s`/`min`/`h` → 秒；比例 `50%`/`30pct` → `0.5`/`0.3`；角度 `deg` → 弧度、`rad` 为基准。

### 设备读写

```go
t := d0.Temperature        // l r d0 Temperature
d0.On = t > 300            // s d0 On (...)
m := d2.slot[0].Mature     // ls r d2 0 Mature
d2.slot[0].Harvest = 1     // ss d2 0 Harvest 1
d0.channel[0][3] = t       // s d0:0 Channel3 t
d0.stack[0] = 123          // put d0 0 123（设备内部栈）
v := d0.stack[0]           // get d0 0
```

### 控制流

```go
if t > MaxTemp {
    d0.On = 0
} else if t < MinTemp {
    d0.On = 1
}

for i := 0; i < 10; i++ {
    sum += i
}

for i := range 10 {          // i = 0..9
    sum += i
}

for i, v := range Display {  // 遍历 data 表
    sum += v
}

for d0.Activate {
    yield()
}

switch mode {
case 1:
    d1.On = 1
case 2, 3:
    d1.On = 0
default:
    d1.On = -1
}

if x := d0.Setting; x > 0 {  // 带初始化
    d1.On = 1
}

switch x := d0.Setting; x {  // 带初始化的 switch
case 0..9:                   // 闭区间 case
    d1.On = 1
}
```

### 函数（编译期内联 / 外提，不支持递归）

```go
func clamp(x num, lo num, hi num) num {
    if x < lo { return lo }
    if x > hi { return hi }
    return x
}
```

### 批量 IO

```go
total := batch.read(hash("StructureBattery"), "Charge", "Sum")
avg := batch.read(hash("StructureBattery"), "Ratio", "Average")
count := batch.read(hash("StructureBattery"), "Ratio", "Count")  // 设备数量
batch.writeName(1220484876, hash("Override"), "Open", 1)
```

> 模式：`Average`(0) `Sum`(1) `Minimum`(2) `Maximum`(3) `Count`(4)，也可用 `LogicBatchMethod.*`。

### 内建函数

```go
yield()
sleep(3)
push(x); y := pop(); z := peek(); poke(0, y)
d2.Mode = rmap(d3, hash("Iron"))
d0.On = isSet(d1)
d0.Setting = approx(x, y, 0.1)
d0.Setting = str("Ready!")
d0.Setting = readById(id, LogicType.Temperature)   // 按 ReferenceId 读（l + ReferenceId）
d0.Setting = raw("SomeGameConstant")               // 原样输出（枚举/关键字逃生口）
```

完整语法见 [`docs/spec.md`](docs/spec.md)。

### 持久栈数据段（进阶）

用 `data` 表把大块常量 / 查表放进芯片的持久栈，突破 128 行预算：

```go
data Display = [ -1301215609, -404336834, 226410516 ]

func main() {
    ore := d1.Setting
    db.Setting = Display[ore-1]     // -> get(db, base + ore - 1)
}
```

```bash
ic10c build app.icg > app.ic                     # runtime 到 stdout，loader 自动写 app.data.ic
ic10c build --data-only app.icg > app.data.ic    # 只生成 loader
```

先在芯片里运行 loader，再用 runtime 覆盖它。`switch x table { ... }` 可把
常量多路分支自动表化。在 VSCode 里不用管这些：右键「编译为 IC10」会自动把
安装代码放进剪贴板、在旁边打开运行代码。详见 [`docs/data-segment.md`](docs/data-segment.md)。

## 6. 一个完整例子（滞回温控）

`hysteresis.icg`：

```go
const (
    MaxTemp = 296.15
    MinTemp = 283.15
)

func main() {
    var on = 0
    for {
        yield()
        t := d1.Temperature
        if t < MinTemp { on = 1 }
        if t > MaxTemp { on = 0 }
        d0.On = on
    }
}
```

编译结果：

```
move r1 0
yield
l r0 d1 Temperature
bge r0 283.15 5
move r1 1
ble r0 296.15 7
move r1 0
s d0 On r1
j 1
```

## 7. 反编译旧 IC10 脚本

把已有的 `.ic` 脚本转成可编辑的 `.icg`：

```bash
ic10c decompile old.ic             # 输出到 stdout
ic10c decompile -o old.icg old.ic  # 输出到文件
```

反编译会：

- 替换 `alias` 与 `define`
- 只对"先读后写"的寄存器发 `var`，其余首次赋值用 `:=`（`var` 的初值是 `0` 属于 `.icg` 的变量语义；`clr db` 清的是宿主栈，不能替代它）
- 用 `label` / `goto` / `call` / `ret` 表达控制流

加 `--structured` 会基于后支配树还原 `if`/`else`/`for`（无法还原的部分自动回退到 goto）：

```bash
ic10c decompile --structured -o old.icg old.ic
```
- 把算术、设备、槽位、批量、栈等映射为对应语法

产物可直接编译回 IC10：

```bash
ic10c build old.icg > old.ic
```

不支持的指令会在 stderr 提示，并在源码里保留为 `// unsupported:` 注释。反编译产物通常行数偏多（含变量声明与标签），可作为迁移起点再手工整理。

## 8. 测试（无需进游戏）

项目自带最小 IC10 解释器，可在测试中执行编译产物并断言设备状态：

```bash
go test ./...
```

例如 `pkg/ic10/vm_test.go` 会编译 `.icg`、在 `internal/vm` 中运行，再检查 `d0.On` 等值。

## 9. 编辑器支持（VSCode）

一键安装扩展（语法高亮 + 片段 + 诊断 + 上下文补全 + 大纲/折叠/引用/重命名/参数提示/快速修复 + 编译预览）：

```bash
go build -o ic10c ./cmd/ic10c     # 1. 准备编译器
sh editors/vscode/install.sh      # 2. 安装扩展
```

然后按 `Ctrl+Shift+P` → `Developer: Reload Window` 重启 VSCode，用 VSCode 打开本仓库目录并编辑 `.icg` 文件即可。

扩展是纯 JavaScript、无需 npm；它通过 `ic10c lsp` 提供诊断与补全。若找不到 `ic10c`，在设置里填 `icg.serverPath`。命令面板里还有 `IC10 Go: Compile to IC10 (data loader included)`（旁边预览产物 + 预算；含 `data` 表时自动处理安装代码）、`IC10 Go: Run in VM`，以及对 `.ic`/`.ic10` 的 `Decompile` / `Minify` / `Annotate` 命令。

详细说明与常见问题见 [`editors/vscode/README.md`](editors/vscode/README.md)。

## 10. 注意事项

- **128 行 / 4 KiB / 90 字符** 是默认硬限制，`ic10c build` 会在超限时报错，`stats` 可提前查看。上限可配置（`--max-lines` / `--max-bytes` / `--max-line` 或 `IC10C_MAX_*`），以跟随游戏变化。
- 输出**不可读**：不生成 `alias`/`define`/注释/空行/标签，跳转默认使用绝对行号（`--rel-jump` 在相对形式更短时才用）。
- **持久栈分区**：用户栈 `[0, 128)`（`--user-stack N` 调整，`--dynamic-stack` 动态）；用户绝对槽位越界编译报错。`stats` 报告 `stack user`/`stack comp`。
- **栈私有**：单芯片默认 `// icg: private-stack`（寄存器提升、`push/pop` 消除）；多芯片或 `// icg: shared-stack` 保持保守。
- **一次性 loader**：`data` 表 / 外提的设置写入写进 loader；超 128 行自动分块（`.data.1.ic`…），按序运行。
- 可选 `--redundant-device-writes`：删除重复的同值常量设备写（省行，但改变写序列）。
- IC10 常见的**尾调用状态机**（如 `gasHeaters` 循环后 `j greenhouseGasCheck`）请改写为结构化循环，因为函数不支持递归（编译期展开 / 外提）。
- 寄存器 `r0..r15` 由编译器按活跃区间自动复用，尽量不落栈。

## 11. 下一步

- 语言规范：[`docs/spec.md`](docs/spec.md)
- 编译器架构与里程碑：[`docs/architecture.md`](docs/architecture.md)
- IC10 目标约束与指令映射：[`docs/target-ic10.md`](docs/target-ic10.md)
- IC10 指令参考：`Stationeers_IC10_参考文档.md`（第三方资料，仅本地保留、未随仓库分发）
