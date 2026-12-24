// Package cli provides localised command help for ic10c.
package cli

import (
	"fmt"
	"os"
	"strings"
)

// Lang is an output language.
type Lang string

const (
	EN Lang = "en"
	ZH Lang = "zh"
)

func (l Lang) String() string { return string(l) }

// ParseLang parses a language tag such as "en", "en-US", "zh" or "zh-CN".
func ParseLang(s string) (Lang, bool) {
	v := strings.ToLower(strings.TrimSpace(s))
	v = strings.ReplaceAll(v, "_", "-")
	switch {
	case v == "en" || strings.HasPrefix(v, "en-") || v == "english":
		return EN, true
	case v == "zh" || strings.HasPrefix(v, "zh-") || v == "chinese" || v == "cn" || v == "中文":
		return ZH, true
	}
	return "", false
}

// Detect chooses a language from IC10C_LANG, LC_ALL, LC_MESSAGES or LANG,
// defaulting to English.
func Detect() Lang {
	if v := os.Getenv("IC10C_LANG"); v != "" {
		if l, ok := ParseLang(v); ok {
			return l
		}
	}
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		v := os.Getenv(key)
		if v == "" {
			continue
		}
		if l, ok := ParseLang(v); ok {
			return l
		}
		if strings.HasPrefix(strings.ToLower(v), "zh") {
			return ZH
		}
	}
	return EN
}

type text map[Lang]string

func (t text) get(l Lang) string {
	if s, ok := t[l]; ok {
		return s
	}
	return t[EN]
}

// Flag describes a command-line option.
type Flag struct {
	Short string
	Long  string
	Arg   string
	Desc  text
}

func (f Flag) label() string {
	var parts []string
	if f.Short != "" {
		parts = append(parts, f.Short)
	}
	if f.Long != "" {
		parts = append(parts, f.Long)
	}
	s := strings.Join(parts, ", ")
	if f.Arg != "" {
		s += " " + f.Arg
	}
	return s
}

// Command describes a subcommand.
type Command struct {
	Name     string
	Args     string
	Summary  text
	Long     text
	Flags    []Flag
	Examples []string
}

var commonHelp = Flag{Short: "-h", Long: "--help", Desc: text{
	EN: "show this help",
	ZH: "显示本帮助",
}}

var dataLayoutFlag = Flag{Long: "--data-layout", Arg: "top|middle", Desc: text{
	EN: "data segment at the stack top (default) or a fixed middle slot",
	ZH: "数据段位置：栈顶（默认）或固定中段",
}}

var unsafeFlag = Flag{Long: "--unsafe", Desc: text{
	EN: "unsafe: skip the data-segment runtime check to shrink the code",
	ZH: "不安全：跳过数据段运行时校验以进一步压缩代码",
}}

var autoTableFlag = Flag{Long: "--auto-table", Desc: text{
	EN: "auto-table eligible constant switches into the data segment",
	ZH: "自动把符合条件的常量 switch 表化进数据段",
}}

var jumpTableFlag = Flag{Long: "--jump-table", Desc: text{
	EN: "lower a tagged switch with >=8 dense integer cases (single assignment/call bodies) to an inline table of jumps + `jr`; shorter dispatch, more lines. `jr` is relative and the table is verified in game",
	ZH: "把「带 tag、≥8 个稠密整数 case、体只有一条赋值/调用」的 switch 降为内联跳转表 + `jr`：派发更短、行数更多。`jr` 是相对跳转，跳表已真机验证",
}}

var fastFlag = Flag{Long: "--fast", Desc: text{
	EN: "prefer per-tick speed over size: score candidates by worst-case instructions between yields within the line budget, unroll more loops, re-order / binary-search switch dispatch (falls back to budget-fitting candidates with a warning)",
	ZH: "优先每 tick 速度而非体积：在行数预算内按「两次 yield 间最坏指令数」为候选评分，展开更多循环，重排/二分状态机派发；超预算时自动回落并告警",
}}

var relJumpFlag = Flag{Long: "--rel-jump", Desc: text{
	EN: "use a relative jump (jr / br*) when its offset is shorter than the absolute line number (helps near the 90-character line limit). `br*` targets this line + the offset, verified in game",
	ZH: "当相对偏移比绝对行号更短时改用 `jr`/`br*`（在接近 90 字符行上限时有帮助）。`br*` 的目标 = 本行 + 偏移，已真机验证",
}}

var legacyByIDFlag = Flag{Long: "--legacy-by-id", Desc: text{
	EN: "emit the deprecated ld/sd for readById/writeById (only for old game versions; default is l/s with a ReferenceId)",
	ZH: "readById/writeById 发已弃用的 ld/sd（仅老版本游戏需要；默认发 l/s + ReferenceId）",
}}

var nanSafeFlag = Flag{Long: "--nan-safe", Desc: text{
	EN: "emit NaN-correct comparisons: never negate an ordering test whose operands may be NaN (longer; the game's `!(a<b)` is not `a>=b` for NaN)",
	ZH: "生成对 NaN 正确的比较：操作数可能为 NaN 时不对 `< <= > >=` 取反（更长；游戏里 NaN 下 `!(a<b)` 不是 `a>=b`）；默认关闭",
}}

var tickWarnFlag = Flag{Long: "--tick-warn", Desc: text{
	EN: "warn on stderr when a loop's worst case between two yields exceeds the 128-instruction per-tick budget",
	ZH: "循环最坏一圈超过每 tick 128 条指令预算时在 stderr 告警（默认关闭）",
}}

var spillFlag = Flag{Long: "--spill", Arg: "db|stack", Desc: text{
	EN: "register spill storage: get/put db (default, 1 line per load) or peek/poke stack (5 lines, fallback)",
	ZH: "寄存器溢出存放：get/put db（默认，每次加载 1 行）或 peek/poke 栈（5 行，回退）",
}}

var redundantDeviceWritesFlag = Flag{Long: "--redundant-device-writes", Desc: text{
	EN: "drop device writes the program cannot observe: a repeat of the value already there, or one a later write overwrites before any read of that device (the device itself still sees each write, so a deliberate pulse differs)",
	ZH: "去掉程序观察不到的设备写：重复写已有的同值，或被后一次写覆盖且中间没有读该设备（设备本身仍会看到每次写，所以刻意的脉冲会不同）",
}}

var mergeRenamedTailsFlag = Flag{Long: "--merge-renamed-tails", Desc: text{
	EN: "also merge structurally-identical tails whose registers differ, when safe (experimental; currently output-neutral)",
	ZH: "在安全时额外合并寄存器不同但结构相同的尾块（实验性；当前实现在产物上与默认逐字节一致）",
}}

var extractSetupFlag = Flag{Long: "--extract-setup", Desc: text{
	EN: "hoist one-time constant device writes into a one-time loader (shorter runtime; run the loader once). Covers the prologue and constant writes a loop repeats unconditionally every iteration; writes in a conditional arm stay put (hoisting them would stop re-asserting when that state is entered again)",
	ZH: "把一次性常量设备写外提到一次性装载器（runtime 更短；需先运行一次 loader）。范围含序言与「循环内每轮无条件重复」的常量写；**条件臂里的写不动**（外提后再次进入该状态就不会置位）",
}}

var dynamicStackFlag = Flag{Long: "--dynamic-stack", Desc: text{
	EN: "size the user stack from the compiler's data/spill usage instead of the fixed --user-stack limit",
	ZH: "用户栈上限按编译器实际数据段/溢出占用动态计算，而非 --user-stack 固定值",
}}

var userStackFlag = Flag{Long: "--user-stack", Arg: "N", Desc: text{
	EN: "fixed user stack slots (default 128); user slots above it are compile errors",
	ZH: "固定的用户栈槽数（默认 128）；超过它的用户槽位会编译报错",
}}

var maxLinesFlag = Flag{Long: "--max-lines", Arg: "N", Desc: text{
	EN: "IC10 line limit (default 128, env IC10C_MAX_LINES)",
	ZH: "IC10 行数上限（默认 128，环境变量 IC10C_MAX_LINES）",
}}

var maxBytesFlag = Flag{Long: "--max-bytes", Arg: "N", Desc: text{
	EN: "IC10 byte limit (default 4096, env IC10C_MAX_BYTES)",
	ZH: "IC10 字节数上限（默认 4096，环境变量 IC10C_MAX_BYTES）",
}}

var maxLineFlag = Flag{Long: "--max-line", Arg: "N", Desc: text{
	EN: "IC10 per-line character limit (default 90, env IC10C_MAX_LINE)",
	ZH: "IC10 每行字符数上限（默认 90，环境变量 IC10C_MAX_LINE）",
}}

var libDirsFlag = Flag{Long: "--lib", Arg: "DIR", Desc: text{
	EN: "extra directory to search for imports, after the importing file's directory (repeatable)",
	ZH: "在导入文件所在目录之后，额外搜索导入的目录（可重复）",
}}

var tickLimitFlag = Flag{Long: "--limit", Arg: "N", Desc: text{
	EN: "per-tick instruction budget to check against (default 128)",
	ZH: "对照的每 tick 指令预算（默认 128）",
}}

var tickPathFlag = Flag{Long: "--path", Desc: text{
	EN: "print the worst-case instruction path (IC10 line numbers)",
	ZH: "打印最坏路径（IC10 行号）",
}}

var tickStrictFlag = Flag{Long: "--strict", Desc: text{
	EN: "exit with status 1 when a segment exceeds the budget",
	ZH: "有区间超限时以退出码 1 结束",
}}

var tickRunFlag = Flag{Long: "--run", Arg: "N", Desc: text{
	EN: "also run N ticks in the built-in VM and report the measured instructions per tick",
	ZH: "再用内置 VM 跑 N 个 tick，报告实测每 tick 指令数",
}}

var jsonOutFlag = Flag{Long: "--json", Desc: text{
	EN: "machine-readable JSON output",
	ZH: "机器可读的 JSON 输出",
}}

// Commands is the ordered command table.
var Commands = []Command{
	{
		Name: "build", Args: "<file.icg>",
		Summary: text{EN: "compile to IC10", ZH: "编译为 IC10"},
		Long: text{
			EN: "Compile a .icg source file to IC10 machine code and write it to\n" +
				"standard output.\n\n" +
				"The output favours size and speed over readability: no aliases,\n" +
				"defines, comments, blank lines or labels are emitted, jumps use\n" +
				"absolute line numbers (relative with --rel-jump), constants are\n" +
				"inlined at compile time and CPU registers are reused by liveness.\n" +
				"The IC10 editor limits (128 lines, 4096 bytes, 90 characters per\n" +
				"line by default) are enforced; override them with --max-lines,\n" +
				"--max-bytes and --max-line or the IC10C_MAX_* environment variables.",
			ZH: "将 .icg 源码编译为 IC10 机器码并输出到标准输出。\n\n" +
				"产物优先保证体积与执行效率，而非可读性：不生成 alias、define、\n" +
				"注释、空行或标签，跳转默认使用绝对行号（--rel-jump 改为相对跳转），\n" +
				"常量在编译期内联，CPU 寄存器按活跃区间复用。编译前会校验 IC10\n" +
				"编辑器限制（默认 128 行 / 4096 字节 / 每行 90 字符），可用\n" +
				"--max-lines、--max-bytes、--max-line 或 IC10C_MAX_* 环境变量覆盖。",
		},
		Flags: []Flag{
			{Long: "--json", Desc: text{
				EN: "emit a machine-readable JSON result (code, data loader, stats, diagnostics, score)",
				ZH: "输出机器可读的 JSON 结果（代码、数据段装载器、统计、诊断、打分）",
			}},
			{Long: "--score", Desc: text{
				EN: "print the score for both hard limits (lines and worst per-tick instructions) to stderr; a C or D grade prints anyway",
				ZH: "把两个硬上限（行数与最坏每-tick 指令）的分数打到 stderr；C/D 档自动打印",
			}},
			{Long: "--stable-ins", Desc: text{
				EN: "emit 'ins' with the stable branch's argument order",
				ZH: "按稳定版的参数顺序生成 `ins`",
			}},
			{Long: "--split-data", Desc: text{
				EN: "kept for compatibility; the one-time loader is emitted automatically when needed",
				ZH: "兼容保留；需要 loader 时会自动输出",
			}},
			{Long: "--chip", Arg: "<name>", Desc: text{
				EN: "multi-chip: emit only the named chip (default: one file per chip)",
				ZH: "多芯片：只输出指定芯片（默认每个芯片各写一份文件）",
			}},
			{Long: "--data-out", Arg: "<file>", Desc: text{
				EN: "loader output path (default <file>.data.ic)",
				ZH: "装载器输出路径（默认 <file>.data.ic）",
			}},
			{Long: "--data-only", Desc: text{
				EN: "emit only the one-time loader (data segment + hoisted setup)",
				ZH: "只输出一次性装载器（数据段 + 外提的设置写入）",
			}},
			{Long: "--no-data-check", Desc: text{
				EN: "do not verify the data segment at runtime",
				ZH: "不在运行时校验数据段",
			}},
			unsafeFlag,
			autoTableFlag,
			jumpTableFlag,
			fastFlag,
			relJumpFlag,
			legacyByIDFlag,
			nanSafeFlag,
			tickWarnFlag,
			spillFlag,
			dynamicStackFlag,
			userStackFlag,
			maxLinesFlag,
			maxBytesFlag,
			maxLineFlag,
			redundantDeviceWritesFlag,
			mergeRenamedTailsFlag,
			extractSetupFlag,
			{Long: "--data-access", Arg: "get|stack", Desc: text{
				EN: "read the data segment via get/put db (default, IC host) or poke/peek (device host)",
				ZH: "数据段读写方式：get（默认，IC host）或 stack（poke/peek，兼容设备 host）",
			}},
			dataLayoutFlag,
			libDirsFlag,
			commonHelp,
		},
		Examples: []string{
			"ic10c build blink.icg",
			"ic10c build blink.icg > blink.ic",
			"ic10c build --split-data table.icg > table.ic",
		},
	},
	{
		Name: "run", Args: "<file.icg> [--steps N | --ticks N] [--set name.logic=v] [--device name=hash[,namehash]] [--wire dev:conn,dev:conn ...] [--seed N] [--strict] [--dump] [--json] [--trace] [--raw] [--stable-ins]",
		Summary: text{EN: "compile and run in the built-in VM", ZH: "编译并在内置 VM 中运行"},
		Long: text{
			EN: "Compile the file and run it in the built-in IC10 VM, then print\n" +
				"the resulting device values. Useful for testing without the game.\n\n" +
				"Initialise devices with --set (repeatable). --steps runs N instructions;\n" +
				"--ticks runs N chip ticks instead (a tick ends at yield/sleep, or after\n" +
				"128 instructions). Use --trace to print every executed instruction,\n" +
				"--dump for registers/stack/PC/clock, --json for machine-readable state,\n" +
				"--seed N for a different rand() stream, and --strict to error on\n" +
				"unconnected devices / unknown ReferenceIds like the game does.\n" +
				"With --wire GROUP (repeatable, e.g. --wire db:0,d0:0) multi-chip\n" +
				"access points are wired explicitly and the default db:0 sharing is\n" +
				"disabled; without --wire every chip's db:0 shares one network.",
			ZH: "编译文件并在内置 IC10 VM 中运行，然后打印设备状态。无需进游戏即可调试。\n\n" +
				"用 --set 初始化设备（可重复）。--steps 跑 N 条指令；--ticks 改跑 N 个芯片\ntick" +
				"（一 tick 到 yield/sleep 结束，或满 128 条指令）。--trace 打印每条执行的\n" +
				"指令，--dump 打印寄存器/栈/PC/时钟，--json 输出机器可读状态，--seed N 换\n" +
				"一组 rand() 序列，--strict 像真机那样对未连接设备/未知 ReferenceId 报错。\n" +
				"多芯片可用 --wire 组（可重复，如 --wire db:0,d0:0）显式并网并禁用默认 db:0 共享；\n" +
				"不传 --wire 时所有芯片的 db:0 默认共享同一网络。",
		},
		Flags: []Flag{
			{Long: "--steps", Arg: "N", Desc: text{
				EN: "instruction budget (default 1000)",
				ZH: "执行步数上限（默认 1000）",
			}},
			{Long: "--ticks", Arg: "N", Desc: text{
				EN: "run N chip ticks instead of N instructions",
				ZH: "改跑 N 个芯片 tick（而非 N 条指令）",
			}},
			{Long: "--set", Arg: "name.logic=v", Desc: text{
				EN: "set a device (or name.slot[i].logic=v) value before running (repeatable)",
				ZH: "运行前设置设备值（可重复；也支持 name.slot[i].logic=v）",
			}},
			{Long: "--device", Arg: "name=hash[,namehash]", Desc: text{
				EN: "give a device a prefab hash so batch.* can match it (repeatable)",
				ZH: "给设备设置预制体 hash，供 batch.* 匹配（可重复）",
			}},
			{Long: "--wire", Arg: "dev:conn,dev:conn", Desc: text{
				EN: "multi-chip: wire these access points together (repeatable; replaces default db:0 wiring)",
				ZH: "多芯片：把这些访问点并为一网（可重复；显式指定时取代默认 db:0 并网）",
			}},
			{Long: "--seed", Arg: "N", Desc: text{
				EN: "seed for rand() (default 0)",
				ZH: "rand() 的随机种子（默认 0）",
			}},
			{Long: "--strict", Desc: text{
				EN: "error on unconnected devices / unknown ReferenceIds (like the game)",
				ZH: "对未连接设备/未知 ReferenceId 报错（同真机）",
			}},
			{Long: "--dump", Desc: text{
				EN: "print registers, stack, PC and clock",
				ZH: "打印寄存器、栈、PC 与时钟",
			}},
			{Long: "--json", Desc: text{
				EN: "print the run result as JSON",
				ZH: "以 JSON 输出运行结果",
			}},
			{Long: "--trace", Desc: text{
				EN: "print every executed instruction",
				ZH: "打印每条执行的指令",
			}},
			{Long: "--raw", Desc: text{
				EN: "run a raw IC10 script as-is instead of compiling .icg (a .ic/.ic10 file selects this too)",
				ZH: "把文件当原始 IC10 直接运行，不编译 .icg（.ic/.ic10 扩展名也会自动走这条）",
			}},
			{Long: "--stable-ins", Desc: text{
				EN: "compile with the stable branch's ins argument order",
				ZH: "用稳定版的 ins 参数顺序编译",
			}},
			maxLinesFlag,
			maxBytesFlag,
			maxLineFlag,
			extractSetupFlag,
			libDirsFlag,
			commonHelp,
		},
		Examples: []string{
			"ic10c run blink.icg",
			"ic10c run --steps 500 --set d0.Temperature=350 ctrl.icg",
		},
	},
	{
		Name: "minify", Args: "[--stack-id SLOT=REFID ...] [--keep-defines] [--keep-labels] [--no-dead-code] [-w|-o out] <file.ic>",
		Summary: text{EN: "shrink an IC10 script's line count", ZH: "压缩 IC10 脚本的行数"},
		Long: text{
			EN: "Rewrite an existing IC10 program with fewer lines while preserving\n" +
				"its behaviour: comments and blank lines are dropped, alias/define\n" +
				"symbols are inlined, labels are converted to absolute line numbers\n" +
				"and unreachable instructions are removed.\n\n" +
				"With --stack-id SLOT=REFID (repeatable) the \"device ReferenceId in\n" +
				"the host stack\" idiom (`move sp N` / `pop rM`) is replaced by the\n" +
				"literal id, so the id-loading scaffolding disappears; the ids are\n" +
				"runtime data, so they have to be supplied.\n\n" +
				"Use --keep-defines/--keep-labels to retain those lines and\n" +
				"--no-dead-code to keep unreachable code.\n\n" +
				"Unlike decompile+build, minify keeps the original instructions,\n" +
				"registers and device access order unchanged, so it is a safe\n" +
				"transformation. To also re-optimise and maintain the program as\n" +
				".icg source, use:\n" +
				"  ic10c decompile -s -o out.icg <file.ic> && ic10c build out.icg",
			ZH: "在保持行为不变的前提下，用更少的行重写现有 IC10 程序：删除注释与\n" +
				"空行、内联 alias/define 符号、把标签改写为绝对行号、删除不可达指令。\n\n" +
				"--stack-id SLOT=REFID（可重复）把「设备 ReferenceId 存在宿主栈里」\n" +
				"（`move sp N` / `pop rM`）折成字面 id，取 id 的脚手架随之消失；id 是\n" +
				"运行期数据，所以要人工提供。\n\n" +
				"--keep-defines/--keep-labels 保留对应行；--no-dead-code 保留不可达代码。\n\n" +
				"与 decompile+build 不同，minify 不改动原指令、寄存器分配和设备读写\n" +
				"顺序，因此是安全的变换。若想同时重新优化并以 .icg 维护，请用：\n" +
				"  ic10c decompile -s -o out.icg <file.ic> && ic10c build out.icg",
		},
		Flags: []Flag{
			{Long: "--keep-defines", Desc: text{EN: "keep alias/define lines", ZH: "保留 alias/define 行"}},
			{Long: "--keep-labels", Desc: text{EN: "keep label lines", ZH: "保留标签行"}},
			{Long: "--no-dead-code", Desc: text{EN: "keep unreachable instructions", ZH: "保留不可达指令"}},
			maxLineFlag,
			{Short: "-w", Long: "--write", Desc: text{EN: "write the result back to the file", ZH: "将结果写回文件"}},
			{Short: "-o", Long: "--output", Arg: "file", Desc: text{EN: "write the result to a file", ZH: "将结果写入文件"}},
			commonHelp,
		},
		Examples: []string{
			"ic10c minify old.ic",
			"ic10c minify -w old.ic",
			"ic10c minify --keep-defines -o small.ic big.ic",
		},
	},
	{
		Name: "stats", Args: "<file.icg>",
		Summary: text{EN: "report the line/byte/register/stack budget", ZH: "报告行/字节/寄存器/栈预算"},
		Long: text{
			EN: "Compile the file and print how much of the IC10 editor budget it\n" +
				"uses: line count, byte size, longest line, the number of CPU\n" +
				"registers referenced and the stack budget split into the user\n" +
				"region (push/pop and db.stack[]) and the compiler region (data\n" +
				"segment and register spills).",
			ZH: "编译文件并打印它占用的 IC10 编辑器预算：行数、字节数、最长行、\n" +
				"引用到的 CPU 寄存器数量，以及栈预算——分为用户区（push/pop 与\n" +
				"db.stack[]）和编译器区（数据段与寄存器溢出）。",
		},
		Flags:    []Flag{dataLayoutFlag, unsafeFlag, autoTableFlag, dynamicStackFlag, userStackFlag, maxLinesFlag, maxBytesFlag, maxLineFlag, redundantDeviceWritesFlag, mergeRenamedTailsFlag, extractSetupFlag, libDirsFlag, commonHelp},
		Examples: []string{"ic10c stats blink.icg", "ic10c stats --user-stack 128 blink.icg", "ic10c stats --max-lines 200 blink.icg"},
	},
	{
		Name: "tick", Args: "[--limit N] [--path] [--strict] [--json] <file.icg|file.ic>",
		Summary: text{EN: "report worst-case instructions per tick / loop", ZH: "报告每 tick / 每个循环的最坏指令数"},
		Long: text{
			EN: "Compile the file (or read it as raw IC10) and, for every yield/sleep-\n" +
				"delimited segment, report the worst-case number of IC10 instructions\n" +
				"along any path to the next tick boundary.\n\n" +
				"The game runs a chip for at most 128 instructions per tick, so a\n" +
				"segment over that budget spills into the next tick and a \"run this\n" +
				"loop once per tick\" design no longer holds. Counting loops (a single\n" +
				"add/sub induction register) get their trip count; loops without a\n" +
				"recognisable bound are capped by the budget and reported as\n" +
				"exceeding it. Both compiled .icg output and hand-written IC10 work.\n\n" +
				"With --run N it also runs N ticks in the built-in VM and prints the\n" +
				"measured instructions per tick (exact for the paths actually taken);\n" +
				"--set gives devices an initial value first.\n\n" +
				"Multi-chip sources are analysed per chip. For .icg the report also shows\n" +
				"each segment/loop's source line, and an overrunning segment names the\n" +
				"loop that dominates it.",
			ZH: "编译文件（或按原始 IC10 读取），对每个由 yield/sleep 分段的区间，报告\n" +
				"到达下一个 tick 边界的最坏路径指令数。\n\n" +
				"游戏每 tick 最多执行 128 条，超过就会跨到下一 tick，「每 tick 跑一遍\n" +
				"这个循环」的前提就不成立。可识别的计数循环给出迭代次数；识别不了的\n" +
				"按预算封顶并标记超限。.icg 编译产物与手写 IC10 都支持。\n\n" +
				"加 --run N 还会用内置 VM 跑 N 个 tick，报告实测每 tick 指令数\n" +
				"（对实际走到的路径精确）；--set 先给设备设初值。\n\n" +
				"多芯片源码按芯片分别分析。.icg 的报告还会给每个段/循环标注源码行，\n" +
				"超限的段会指出是哪个循环撑爆的。",
		},
		Flags: []Flag{dataLayoutFlag, unsafeFlag, autoTableFlag, maxLinesFlag, maxBytesFlag, maxLineFlag, libDirsFlag, tickLimitFlag, tickRunFlag, tickPathFlag, tickStrictFlag, jsonOutFlag,
			{Long: "--set", Arg: "name.logic=v", Desc: text{
				EN: "value to set on a device before the --run VM (repeatable)",
				ZH: "运行 --run 前给设备设置初值（可重复）",
			}}, commonHelp},
		Examples: []string{"ic10c tick printer.icg", "ic10c tick --path blink.icg", "ic10c tick --run 20 --set d4.Setting=1 firmware.ic", "ic10c tick --strict firmware.ic"},
	},
	{
		Name: "size", Args: "<file.icg>",
		Summary: text{EN: "break the line budget down by function / chip", ZH: "按函数 / 芯片拆分行预算"},
		Long: text{
			EN: "Compile the file and print how many IC10 lines each source function\n" +
				"contributes. Inlined functions are counted once per call site, so the\n" +
				"largest entries are the best candidates to simplify or outline.\n" +
				"Functions with control flow are attributed exactly; straight-line\n" +
				"inlined code is attributed to its caller.",
			ZH: "编译文件并打印每个源函数贡献了多少 IC10 行。被内联的函数按调用点\n" +
				"累计，因此占比最大的函数最值得简化或外提。\n" +
				"含控制流的函数能精确归属；纯顺序的内联代码会归到调用者。",
		},
		Flags:    []Flag{dataLayoutFlag, unsafeFlag, autoTableFlag, spillFlag, maxLinesFlag, maxBytesFlag, maxLineFlag, libDirsFlag, commonHelp},
		Examples: []string{"ic10c size blink.icg"},
	},
	{
		Name: "graph", Args: "[--level source|ir] [--func NAME] [--no-lines] [--full] [-o FILE] <file.icg>",
		Summary: text{EN: "print the control-flow graph as Mermaid", ZH: "输出 Mermaid 控制流图"},
		Long: text{
			EN: "Print the control flow as a Mermaid `flowchart TD`.\n" +
				"--level source (default) draws the source control flow: nodes show the\n" +
				"original statements, conditions and branches, grouped per function.\n" +
				"--level ir draws the compiler's IR basic blocks instead. Paste the output\n" +
				"into a Mermaid renderer, or use the VSCode command \"IC10 Go: Show CFG\".",
			ZH: "以 Mermaid `flowchart TD` 打印控制流。\n" +
				"--level source（默认）画源码控制流：节点是原始语句、条件与分支，按函数分组。\n" +
				"--level ir 改画编译器的 IR 基本块。可粘贴到 Mermaid 渲染器，或用 VSCode\n" +
				"命令 “IC10 Go: Show CFG”。",
		},
		Flags: []Flag{
			{Long: "--level", Arg: "source|ir", Desc: text{EN: "source control flow (default) or IR basic blocks", ZH: "源码控制流（默认）或 IR 基本块"}},
			{Long: "--func", Arg: "NAME", Desc: text{EN: "source level: draw only this function", ZH: "源码级：只画该函数"}},
			{Long: "--no-lines", Desc: text{EN: "hide the source line annotation", ZH: "隐藏源码行号标注"}},
			{Long: "--full", Desc: text{EN: "source: one node per statement; ir: show every instruction", ZH: "源码：每句一个节点；ir：显示全部指令"}},
			{Short: "-o", Long: "--out", Arg: "FILE", Desc: text{EN: "write to FILE instead of stdout", ZH: "写入 FILE 而非标准输出"}},
			dataLayoutFlag, unsafeFlag, autoTableFlag, libDirsFlag, commonHelp,
		},
		Examples: []string{"ic10c graph blink.icg", "ic10c graph --func main blink.icg", "ic10c graph --level ir blink.icg", "ic10c graph -o blink.mmd blink.icg"},
	},
	{
		Name: "fmt", Args: "[-w] [--no-align] <file.icg|.ic|.ic10>",
		Summary: text{EN: "format .icg / native IC10 source", ZH: "格式化 .icg / 原生 IC10 源码"},
		Long: text{
			EN: "Re-print source in canonical form: .icg is parsed and reprinted;\n" +
				"native .ic/.ic10 files are reflowed (whitespace, labels, aligned\n" +
				"columns). Without -w the result is written to standard output.",
			ZH: "以规范格式重新打印源码：.icg 会解析后重排；原生 .ic/.ic10 会重排\n" +
				"（空白、标签、列对齐）。不加 -w 时结果输出到标准输出。",
		},
		Flags: []Flag{
			{Short: "-w", Long: "--write", Desc: text{
				EN: "write the result back to the file",
				ZH: "将结果写回文件",
			}},
			{Long: "--no-align", Desc: text{
				EN: "native IC10: only normalise whitespace, do not align columns",
				ZH: "原生 IC10：只规范空白，不做列对齐",
			}},
			commonHelp,
		},
		Examples: []string{
			"ic10c fmt blink.icg",
			"ic10c fmt -w blink.icg",
			"ic10c fmt --no-align sorter.ic",
		},
	},
	{
		Name: "disasm", Args: "<file.ic>",
		Summary: text{EN: "annotate an IC10 program", ZH: "为 IC10 程序添加注释"},
		Long: text{
			EN: "Parse an IC10 program and print an annotated listing. Jump and\n" +
				"branch targets are resolved to labels so that old scripts are\n" +
				"easier to read. Use 'ic10c decompile' to get editable .icg source.",
			ZH: "解析 IC10 程序并打印带注释的清单。跳转与分支目标会被解析为标签，\n" +
				"便于阅读。若要可编辑的 .icg 源码，请用 `ic10c decompile`。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c disasm old.ic"},
	},
	{
		Name: "decompile", Args: "[-s] [--stack-id SLOT=REFID ...] [--mods [LABEL=]PATH ...] [-o out.icg] <file.ic>",
		Summary: text{EN: "translate IC10 into .icg source", ZH: "将 IC10 反编译为 .icg 源码"},
		Long: text{
			EN: "Translate an IC10 program into .icg source. Aliases and defines\n" +
				"are substituted, registers become variables r0..r15, and control\n" +
				"flow becomes label/goto/call/ret. Unsupported instructions are\n" +
				"reported on stderr and emitted as comments.\n\n" +
				"With --stack-id SLOT=REFID (repeatable) the \"device ReferenceId in\n" +
				"the host stack\" idiom (`move sp N` / `pop rM`) is replaced by the\n" +
				"literal id, so the id-loading scaffolding disappears.\n\n" +
				"With --structured the decompiler recovers if/else/for using the\n" +
				"post-dominator tree, and falls back to goto where it cannot.\n\n" +
				"With --mods the prefix/device hashes of a mod are resolved too: pass\n" +
				"the in-game exporter's output directory (or its prefabs.json), and\n" +
				"repeat the flag for several packs. The tables themselves stay the\n" +
				"game's.\n\n" +
				"To only shrink the line count while keeping the original\n" +
				"instructions and register usage, use `ic10c minify` instead.",
			ZH: "--stack-id SLOT=REFID（可重复）把「设备 ReferenceId 存在宿主栈里」\n" +
				"（`move sp N` / `pop rM`）折成字面 id，取 id 的脚手架随之消失。\n\n" +
				"将 IC10 程序翻译为 .icg 源码。alias 与 define 会被替换，寄存器变为\n" +
				"变量 r0..r15，控制流变为 label/goto/call/ret。不支持的指令会在\n" +
				"stderr 报告，并在源码中作为注释保留。\n\n" +
				"加 --structured 时用后支配树还原 if/else/for；无法还原的部分回退为 goto。\n\n" +
				"加 --mods 时连 mod 的预制体 hash 也能还原成名字：参数给游戏内导出器的\n" +
				"输出目录（或它的 prefabs.json），多个包可重复该选项。表本身仍是游戏的。\n\n" +
				"若只想压缩行数、保持原指令与寄存器分配不变，请改用 `ic10c minify`。",
		},
		Flags: []Flag{
			{Short: "-s", Long: "--structured", Desc: text{
				EN: "attempt to recover if/else/for control flow",
				ZH: "尝试还原 if/else/for 控制流",
			}},
			{Short: "-o", Long: "--output", Arg: "<file>", Desc: text{
				EN: "write the result to a file instead of stdout",
				ZH: "将结果写入文件而不是标准输出",
			}},
			{Long: "--stack-id", Arg: "SLOT=REFID", Desc: text{
				EN: "fold the host-stack device-id idiom with the given ReferenceId (repeatable)",
				ZH: "用给定的 ReferenceId 折叠宿主栈取设备 id 的惯用法（可重复）",
			}},
			{Long: "--mods", Arg: "[LABEL=]PATH", Desc: text{
				EN: "also resolve prefab hashes from an in-game export (repeatable)",
				ZH: "额外从游戏内导出解析预制体 hash（可重复）",
			}},
			commonHelp,
		},
		Examples: []string{
			"ic10c decompile old.ic",
			"ic10c decompile --structured -o old.icg old.ic",
			`ic10c decompile --mods LettersMod=~/mods/letters.export old.ic`,
		},
	},
	{
		Name: "testbench", Args: "ping|list|players|server|serverlist|netdump|locate|hud|push|state|program|set|stackids|step|trace|ports|devices|device|net|find|pause|runto|setreg|run|watch|saves|load|world [--addr H:P] [--chip NAME] [--json]",
		Summary: text{EN: "drive the in-game testbench mod", ZH: "驱动游戏内测试台 mod"},
		Long: text{
			EN: "Talk to the ic10go-testbench mod running in Stationeers over NDJSON/TCP\n" +
				"(127.0.0.1:7800 by default). It uploads a compiled program to a chip,\n" +
				"sets / reads device values, steps the chip and reads registers, stack and\n" +
				"device state.\n\n" +
				"Subcommands:\n" +
				"  ping                      connection / version check\n" +
				"  list                      list programmable chips\n" +
				"  players                   list players (nearest first)\n" +
				"  server                    the game's current network session (server address)\n" +
				"  serverlist                server-browser list (name/address/players/latency)\n" +
				"  netdump                   raw network diagnostic dump (JSON)\n" +
				"  locate [--chip NAME]      where a chip is (world position)\n" +
				"                            --program FILE: find the chip(s) running it\n" +
				"                            --at X Y Z: find hosts by position; --range N\n" +
				"  hud [on|off|clear|X Y Z]  in-game overlay: your position/heading and a\n" +
				"                            tracked target (--chip NAME to track a chip)\n" +
				"  push <file.icg>           compile and upload (runs any loader first; build flags like --nan-safe apply)\n" +
				"  state                     registers / stack / devices\n" +
				"  program                   print the chip's current IC10 source\n" +
				"  set d1.Setting=10 ...     set device values (dN.Logic=value, id:N.Logic=value,\n" +
				"                            or dN.slot[i].Logic=value / db.slot[i].Logic=value)\n" +
				"  stackids --slot 3=NAME    resolve device ids stored in host stack slots\n" +
				"  step [N]                  advance the chip N game ticks (paused)\n" +
				"  trace [N]                 execute N instructions one at a time (paused)\n" +
				"  ports                     dump how ports/devices are wired (diagnostic)\n" +
				"  devices [--name F]        list devices (id/prefab/name/Setting) to tell same-name ones apart\n" +
				"  device --ids 1,2          read devices by ReferenceId (readById), wired to a port or not\n" +
				"  net [--chip NAME]         list devices on that chip's data network (the lb/lbn view)\n" +
				"  find [--name F] [--prefab P]\n" +
				"                            scan world devices (like lb/lbn) by name / prefab\n" +
				"  pause [on|off]            pause / resume the game\n" +
				"  runto --line N            step until the program reaches line N (editor \"run to cursor\")\n" +
				"  setreg --reg r3=5         poke chip state (--reg r3=5 / --reg sp=12 / --stack 4=9)\n" +
				"  run <scenario.json>       run a scenario and assert expectations\n" +
				"  watch                     stream live state events\n" +
				"  saves                     list save folders\n" +
				"  load <name>               load a save (LoadHelper.LoadGame; main menu only)\n" +
				"  world                     game state / current world / paused\n\n" +
				"`run` compiles scenario.program with scenario.args, uploads it, then runs\n" +
				"each case (set / run ticks / expect). It pauses the world for a deterministic\n" +
				"run and restores the previous pause state afterwards. With --diff the same\n" +
				"cases also run in the built-in VM and are compared against the real chip:\n" +
				"pass/fail, failure details and the per-case device write sequence (VM models\n" +
				"the same per-tick budget: a tick ends at yield/sleep, or after 128 instructions).\n" +
				"Exit 0 when everything matches, 1 on a failed assertion or REAL vs VM diff,\n" +
				"2 when the rig/environment could not run.\n\n" +
				"The mod lives in tools/ingame-testbench; see docs/ingame-testbench.md.",
			ZH: "通过 NDJSON/TCP（默认 127.0.0.1:7800）与游戏内运行的 ic10go-testbench\n" +
				"mod 通信：上传编译好的程序到芯片、读写设备值、单步执行，并读取寄存器、\n" +
				"栈与设备状态。\n\n" +
				"子命令：\n" +
				"  ping                      连接/版本自检\n" +
				"  list                      列出可编程芯片\n" +
				"  players                   列出玩家（在线/离线，按距离）\n" +
				"  server                    当前网络会话（客户端连的服务器地址 / 本机主机）\n" +
				"  serverlist                服务器浏览器列表（名称 / 地址 / 人数 / 延迟）\n" +
				"  netdump                   网络诊断转储（原始 JSON）\n" +
				"  locate [--chip NAME]      芯片位置（世界坐标）\n" +
				"                            --program FILE：按源码找出跑该程序的芯片\n" +
				"                            --at X Y Z：按坐标找芯片；--range N 再列大致位置\n" +
				"  hud [on|off|clear|X Y Z]  游戏内罗盘：自身坐标/朝向 + 追踪目标坐标\n" +
				"                            （--chip NAME / --id REFID 追踪芯片或任意设备；F8 开关、F9 清目标）\n" +
				"  push <file.icg>           编译并上传（必要时先跑 loader；可用 --nan-safe 等构建开关）\n" +
				"  state                     寄存器 / 栈 / 设备\n" +
				"  program                   打印芯片当前 IC10 源码\n" +
				"  set d1.Setting=10 ...     设置设备值（dN.Logic=值、id:N.Logic=值，或 dN.slot[i].Logic=值 / db.slot[i].Logic=值）\n" +
				"  stackids --slot 3=NAME    把宿主栈里的设备 id 按名字/值解析出来，供 minify --stack-id 用\n" +
				"  step [N]                  推进芯片 N 个游戏 tick（暂停下）\n" +
				"  trace [N]                 逐条执行 N 条指令（暂停下）\n" +
				"  ports                     诊断：打印端口/设备接线映射\n" +
				"  devices [--name F]        列出设备（id/预制体/名字/Setting），区分同名设备\n" +
				"  device --ids 1,2           按 ReferenceId 读设备（readById），接不接端口都行\n" +
				"  net [--chip NAME]          列出该芯片数据网络上的设备（lb/lbn 视角）\n" +
				"  find [--name F] [--prefab P]\n" +
				"                            按名字/预制体扫描世界设备（类似 lb/lbn）\n" +
				"  pause [on|off]            暂停 / 恢复游戏\n" +
				"  runto --line N            逐条执行直到程序走到第 N 行（编辑器「运行到光标」）\n" +
				"  setreg --reg r3=5         就地改芯片状态（--reg r3=5 / --reg sp=12 / --stack 4=9）\n" +
				"  run <scenario.json>       跑场景并断言期望值\n" +
				"  watch                     持续推送实时状态事件\n" +
				"  saves                     列出存档\n" +
				"  load <name>               载入存档（LoadHelper.LoadGame；仅主菜单可靠）\n" +
				"  world                     游戏状态 / 当前世界 / 暂停\n\n" +
				"`run` 会用 scenario.args 编译 scenario.program，上传后逐个 case 执行\n" +
				"（set / run 若干 tick / expect）。为保证确定性会先暂停世界，跑完恢复运行前\n" +
				"的暂停状态。\n" +
				"加 --diff 会用内置 VM 跑同一组 case 并与真机结果对比：通过/失败、失败\n" +
				"详情以及每个 case 的设备写序列（VM 用同样的 tick 模型：一 tick 到 yield/sleep\n" +
				"结束，或满 128 条指令）。全部一致退出码 0，断言失败或真机/VM 有差异为 1，\n" +
				"接线/环境无法运行为 2。\n\n" +
				"mod 源码在 tools/ingame-testbench；协议见 docs/ingame-testbench.md。",
		},
		Flags: []Flag{
			{Long: "--addr", Arg: "H:P", Desc: text{EN: "testbench address (env IC10_BENCH_ADDR)", ZH: "测试台地址（环境变量 IC10_BENCH_ADDR）"}},
			{Long: "--chip", Arg: "NAME", Desc: text{EN: "select a chip by name or prefab", ZH: "按名字或预制体选择芯片"}},
			{Long: "--program", Arg: "FILE", Desc: text{EN: "locate: find the chip(s) running this program", ZH: "locate：找出跑该程序的芯片"}},
			{Long: "--at", Arg: "X Y Z", Desc: text{EN: "locate: find hosts at a position (decimals ignored)", ZH: "locate：按坐标找芯片（忽略小数）"}},
			{Long: "--player", Arg: "NAME", Desc: text{EN: "hud: track a player (live position)", ZH: "hud：追踪某个玩家（实时位置）"}},
			{Long: "--range", Arg: "N", Desc: text{EN: "locate --at: also list hosts within N (approximate)", ZH: "locate --at：再列出 N 格内的芯片（大致位置）"}},
			{Long: "--offset", Arg: "DEG", Desc: text{EN: "hud: calibrate the displayed heading (does not move the arrow)", ZH: "hud：校准显示的朝向数字（不影响箭头方向）"}},
			{Long: "--as", Arg: "NAME", Desc: text{EN: "push: which `chip` block to upload (multi-chip sources)", ZH: "push：多芯片源码中上传哪个 `chip` 块"}},
			{Long: "--raw", Desc: text{EN: "push: send the file as raw IC10 (no .icg compile)", ZH: "push：把文件当原始 IC10 直接上传（不编译 .icg）"}},
			legacyByIDFlag,
			{Long: "--data-access", Arg: "get|stack", Desc: text{EN: "push: data-segment access; use `stack` on a device host (e.g. air conditioner)", ZH: "push：数据段访问方式；设备 host（如空调）用 `stack`"}},
			{Long: "--all", Desc: text{EN: "state: include the whole stack", ZH: "state：返回整段栈"}},
			{Long: "--force", Desc: text{EN: "set: write even if the device reports the logic as read-only", ZH: "set：即使设备报告该逻辑为只读也强制写入"}},
			{Long: "--pulse", Desc: text{EN: "set: pulse the value (write 0 then 1)", ZH: "set：脉冲写值（先 0 后 1）"}},
			{Long: "--interval", Arg: "MS", Desc: text{EN: "watch: push interval in milliseconds", ZH: "watch：推送间隔（毫秒）"}},
			{Long: "--count", Arg: "N", Desc: text{EN: "watch: number of events to print before exiting", ZH: "watch：打印多少次事件后退出"}},
			{Long: "--name", Arg: "F", Desc: text{EN: "devices/find: filter by device name", ZH: "devices/find：按设备名筛选"}},
			{Long: "--prefab", Arg: "P", Desc: text{EN: "find: filter by prefab name", ZH: "find：按预制体名筛选"}},
			{Long: "--ids", Arg: "1,2", Desc: text{EN: "device: read devices by ReferenceId", ZH: "device：按 ReferenceId 读设备"}},
			{Long: "--id", Arg: "REFID", Desc: text{EN: "hud: track a device by ReferenceId", ZH: "hud：按 ReferenceId 追踪任意设备"}},
			{Long: "--nan-safe", Desc: text{EN: "compile with NaN-safe comparison lowering", ZH: "编译时启用 NaN 安全比较"}},
			{Long: "--diff", Desc: text{EN: "run: compare real-chip results and device writes against the built-in VM", ZH: "run：对比真机与内置 VM 的结果及设备写序列"}},
			{Long: "--allow-rig-drift", Desc: text{
				EN: "run: skip the check that the chip's wired devices match the scenario's ports",
				ZH: "run：跳过“芯片接线与场景 ports 声明是否一致”的预检",
			}},
			{Long: "--json", Desc: text{EN: "machine-readable output", ZH: "输出机器可读的 JSON"}},
			{Long: "--stable-ins", Desc: text{EN: "compile with the stable branch's ins argument order", ZH: "用稳定版的 ins 参数顺序编译"}},
			libDirsFlag,
			commonHelp,
		},
		Examples: []string{
			"ic10c testbench ping",
			"ic10c testbench locate --program rel.ic",
			"ic10c testbench hud --chip 118",
			"ic10c testbench push rel.icg --stable-ins",
			"ic10c testbench set d1.Setting=10 && ic10c testbench state",
			"ic10c testbench run testdata/bench/rel.json --diff",
		},
	},
	{
		Name:    "lsp",
		Summary: text{EN: "run the language server on stdio", ZH: "在 stdio 上运行语言服务器"},
		Long: text{
			EN: "Run the Language Server Protocol server over stdio. It publishes\n" +
				"diagnostics on open/change and provides completion for builtins,\n" +
				"logic types and device ports.",
			ZH: "通过 stdio 运行 Language Server Protocol 服务器。在打开/修改时\n" +
				"发布诊断，并提供内建函数、逻辑类型与设备端口的补全。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c lsp"},
	},
	{
		Name: "lex", Args: "<file.icg>",
		Summary: text{EN: "print the token stream", ZH: "打印词法单元流"},
		Long: text{
			EN: "Print every token produced by the lexer with its source position.\n" +
				"Intended for debugging the compiler.",
			ZH: "打印词法分析器产生的每个词法单元及其源码位置。用于调试编译器。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c lex blink.icg"},
	},
	{
		Name: "ast", Args: "<file.icg>",
		Summary: text{EN: "print the parsed AST", ZH: "打印解析后的 AST"},
		Long: text{
			EN: "Parse the file and print its abstract syntax tree in .icg form.\n" +
				"Intended for debugging the compiler.",
			ZH: "解析文件并以 .icg 形式打印其抽象语法树。用于调试编译器。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c ast blink.icg"},
	},
	{
		Name:    "version",
		Summary: text{EN: "print version", ZH: "打印版本"},
		Long: text{
			EN: "Print the ic10c version, commit, build time, Go version and platform. Use -v/--version for a one-line version.",
			ZH: "打印 ic10c 版本、提交、构建时间、Go 版本与平台信息。用 -v/--version 只打印一行版本号。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c version", "ic10c -v"},
	},
	{
		Name: "help", Args: "[command]",
		Summary: text{EN: "show help", ZH: "显示帮助"},
		Long: text{
			EN: "Show general help, or detailed help for a single command.",
			ZH: "显示总体帮助，或某个命令的详细帮助。",
		},
		Flags:    []Flag{commonHelp},
		Examples: []string{"ic10c help", "ic10c help build"},
	},
}

// Lookup returns the command with the given name.
func Lookup(name string) (*Command, bool) {
	for i := range Commands {
		if Commands[i].Name == name {
			return &Commands[i], true
		}
	}
	return nil, false
}

var (
	lblUsage       = text{EN: "Usage", ZH: "用法"}
	lblCommands    = text{EN: "Commands", ZH: "命令"}
	lblGlobalFlags = text{EN: "Global options", ZH: "全局选项"}
	lblEnv         = text{EN: "Environment", ZH: "环境变量"}
	lblOptions     = text{EN: "Options", ZH: "选项"}
	lblExamples    = text{EN: "Examples", ZH: "示例"}
	lblNotes       = text{EN: "Notes", ZH: "说明"}
)

// Title returns the program banner.
func Title(l Lang) string {
	if l == ZH {
		return "ic10c - IC10 Go 编译器"
	}
	return "ic10c - IC10 Go compiler"
}

// Usage returns the general help text.
func Usage(l Lang) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", Title(l))
	fmt.Fprintf(&b, "%s:\n", lblUsage.get(l))
	fmt.Fprintf(&b, "  ic10c [global options] <command> [arguments...]\n\n")

	width := 0
	for _, c := range Commands {
		if n := len(c.Name) + len(c.Args) + 2; n > width {
			width = n
		}
	}
	fmt.Fprintf(&b, "%s:\n", lblCommands.get(l))
	for _, c := range Commands {
		label := c.Name
		if c.Args != "" {
			label += " " + c.Args
		}
		fmt.Fprintf(&b, "  %-*s  %s\n", width, label, c.Summary.get(l))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s:\n", lblGlobalFlags.get(l))
	writeFlag(&b, "-L, --lang", "en|zh", text{
		EN: "output language (defaults to $LANG)",
		ZH: "输出语言（默认跟随 $LANG）",
	}.get(l))
	writeFlag(&b, "-h, --help", "", text{
		EN: "show this help",
		ZH: "显示本帮助",
	}.get(l))
	writeFlag(&b, "-v, --version", "", text{
		EN: "print version",
		ZH: "打印版本",
	}.get(l))
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s:\n", lblEnv.get(l))
	writeFlag(&b, "IC10C_LANG", "", text{
		EN: "output language (en|zh)",
		ZH: "输出语言（en|zh）",
	}.get(l))
	writeFlag(&b, "IC10C_NO_CHECK", "", text{
		EN: "disable device logic type checks",
		ZH: "关闭设备 logic type 校验",
	}.get(l))
	writeFlag(&b, "IC10C_NO_OPT", "", text{
		EN: "disable the optimiser (debugging)",
		ZH: "关闭优化器（调试用）",
	}.get(l))
	writeFlag(&b, "IC10C_MAX_LINES", "", text{
		EN: "override the IC10 line limit (default 128)",
		ZH: "覆盖 IC10 行数上限（默认 128）",
	}.get(l))
	writeFlag(&b, "IC10C_MAX_BYTES", "", text{
		EN: "override the IC10 byte limit (default 4096)",
		ZH: "覆盖 IC10 字节数上限（默认 4096）",
	}.get(l))
	writeFlag(&b, "IC10C_MAX_LINE", "", text{
		EN: "override the IC10 per-line character limit (default 90)",
		ZH: "覆盖 IC10 每行字符数上限（默认 90）",
	}.get(l))
	writeFlag(&b, "IC10C_USER_STACK", "", text{
		EN: "override the fixed user stack size (default 128)",
		ZH: "覆盖固定用户栈大小（默认 128）",
	}.get(l))
	writeFlag(&b, "IC10C_DYNAMIC_STACK", "", text{
		EN: "compute the user-stack bound dynamically",
		ZH: "动态计算用户栈边界",
	}.get(l))
	writeFlag(&b, "IC10C_EXTRACT_SETUP", "", text{
		EN: "same as --extract-setup (also hoists repeated loop writes)",
		ZH: "等价 --extract-setup（也会外提循环内重复写）",
	}.get(l))
	writeFlag(&b, "IC10C_REDUNDANT_DEVICE_WRITES", "", text{
		EN: "remove repeated constant device writes (changes write trace)",
		ZH: "删除重复常量设备写（改变写入序列）",
	}.get(l))
	writeFlag(&b, "IC10C_MERGE_RENAMED_TAILS", "", text{
		EN: "merge structurally equal tail blocks (experimental)",
		ZH: "合并结构相同尾块（实验性）",
	}.get(l))
	writeFlag(&b, "IC10C_NO_OUTLINE", "", text{
		EN: "disable function outlining (inline only)",
		ZH: "关闭函数外提（只内联）",
	}.get(l))
	writeFlag(&b, "IC10_BENCH_ADDR", "", text{
		EN: "default testbench address (HOST:PORT)",
		ZH: "测试台默认地址（HOST:PORT）",
	}.get(l))
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s:\n", lblExamples.get(l))
	fmt.Fprintf(&b, "  ic10c build blink.icg > blink.ic\n")
	fmt.Fprintf(&b, "  ic10c stats blink.icg\n")
	fmt.Fprintf(&b, "  ic10c fmt -w blink.icg\n")
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s:\n", lblNotes.get(l))
	if l == ZH {
		b.WriteString("  minify 压缩现有 IC10 行数（保真）；decompile+build 反编译为\n")
		b.WriteString("  .icg 后重新优化（可维护，尽力保真）。`ic10c help <command>` 看详情。\n")
	} else {
		b.WriteString("  minify shrinks an existing IC10 script (faithful); decompile+build\n")
		b.WriteString("  re-optimises via .icg (maintainable, best-effort). `ic10c help <command>`.\n")
	}
	return b.String()
}

// CommandHelp returns detailed help for one command.
func CommandHelp(l Lang, name string) (string, bool) {
	c, ok := Lookup(name)
	if !ok {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: ic10c %s", lblUsage.get(l), c.Name)
	if c.Args != "" {
		fmt.Fprintf(&b, " %s", c.Args)
	}
	b.WriteString("\n\n")
	b.WriteString(c.Long.get(l))
	b.WriteString("\n")
	if len(c.Flags) > 0 {
		b.WriteString("\n")
		fmt.Fprintf(&b, "%s:\n", lblOptions.get(l))
		for _, f := range c.Flags {
			writeFlag(&b, f.label(), "", f.Desc.get(l))
		}
	}
	if len(c.Examples) > 0 {
		b.WriteString("\n")
		fmt.Fprintf(&b, "%s:\n", lblExamples.get(l))
		for _, e := range c.Examples {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	if l == ZH {
		fmt.Fprintf(&b, "\n%s:\n", lblNotes.get(l))
		b.WriteString("  使用 `ic10c help <command>` 查看任一命令的详细说明。\n")
	} else {
		fmt.Fprintf(&b, "\n%s:\n", lblNotes.get(l))
		b.WriteString("  Use `ic10c help <command>` for details on any command.\n")
	}
	return b.String(), true
}

// UsageLine returns a one-line usage reminder for a command.
func UsageLine(l Lang, name string) string {
	c, ok := Lookup(name)
	if !ok {
		return "usage: ic10c " + name
	}
	line := "ic10c " + c.Name
	if c.Args != "" {
		line += " " + c.Args
	}
	if l == ZH {
		return "用法: " + line
	}
	return "usage: " + line
}

// UnknownCommand formats an unknown-command error.
func UnknownCommand(l Lang, name string) string {
	if l == ZH {
		return fmt.Sprintf("ic10c: 未知命令 %q", name)
	}
	return fmt.Sprintf("ic10c: unknown command %q", name)
}

// UnknownOption formats an unknown-option error (a token starting with '-').
func UnknownOption(l Lang, name string) string {
	if l == ZH {
		return fmt.Sprintf("ic10c: 未知选项 %q（选项要放在命令之后，例如 `ic10c decompile -s <file.ic>`）", name)
	}
	return fmt.Sprintf("ic10c: unknown option %q (options go after the command, e.g. `ic10c decompile -s <file.ic>`)", name)
}

// IC10Hint suggests decompiling when a .ic/.ic10 file is passed to a command
// that expects .icg source.
func IC10Hint(l Lang, path string) string {
	if l == ZH {
		return fmt.Sprintf("提示：%s 看起来是原始 IC10 脚本；请先反编译为 .icg：ic10c decompile %s", path, path)
	}
	return fmt.Sprintf("hint: %s looks like a raw IC10 script; decompile it first: ic10c decompile %s", path, path)
}

// UnsafeHint warns that --unsafe skipped the data-segment runtime check.
func UnsafeHint(l Lang) string {
	if l == ZH {
		return "警告：--unsafe 跳过数据段的运行时校验，代码更短但依赖外部数据；请确保先运行过 loader，否则读到的是旧数据或 0"
	}
	return "warning: --unsafe skips the data-segment runtime check; the code is smaller but trusts external data; make sure the loader was run, or stale/zero values are read"
}

func writeFlag(b *strings.Builder, label, arg, desc string) {
	l := label
	if arg != "" {
		l += " " + arg
	}
	fmt.Fprintf(b, "  %-22s %s\n", l, desc)
}
