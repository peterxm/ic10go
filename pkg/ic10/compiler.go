// Package ic10 is the public interface to the .icg compiler.
package ic10

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"ic10go/internal/ast"
	"ic10go/internal/codegen"
	"ic10go/internal/diag"
	"ic10go/internal/ir"
	"ic10go/internal/lexer"
	"ic10go/internal/lower"
	"ic10go/internal/opt"
	"ic10go/internal/parser"
	"ic10go/internal/regalloc"
	"ic10go/internal/sema"
	"ic10go/internal/source"
	"ic10go/internal/tick"
)

// NumRegs is the number of general-purpose IC10 CPU registers.
const NumRegs = 16

// Options controls compilation.
type Options struct {
	// StableInsOrder emits IC10 "ins" with the argument order used by the
	// stable game branch (offset length field) instead of the documented
	// (field offset length). The beta branch uses the documented order.
	StableInsOrder bool
	// NoDataCheck disables the runtime check that the persistent data segment
	// is installed before main runs.
	NoDataCheck bool
	// Unsafe enables risky size optimisations. Currently it implies
	// NoDataCheck: the runtime no longer verifies the data segment, so the
	// program must be paired with a loader that was run first.
	Unsafe bool
	// DataAccessStack reads/writes the data segment through the local stack
	// (poke/peek) instead of get/put db, so it also works on a device host.
	DataAccessStack bool
	// DataLayout selects the data-segment placement: "" or "top" puts it at
	// the top of the stack (spills below it); "middle" puts it at a fixed
	// middle slot (sema.FixedDataBase) and leaves the high slots for spills.
	DataLayout string
	// AutoTable tables eligible plain switches into the data segment, without
	// needing the `table` marker. Off by default; the runtime then needs the
	// data loader installed.
	AutoTable bool
	// ExtractSetup moves the one-time constant device writes of the prologue
	// (blocks that dominate the loop) into a one-time loader, shortening the
	// runtime at the cost of running the loader once. Off by default; it also
	// happens automatically when the runtime would not fit or when a data
	// segment already needs a loader. IC10C_EXTRACT_SETUP=1 also turns it on.
	ExtractSetup bool
	// JumpTable lowers dense integer switches (>=8 cases) to a computed jump
	// through a table of `j` instructions, saving about one line per case.
	// Off by default.
	JumpTable bool
	// Fast prefers per-tick speed over size: candidates are scored by the
	// worst-case instruction count between yields within the line/byte budget
	// (docs/fast-statemachine.md), unroll gates are relaxed, and switch
	// dispatch is re-ordered / lowered to a compare tree where eligible.
	// Over-budget aggressive builds fall back with a fast-fallback warning.
	// Off by default.
	Fast bool
	// forceTree asks for the compare-tree switch dispatch in the DEFAULT mode, so
	// a file can get the tick win without --fast's other effects (docs
	// fast-statemachine.md P3b). Set by the `// icg: dispatch=tree` pragma; the
	// tree pool then runs alone and the usual size model picks the shortest tree.
	forceTree bool
	// tickDispatch/dispatchTree are internal candidate-pool toggles that
	// compileInfo drives under --fast (switch case sorting / compare-tree
	// dispatch; docs/fast-statemachine.md P3). Not user-facing.
	tickDispatch bool
	dispatchTree bool
	// RelJump emits relative jumps (jr / br*) instead of absolute ones to save
	// bytes. Off by default; requires the game's relative-jump base to match
	// the VM (relative to the jump's own line).
	RelJump bool
	// LegacyByID emits the legacy `ld`/`sd` instructions for
	// readById/writeById instead of `l`/`s` with a ReferenceId device operand.
	// Off by default: the game treats `ld`/`sd` as the deprecated spelling, so
	// they are only needed on old game versions.
	LegacyByID bool

	// NaNSafe emits code that stays correct when an ordering comparison operand
	// is NaN: IC10's `!(a < b)` is not `a >= b` for NaN, so an ordering branch
	// is negated only when both operands are provably numbers (or proven so by
	// an `isNaN` guard). Off by default: the shorter negated form is used and
	// the program is expected to handle NaN (e.g. from `batch.read`) itself.
	NaNSafe bool

	// WarnTickBudget adds a warning when a loop's worst-case instruction count
	// between two yields exceeds the game's 128-instruction per-tick budget, so
	// the tick is cut mid-loop (see `ic10c tick`). Off by default (nearly every
	// long-running program trips it): it runs the tick analysis on the compiled
	// code, and the editor already reports the same condition from its own
	// analysis. `ic10c build --tick-warn` turns it on.
	WarnTickBudget bool

	// SpillStack keeps register spills in the IC stack with a peek/poke
	// save-restore sequence (5 lines per load, reserves r15 as scratch). The
	// default is false: spills use get/put db (1 line per load, no scratch).
	SpillStack bool

	// DynamicStack sizes the user stack region from the compiler's actual
	// data/spill usage instead of the fixed UserStackLimit. Off by default: the
	// user region is the low UserStackLimit slots. IC10C_DYNAMIC_STACK=1 turns
	// it on.
	DynamicStack bool
	// UserStackLimit is the fixed user stack size. 0 means DefaultUserStack.
	// IC10C_USER_STACK overrides it.
	UserStackLimit int
	// NoFoldDataReads disables folding constant-index data-table reads to
	// literals. Off by default; the compiler still compares both variants and
	// keeps the shorter runtime.
	NoFoldDataReads bool
	// PrivateStack marks the user stack slots as private to this program, so
	// the optimizer may keep them in registers. Set automatically: single-chip
	// programs default to private, multi-chip to shared, and the
	// `// icg: private-stack` / `// icg: shared-stack` pragma overrides.
	PrivateStack bool
	// NoMem2Reg disables user-stack promotion. Off by default; the compiler
	// compares both variants when the source has constant user slots and keeps
	// the shorter runtime.
	NoMem2Reg bool
	// NoPopBank disables folding a run of consecutive pop() into one `pop rrN`
	// loop. Off by default; the compiler compares both variants when the source
	// has such a run and keeps the shorter runtime.
	NoPopBank bool
	// NoGlobalProp disables cross-block copy propagation.
	NoGlobalProp bool
	// NoLICM disables loop-invariant code motion. Off by default; the compiler
	// tries both and keeps the shorter runtime.
	NoLICM bool
	// RedundantDeviceWrites removes a constant device write that repeats the
	// previous write to the same device+logic, saving lines but changing the
	// observable write sequence. Off by default.
	// IC10C_REDUNDANT_DEVICE_WRITES=1 also turns it on.
	RedundantDeviceWrites bool
	// MergeRenamedTails additionally merges structurally-identical tails whose
	// registers were allocated differently, when the renaming is safe. Off by
	// default: it is experimental, changes register usage, and is currently
	// output-neutral (on every bundled program the emitted code is byte-identical
	// to the default coloured merge). See docs/tail-merge.md.
	// IC10C_MERGE_RENAMED_TAILS=1 also turns it on.
	MergeRenamedTails bool

	// MaxLines, MaxBytes and MaxLineLen override the IC10 editor limits the
	// generated program is validated against (and the line count a one-time
	// loader is split at). Zero means the default (128 lines / 4096 bytes /
	// 90 characters). IC10C_MAX_LINES, IC10C_MAX_BYTES and IC10C_MAX_LINE
	// override them too, so the toolchain can follow the game if its limits
	// change.
	MaxLines   int
	MaxBytes   int
	MaxLineLen int

	// Imports resolves `import "path"` declarations by reading the referenced
	// files and merging their const/data/func declarations. The editor leaves
	// it off (it checks a single buffer); the CLI turns it on.
	Imports bool
	// LibDirs are extra directories searched for imports, after the importing
	// file's own directory.
	LibDirs []string

	// recordBus, when set, records every `Bus.slot` read/write (with its access
	// point) while compiling, so CompileResult can check writers and wire a VM.
	recordBus func(bus, slot, devConn string, write bool)
}

// resolvePrivateStack decides whether the program's user stack slots are
// private. Single-chip programs default to private; multi-chip to shared. The
// `// icg: private-stack` / `// icg: shared-stack` pragma overrides.
func resolvePrivateStack(src []byte, multiChip bool) bool {
	if v, ok := stackPragma(src); ok {
		return v
	}
	return !multiChip
}

// stackPragma reads a `// icg: private-stack` / `// icg: shared-stack` file
// pragma and reports (value, present).
func stackPragma(src []byte) (bool, bool) {
	for _, line := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "//") {
			continue
		}
		t = strings.TrimSpace(strings.TrimPrefix(t, "//"))
		if !strings.HasPrefix(t, "icg:") {
			continue
		}
		switch strings.TrimSpace(strings.TrimPrefix(t, "icg:")) {
		case "private-stack":
			return true, true
		case "shared-stack":
			return false, true
		}
	}
	return false, false
}

// dynamicStackPragma reports whether the source carries an
// `// icg: dynamic-stack` file pragma. The decompiler writes it for legacy IC10
// that manages the whole 512-slot stack (whose high slots the fixed [0..127]
// user region would reject), so the recompiled program builds with the default
// options.
func dynamicStackPragma(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "//") {
			continue
		}
		t = strings.TrimSpace(strings.TrimPrefix(t, "//"))
		if strings.HasPrefix(t, "icg:") &&
			strings.TrimSpace(strings.TrimPrefix(t, "icg:")) == "dynamic-stack" {
			return true
		}
	}
	return false
}

// dispatchTreePragma reports whether the source carries an
// `// icg: dispatch=tree` file pragma, asking for the compare-tree switch
// dispatch without --fast (docs/fast-statemachine.md P3b).
func dispatchTreePragma(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "//") {
			continue
		}
		t = strings.TrimSpace(strings.TrimPrefix(t, "//"))
		if strings.HasPrefix(t, "icg:") &&
			strings.TrimSpace(strings.TrimPrefix(t, "icg:")) == "dispatch=tree" {
			return true
		}
	}
	return false
}

// applyFileStackPragmas turns on the dynamic stack boundary when the file asks
// for it and the caller did not pick a different stack size. An explicit
// --dynamic-stack, or a --user-stack N other than the default, wins; the
// default 128 counts as "unset" so an editor that forwards its (default)
// settings through the environment does not mask the file's pragma.
func applyFileStackPragmas(src []byte, opts Options) Options {
	if opts.DynamicStack || (opts.UserStackLimit != 0 && opts.UserStackLimit != DefaultUserStack) {
		return opts
	}
	if dynamicStackPragma(src) {
		opts.DynamicStack = true
	}
	return opts
}

// DefaultUserStack is the default fixed user stack size. It leaves the
// compiler 384 slots for the data segment (loader-capped at the line limit) and
// register spills.
const DefaultUserStack = 128

// envEnabled parses a boolean environment switch. Empty, "0", "false", "no"
// and "off" are false; otherwise a non-empty value enables the switch.
func envEnabled(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// stackEnv merges the stack-related environment switches into opts, so the LSP
// (spawned with the editor's settings in its environment) behaves like the CLI.
func stackEnv(opts Options) Options {
	if !opts.DynamicStack && envEnabled("IC10C_DYNAMIC_STACK") {
		opts.DynamicStack = true
	}
	if opts.UserStackLimit == 0 {
		if v := os.Getenv("IC10C_USER_STACK"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				opts.UserStackLimit = n
			}
		}
	}
	if !opts.RedundantDeviceWrites && envEnabled("IC10C_REDUNDANT_DEVICE_WRITES") {
		opts.RedundantDeviceWrites = true
	}
	if !opts.MergeRenamedTails && envEnabled("IC10C_MERGE_RENAMED_TAILS") {
		opts.MergeRenamedTails = true
	}
	if !opts.ExtractSetup && envEnabled("IC10C_EXTRACT_SETUP") {
		opts.ExtractSetup = true
	}
	if opts.MaxLines == 0 {
		opts.MaxLines = positiveEnv("IC10C_MAX_LINES")
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = positiveEnv("IC10C_MAX_BYTES")
	}
	if opts.MaxLineLen == 0 {
		opts.MaxLineLen = positiveEnv("IC10C_MAX_LINE")
	}
	return opts
}

// positiveEnv parses a positive integer from the environment, returning 0 when
// it is unset or invalid.
func positiveEnv(key string) int {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return 0
}

// editorLimits returns the codegen limits selected by opts, after applying the
// defaults for any unset field.
func (o Options) editorLimits() codegen.Limits {
	return codegen.Limits{Lines: o.MaxLines, Bytes: o.MaxBytes, LineLen: o.MaxLineLen}.Resolve()
}

// fixedDataBase returns the fixed data base for the selected layout, or 0 for
// the default top-of-stack layout.
func fixedDataBase(opts Options) int {
	if opts.DataLayout == "middle" {
		return sema.FixedDataBase
	}
	return 0
}

// Var is one .icg variable and the IC10 register holding it at a source line,
// used by the in-game debugger's watch list. Reg is the physical register index
// 0..15 (r0..r15) chosen by register allocation. Variables the allocator spilled
// to the stack are omitted. Because IC10 reuses registers, a variable only
// appears on the lines where it is live, so a debugger can show which register
// currently means which source name.
type Var struct {
	// Line is the 1-based .icg source line.
	Line int `json:"line"`
	// Name is the source variable name.
	Name string `json:"name"`
	// Reg is the physical register index (0..15 = r0..r15).
	Reg int `json:"reg"`
	// Type is the declared static type ("num", "bool", ...), or "".
	Type string `json:"type,omitempty"`
}

// ChipResult is one chip's compiled output in a multi-chip program.
type ChipResult struct {
	// Name is the chip block's name.
	Name string
	// Code is the chip's runtime program.
	Code string
	// Loader is the chip's one-time loader (data segment and/or hoisted setup),
	// or "" when the chip needs none.
	Loader string
	// Loaders splits Loader into chunks that each fit the chip editor; run them
	// in order. Empty when Loader is empty, and a single chunk when it fits.
	Loaders []string
	// Setup reports whether Loader includes hoisted one-time device writes
	// (modes / switches / constant settings) rather than only data-segment writes.
	Setup bool
	// LineMap maps a 1-based runtime IC10 line to the 1-based .icg source line
	// it came from (0 when unknown). It lets an editor follow execution.
	LineMap []int
	// Vars is the watch table: which source variable is in which register at
	// each source line (live ranges), for the in-game debugger.
	Vars []Var
	// BusAccess maps "Bus.slot" to the access points ("dev:conn") this chip
	// uses for it, used to wire a multi-chip VM run. Nil when the chip uses no
	// bus.
	BusAccess map[string][]string
	// Data describes this chip's data segment and one-time loader.
	Data DataSegment
}

// chipDataSegment builds the per-chip DataSegment description from the checked
// chip and its generated loader chunks.
func chipDataSegment(info *sema.Info, loader string, loaders []string, setup bool, opts Options) DataSegment {
	d := DataSegment{Access: accessName(opts), Layout: layoutName(opts)}
	if loader != "" {
		d.Needed = true
		d.Setup = setup
		d.Loader = loader
		if len(loaders) > 1 {
			d.Loaders = loaders
		}
	}
	if info != nil && info.DataSize > 0 && info.Sentinel >= 0 {
		d.Needed = true
		d.Sentinel = info.Sentinel
		d.Start = info.Sentinel
		d.End = info.Sentinel + info.DataSize - 1
	}
	return d
}

// Result is a compiled program: the runtime code plus an optional one-time
// loader.
type Result struct {
	// Code is the runtime program installed on the chip.
	Code string
	// Loader is a one-time program that must run before Code, or "" when the
	// program needs none. It installs device modes / switches / constant
	// settings that the compiler hoisted out of the runtime to fit the line
	// budget (see CompileResult).
	Loader string
	// Loaders splits Loader into chunks that each fit the chip editor; run them
	// in order. Empty when Loader is empty, and a single chunk when it fits.
	Loaders []string
	// Chips holds every chip when the source declares `chip` blocks. For a
	// single-chip program it holds one entry mirroring Code/Loader, so callers
	// can always iterate Chips.
	Chips []ChipResult
	// Setup reports whether Loader includes hoisted one-time device writes.
	Setup bool
	// LineMap maps a 1-based runtime IC10 line to the 1-based .icg source line
	// it came from (0 when unknown). Chips[0] mirrors the top-level program's.
	LineMap []int
	// Vars is the watch table (source variable -> register per source line) of
	// the top-level program; Chips[0] mirrors it.
	Vars []Var
	// plan records the winning candidate recipe for Size/Graph so they can
	// reproduce the same lowering Compile selected.
	plan *compilePlan
}

// compilePlan is the recipe of one candidate build: the effective Options and
// the lower/outline variant that produced it.
type compilePlan struct {
	opts            Options
	outline         map[string]bool
	inlineConstArgs bool
	forceNoOpt      bool
	setup           bool
}

// Compile compiles .icg source into IC10 code.
//
// On success it returns the generated code and a (possibly non-empty) bag of
// warnings. If the source has errors, the returned diagnostics contain them and
// code is empty. A non-nil error indicates a backend failure such as exceeding
// the IC10 limits.
func Compile(name string, src []byte) (string, *diag.Bag, error) {
	return CompileWithOptions(name, src, Options{})
}

// CompileWithOptions is Compile with explicit options.
//
// It compiles twice when outlining is possible (once inlined, once with the
// repeated functions outlined) and keeps the shorter result. Inlining exposes
// constant folding and CSE across call sites; outlining saves lines when a
// function is called several times, so the better choice depends on the
// program.
func CompileWithOptions(name string, src []byte, opts Options) (string, *diag.Bag, error) {
	res, diags, err := CompileResult(name, src, opts)
	return res.Code, diags, err
}

// CompileResult is Compile plus the optional one-time setup loader.
//
// When the runtime would exceed an IC10 limit, the compiler hoists constant
// device writes from the straight-line prologue (device modes, On/Off switches,
// constant settings) into Result.Loader. Device state persists, so the loader
// only has to run once; the chip is then overwritten with the runtime.
func CompileResult(name string, src []byte, opts Options) (Result, *diag.Bag, error) {
	res, diags, err := compileResult(name, src, opts)
	if err == nil && diags != nil {
		suggestSetup(name, src, opts, res, diags)
	}
	return res, diags, err
}

// compileResult is CompileResult without the "consider extracting the setup"
// hint, so the hint itself can compile a variant without recursing.
func compileResult(name string, src []byte, opts Options) (Result, *diag.Bag, error) {
	opts = stackEnv(opts)
	opts = applyFileStackPragmas(src, opts)
	if !opts.Fast {
		opts.forceTree = dispatchTreePragma(src)
	}
	file := source.NewFile(name, src)
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	tree := parser.Parse(file, toks, diags)
	if diags.HasErrors() {
		return Result{}, diags, nil
	}
	if opts.Imports {
		expandImports(tree, name, opts.LibDirs, diags)
		if diags.HasErrors() {
			return Result{}, diags, nil
		}
	}

	common, chips := splitChips(tree)
	opts.PrivateStack = resolvePrivateStack(src, len(chips) > 0)

	// Track which chip reads/writes each bus slot (producer/consumer check) and
	// which access points each chip uses (for VM wiring).
	busUses := map[string]*busUse{}
	chipAccess := map[string]map[string]map[string]bool{}
	currentChip := ""
	opts.recordBus = func(bus, slot, devConn string, write bool) {
		k := bus + "." + slot
		u := busUses[k]
		if u == nil {
			u = &busUse{readers: map[string]bool{}, writers: map[string]bool{}}
			busUses[k] = u
		}
		if write {
			u.writers[currentChip] = true
		} else {
			u.readers[currentChip] = true
		}
		if chipAccess[currentChip] == nil {
			chipAccess[currentChip] = map[string]map[string]bool{}
		}
		if chipAccess[currentChip][k] == nil {
			chipAccess[currentChip][k] = map[string]bool{}
		}
		chipAccess[currentChip][k][devConn] = true
	}

	if len(chips) == 0 {
		info := checkInfo(tree, name, diags, opts)
		if info == nil || diags.HasErrors() {
			return Result{}, diags, nil
		}
		if info.Main == nil {
			diags.ErrorfCode("no-main", source.Pos{File: name, Line: 1, Col: 1}, "no main function found")
		}
		if diags.HasErrors() {
			return Result{}, diags, nil
		}
		res, err := compileInfo(info, opts, diags)
		checkBusUse(common, busUses, diags)
		if err != nil {
			return res, diags, err
		}
		if opts.WarnTickBudget {
			warnTickBudget(name, res.Code, res.LineMap, diags)
		}
		dl, derr := dataLoaderFor(info, opts)
		if derr != nil {
			return Result{}, diags, derr
		}
		res.Loader = dl + res.Loader
		loaders, lerr := SplitLoaderWithLimits(res.Loader, opts.editorLimits())
		if lerr != nil {
			return Result{}, diags, lerr
		}
		res.Loaders = loaders
		res.Chips = []ChipResult{{Code: res.Code, LineMap: res.LineMap, Vars: res.Vars, Loader: res.Loader, Loaders: res.Loaders, Setup: res.Setup, BusAccess: chipBusAccess(chipAccess, ""), Data: chipDataSegment(info, res.Loader, res.Loaders, res.Setup, opts)}}
		return res, diags, nil
	}

	// Multi-chip: each chip is compiled independently against the shared
	// top-level declarations. The top-level `main` is not allowed.
	if top := topMain(common); top != nil {
		diags.Errorf(top.Pos(), "top-level main cannot be mixed with chip blocks; move it into a chip")
	}
	var results []ChipResult
	var firstErr error
	for _, ch := range chips {
		currentChip = ch.Name.Name
		cdiags := &diag.Bag{}
		info := checkInfo(&ast.File{Decls: mergeDecls(common, ch.Decls)}, name, cdiags, opts)
		if info == nil {
			mergeDiags(diags, cdiags)
			continue
		}
		if info.Main == nil {
			cdiags.ErrorfCode("no-main", ch.Name.Pos(), "chip %q has no main function", ch.Name.Name)
		}
		if cdiags.HasErrors() {
			mergeDiags(diags, cdiags)
			continue
		}
		res, err := compileInfo(info, opts, cdiags)
		if err == nil && opts.WarnTickBudget {
			warnTickBudget(name, res.Code, res.LineMap, cdiags)
		}
		mergeDiags(diags, cdiags)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		dl, derr := dataLoaderFor(info, opts)
		if derr != nil {
			if firstErr == nil {
				firstErr = derr
			}
			continue
		}
		loader := dl + res.Loader
		loaders, lerr := SplitLoaderWithLimits(loader, opts.editorLimits())
		if lerr != nil {
			if firstErr == nil {
				firstErr = lerr
			}
			continue
		}
		results = append(results, ChipResult{Name: ch.Name.Name, Code: res.Code, LineMap: res.LineMap, Vars: res.Vars, Loader: loader, Loaders: loaders, Setup: res.Setup, BusAccess: chipBusAccess(chipAccess, ch.Name.Name), Data: chipDataSegment(info, loader, loaders, res.Setup, opts)})
	}
	checkBusUse(common, busUses, diags)
	if diags.HasErrors() {
		return Result{}, diags, firstErr
	}
	if len(results) == 0 {
		return Result{}, diags, firstErr
	}
	return Result{Code: results[0].Code, LineMap: results[0].LineMap, Vars: results[0].Vars, Loader: results[0].Loader, Loaders: results[0].Loaders, Chips: results, Setup: results[0].Setup}, diags, firstErr
}

// warnTickBudget adds a warning for each yield-delimited run whose worst-case
// instruction count exceeds the per-tick budget. The game pauses a chip after
// 128 instructions (tick.DefaultLimit), so such a run resumes mid-iteration on
// the next tick; the warning points at the dominant loop's source line, or the
// tick-body start when the report names no dominant loop (see `ic10c tick`).
// suggestSetup warns when a program is close to a line limit and compiling with
// ExtractSetup would shorten the runtime enough to be worth it. Extraction
// changes the deployment contract -- the loader has to run once before the
// runtime is uploaded -- so the compiler never chooses it here on its own; it
// only points at it (the flag is `ic10c build --extract-setup`).
func suggestSetup(name string, src []byte, opts Options, res Result, diags *diag.Bag) {
	if res.Code == "" || len(res.Chips) > 1 || opts.ExtractSetup {
		return
	}
	limits := opts.editorLimits()
	lines := len(splitLines(res.Code))
	// Only when the program is tight: a hint on a 30-line program is noise.
	if limits.Lines <= 0 || lines*4 < limits.Lines*3 {
		return
	}
	alt, altDiags, altErr := compileResult(name, src, withExtractSetup(opts))
	if altErr != nil || altDiags == nil || altDiags.HasErrors() || !alt.Setup {
		return
	}
	altLines := len(splitLines(alt.Code))
	if lines-altLines < 3 {
		return
	}
	diags.WarnfCode("setup-extract", source.Pos{File: name, Line: 1, Col: 1},
		"%d of %d lines: --extract-setup would cut the runtime to %d by hoisting one-time device "+
			"writes into a loader (run the loader once, then upload the runtime)", lines, limits.Lines, altLines)
}

// withExtractSetup turns on ExtractSetup without touching the caller's Options.
func withExtractSetup(opts Options) Options {
	opts.ExtractSetup = true
	return opts
}

func warnTickBudget(name, code string, lineMap []int, diags *diag.Bag) {
	if code == "" {
		return
	}
	rep, err := tick.AnalyzeOpts(code, tick.Options{Limit: tick.DefaultLimit, LineMap: lineMap})
	if err != nil {
		return
	}
	seen := map[int]bool{}
	for _, s := range rep.Segments {
		if !s.Exceeds {
			continue
		}
		line := s.DominantSource
		if line == 0 {
			line = s.Source
		}
		if line == 0 || seen[line] {
			continue
		}
		seen[line] = true
		hint := ""
		if lines := len(splitLines(code)); lines < 3*128/4 {
			hint = "; the build has room in the 128-line budget, `--fast` trades lines for per-tick speed"
		}
		diags.WarnfCode("tick-budget", source.Pos{File: name, Line: line, Col: 1},
			"the worst-case path between two yields exceeds the %d-instruction tick budget; the chip resumes mid-loop on the next tick (see `ic10c tick`)"+hint, tick.DefaultLimit)
	}
	// A loop with no yield that only re-reads devices is a busy-wait: it burns a
	// whole tick's instructions spinning. Checked here (not in sema) because it
	// needs the compiled shape, not the source.
	polled := map[int]bool{}
	for _, s := range rep.Segments {
		if !s.Poll {
			continue
		}
		line := s.DominantSource
		if line == 0 {
			line = s.Source
		}
		if line == 0 || polled[line] {
			continue
		}
		polled[line] = true
		diags.WarnfCode("poll-loop", source.Pos{File: name, Line: line, Col: 1},
			"this loop has no yield() and only re-reads devices: it spins until a value changes, burning the whole tick. Put a yield() inside so the chip checks once per tick")
	}
}

// busUse records which chips read and write one bus slot.
type busUse struct {
	readers map[string]bool
	writers map[string]bool
}

// checkBusUse enforces that every bus slot is written by exactly one chip when
// it is used; a slot nobody touches is fine.
func checkBusUse(common []ast.Decl, uses map[string]*busUse, diags *diag.Bag) {
	for _, d := range common {
		bus, ok := d.(*ast.BusDecl)
		if !ok {
			continue
		}
		for _, s := range bus.Slots {
			u := uses[bus.Name.Name+"."+s.Name.Name]
			readers, writers := 0, 0
			if u != nil {
				readers, writers = len(u.readers), len(u.writers)
			}
			switch {
			case writers > 1:
				diags.Errorf(s.Name.Pos(), "bus slot %s.%s is written by multiple chips", bus.Name.Name, s.Name.Name)
			case readers > 0 && writers == 0:
				diags.Errorf(s.Name.Pos(), "bus slot %s.%s is read but never written", bus.Name.Name, s.Name.Name)
			}
		}
	}
}

// fallbackMargin is how close to the line limit an optimised program must be
// before Compile also tries an unoptimised build, which is sometimes shorter
// because it spills less (copy propagation can extend live ranges).
const fallbackMargin = 16

// compileInfo runs the lower/optimize/codegen pipeline for one checked chip.
func compileInfo(info *sema.Info, opts Options, diags *diag.Bag) (Result, error) {
	noCheck, noOutline, noOpt := envSwitches()
	plan := lower.PlanOutlines(info, noOutline)
	fastMode := opts.Fast
	var best Result
	haveBest := false
	var bestErr error
	var failed *diag.Bag
	sawSpill := false
	// Candidate scoring (docs/fast-statemachine.md P2): the default mode picks
	// the shortest build as always; --fast picks the cheapest per-tick build
	// first and only spends line budget within the hard limits. The tick axes
	// come from internal/tick (the same analysis as `ic10c tick` / `--score`),
	// memoised per chip. A candidate that exceeds the budget with an
	// unresolved computed target ranks behind one with the same reported cost,
	// so unknown-but-capped shapes never beat known-good ones.
	type tickScore struct{ cost, indRank, tpr, lines, bytes int }
	scores := map[string]tickScore{}
	scoreOf := func(code string) tickScore {
		if s, ok := scores[code]; ok {
			return s
		}
		s := tickScore{cost: tick.DefaultLimit + 1, indRank: 1, tpr: 1,
			lines: strings.Count(code, "\n"), bytes: len(code)}
		if ti := tickInfo(code); ti != nil {
			s.cost, s.tpr, s.indRank = ti.Cost, ti.TicksPerRound, 0
			if ti.Exceeds && ti.Indirect {
				s.indRank = 1
			}
		}
		scores[code] = s
		return s
	}
	betterCand := func(a, b string) bool {
		if !fastMode {
			return better(a, b)
		}
		sa, sb := scoreOf(a), scoreOf(b)
		switch {
		case sa.cost != sb.cost:
			return sa.cost < sb.cost
		case sa.indRank != sb.indRank:
			return sa.indRank < sb.indRank
		case sa.tpr != sb.tpr:
			return sa.tpr < sb.tpr
		case sa.lines != sb.lines:
			return sa.lines < sb.lines
		}
		return sa.bytes < sb.bytes
	}
	consider := func(r Result) {
		if !haveBest || betterCand(r.Code, best.Code) {
			best, haveBest = r, true
		}
	}
	run := func(outline map[string]bool, inlineConstArgs, noFold, noMem2Reg, noPopBank, noLICM, noGlobalProp, forceNoOpt bool) {
		o := opts
		o.NoFoldDataReads = noFold
		o.NoMem2Reg = noMem2Reg
		o.NoPopBank = noPopBank
		o.NoLICM = noLICM
		o.NoGlobalProp = noGlobalProp
		// Lower each variant into its own diagnostics bag: a variant the size
		// model discards (e.g. one that trips an internal error on an awkward
		// shape) must not disqualify the variants that do work.
		cand := &diag.Bag{}
		fn := lowerAndOptimize(info, o, outline, inlineConstArgs, noCheck, noOpt || forceNoOpt, cand)
		if fn == nil || cand.HasErrors() {
			failed = cand
			return
		}
		mergeDiags(diags, cand)
		plan := &compilePlan{opts: o, outline: outline, inlineConstArgs: inlineConstArgs, forceNoOpt: forceNoOpt}
		code, lineMap, vars, spills, err := generate(fn, info, o)
		if err == nil {
			// Only look for a smaller unoptimised build when it could matter:
			// over a limit, or close enough that a few saved lines help.
			if !forceNoOpt && spills > 0 && strings.Count(code, "\n")+fallbackMargin > o.editorLimits().Lines {
				sawSpill = true
			}
			checkStackRegion(fn, info, spills, o, diags)
		} else if !forceNoOpt {
			// Over a limit (or another codegen error): an unoptimised build may
			// fit, so try it as a fallback.
			sawSpill = true
		}
		// Hoist one-time setup writes into a loader when the runtime is over a
		// limit (the extracted runtime may then fit), when the program already
		// needs a loader (data segment: reusing it is free), or when explicitly
		// asked (--extract-setup).
		if err == nil && info.DataSize == 0 && !o.ExtractSetup {
			consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
			return
		}
		if err == nil {
			// Extraction is not required (data segment, or --extract-setup): keep
			// the plain runtime as a candidate so the shorter one wins.
			consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
		}
		setup := opt.SplitSetup(fn, o.ExtractSetup)
		if setup == nil {
			if err == nil {
				consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
			} else {
				bestErr = err
			}
			return
		}
		if oerr := opt.Optimize(fn); oerr != nil {
			if err == nil {
				consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
			} else {
				bestErr = err
			}
			return
		}
		runtime, rlineMap, rvars, _, rerr := generate(fn, info, o)
		if rerr != nil {
			if err == nil {
				consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
			} else {
				bestErr = rerr
			}
			return
		}
		loader, _, _, _, lerr := generate(setup, info, o)
		if lerr != nil {
			if err == nil {
				consider(Result{Code: code, LineMap: lineMap, Vars: vars, plan: plan})
			} else {
				bestErr = rerr
			}
			return
		}
		extractedPlan := &compilePlan{opts: o, outline: outline, inlineConstArgs: inlineConstArgs, forceNoOpt: forceNoOpt, setup: true}
		consider(Result{Code: runtime, LineMap: rlineMap, Vars: rvars, Loader: loader, Setup: true, plan: extractedPlan})
	}
	// Try each outline plan with and without constant data-read folding; the
	// shortest runtime wins (folding is usually shorter, but not always).
	// Try several outline plans and keep the shortest: all inlined, the planned
	// set, and (when it has more than one member) each function alone, since
	// outlining one function may pay off when the whole set does not.
	outlines := []map[string]bool{nil}
	if len(plan) > 0 {
		outlines = append(outlines, plan)
		if len(plan) > 1 {
			names := make([]string, 0, len(plan))
			for name := range plan {
				names = append(names, name)
			}
			sort.Strings(names)
			const maxSinglePlans = 2
			for i, name := range names {
				if i >= maxSinglePlans {
					break
				}
				outlines = append(outlines, map[string]bool{name: true})
			}
		}
	}
	// Data-read folding only matters when there is a data segment; without one
	// the two variants are identical, so skip the extra compile.
	folds := []bool{false}
	if info.DataSize > 0 {
		folds = append(folds, true)
	}
	// runPool probes the program, picks the candidate dimensions, and runs
	// every variant through run(). Extracted so --fast can re-run with the
	// conservative unroll policy when the aggressive lowering cannot fit the
	// budget (see docs/fast-statemachine.md P0).
	runPool := func(full bool) {
		// User-stack promotion and pop-bank folding only apply in specific shapes;
		// probe with a cheap lowering (no optimisation) to avoid extra compiles.
		// Secondary pools (the compare-tree runs) pass full=false: one outline
		// plan per side, no extra dimensions, so an extra --fast pool costs a
		// small multiple of one compile instead of the whole matrix.
		poolOutlines := outlines
		poolGlobalProps := []bool{false, true}
		if !full {
			poolOutlines = outlines[:min(2, len(outlines))]
			poolGlobalProps = []bool{false}
		}
		probe := lowerAndOptimize(info, opts, nil, false, noCheck, true, &diag.Bag{})
		mem2regs := []bool{false}
		if full && probe != nil && probe.PrivateStack && probe.UserStackManual > 0 && !probe.UserStackDynamic {
			mem2regs = append(mem2regs, true)
		}
		popBanks := []bool{opts.NoPopBank}
		if full && !opts.NoPopBank && probe != nil && probe.PopBankApplied {
			popBanks = append(popBanks, true)
		}
		// Loop-invariant code motion can lengthen a program, so try both when the
		// program actually has a loop.
		licms := []bool{opts.NoLICM}
		if full && !opts.NoLICM && probe != nil && opt.HasLoops(probe) {
			licms = append(licms, true)
		}
		for _, outline := range poolOutlines {
			for _, noFold := range folds {
				for _, noMem2Reg := range mem2regs {
					for _, noPopBank := range popBanks {
						for _, noLICM := range licms {
							for _, noGlobalProp := range poolGlobalProps {
								run(outline, false, noFold, noMem2Reg, noPopBank, noLICM, noGlobalProp, false)
								// A plan can both share the body and specialise constant calls;
								// try the specialising variant too and keep the shorter.
								if len(outline) > 0 {
									run(outline, true, noFold, noMem2Reg, noPopBank, noLICM, noGlobalProp, false)
								}
							}
						}
					}
				}
			}
		}
		// Optimisation must not make the program longer: passes like copy
		// propagation can extend live ranges and force the allocator to spill, which
		// costs more lines than it saves. When that happened, also build an
		// unoptimised program and keep whichever is shorter.
		if full && !noOpt && sawSpill {
			run(nil, false, false, false, false, false, false, true)
			if len(plan) > 0 {
				run(plan, false, false, false, false, false, false, true)
			}
		}
	}
	if fastMode {
		// --fast grows the pool and flips the scoring axis (P2): the unroll
		// policy becomes a pool dimension, so an aggressive candidate that
		// overflows the line/byte budget is dropped by codegen and the
		// conservative half still compiles the program (P0 — loudly, see the
		// fast-fallback warning), and switches with distinct constant cases
		// get cost-sorted chains or compare-tree dispatch (P3). The tick
		// scorer picks across every pool. The unsorted conservative pool is
		// included whenever sorting fires, so the fast winner's worst tick
		// is provably no worse than the default build's.
		// pool: unroll policy, dispatch on, tree shape, full candidate matrix.
		type pool struct{ fastLower, td, tree, full bool }
		pools := []pool{{true, true, false, true}, {false, true, false, true}}
		sortedP, treeP := dispatchCandidates(info, opts, noCheck)
		if treeP {
			pools = append(pools, pool{true, true, true, false}, pool{false, true, true, false})
		}
		if sortedP {
			pools = append(pools, pool{false, false, false, true})
		}
		aggrOK := false
		var aggrErr error
		for _, p := range pools {
			opts.Fast, opts.tickDispatch, opts.dispatchTree = p.fastLower, p.td, p.tree
			runPool(p.full || !p.tree)
			if p.fastLower {
				if haveBest {
					aggrOK = true
				} else if aggrErr == nil {
					aggrErr = bestErr
				}
			}
		}
		opts.Fast, opts.tickDispatch, opts.dispatchTree = true, true, false
		if haveBest && !aggrOK {
			msg := "every aggressively unrolled variant exceeded the budget"
			if aggrErr != nil {
				msg = aggrErr.Error()
			}
			diags.WarnfCode("fast-fallback", info.Main.Pos(),
				"--fast lowering did not fit the budget (%s); the chosen candidate uses the default unroll policy", msg)
		}
	} else if opts.forceTree {
		// `// icg: dispatch=tree`: run only the compare-tree pool, so the tree is
		// what gets emitted (the size model would otherwise always prefer the
		// shorter chain). No unroll change: this is not --fast.
		if _, treeP := dispatchCandidates(info, opts, noCheck); treeP {
			opts.tickDispatch, opts.dispatchTree = true, true
		} else {
			diags.WarnfCode("dispatch-tree-not-applied", info.Main.Pos(),
				"`// icg: dispatch=tree` did not apply: this switch has no eligible integer constant cases (needs >=5 of them, no ranges, no duplicate values)")
		}
		runPool(true)
	} else {
		runPool(true)
	}
	// Each candidate re-runs lowering, so warnings can repeat; keep one copy.
	dedupeDiags(diags)
	if !haveBest {
		// No variant worked: surface the last lowering failure (if any) so the
		// user still sees why.
		if failed != nil {
			mergeDiags(diags, failed)
		}
		return Result{}, bestErr
	}
	return best, nil
}

// dispatchCandidates probes lowering (no optimisation) to see whether the
// dispatch transforms actually fire: sorted reports a switch whose constant
// cases were reordered, tree reports a switch eligible for compare-tree
// dispatch. Programs without either skip the corresponding candidate pools.
func dispatchCandidates(info *sema.Info, opts Options, noCheck bool) (sorted, tree bool) {
	po := opts
	po.Fast = false
	po.tickDispatch = true
	po.dispatchTree = false
	if fn := lowerAndOptimize(info, po, nil, false, noCheck, true, &diag.Bag{}); fn != nil {
		sorted = fn.DispatchSorted > 0
	}
	po.dispatchTree = true
	if fn := lowerAndOptimize(info, po, nil, false, noCheck, true, &diag.Bag{}); fn != nil {
		tree = fn.DispatchTreed > 0
	}
	return sorted, tree
}

// dedupeDiags removes duplicate diagnostics in place, preserving order.
func dedupeDiags(b *diag.Bag) {
	seen := map[string]bool{}
	kept := b.Diags[:0]
	for _, d := range b.Diags {
		k := diagKey(d)
		if seen[k] {
			continue
		}
		seen[k] = true
		kept = append(kept, d)
	}
	b.Diags = kept
}

// splitChips separates top-level chip blocks from the shared declarations.
func splitChips(f *ast.File) (common []ast.Decl, chips []*ast.ChipDecl) {
	for _, d := range f.Decls {
		if ch, ok := d.(*ast.ChipDecl); ok {
			chips = append(chips, ch)
			continue
		}
		common = append(common, d)
	}
	return common, chips
}

// mergeDecls returns the shared declarations followed by the chip's own, with
// any shared declaration shadowed by a chip-local one of the same name dropped.
func mergeDecls(common, chip []ast.Decl) []ast.Decl {
	shadow := map[string]bool{}
	for _, d := range chip {
		if n := declName(d); n != "" {
			shadow[n] = true
		}
	}
	out := make([]ast.Decl, 0, len(common)+len(chip))
	for _, d := range common {
		if n := declName(d); n != "" && shadow[n] {
			continue
		}
		out = append(out, d)
	}
	return append(out, chip...)
}

// topMain returns the top-level `func main`, if any.
func topMain(decls []ast.Decl) *ast.FuncDecl {
	for _, d := range decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "main" {
			return f
		}
	}
	return nil
}

// chipBusAccess renders the access points a chip used for each "Bus.slot".
func chipBusAccess(byChip map[string]map[string]map[string]bool, chip string) map[string][]string {
	slots := byChip[chip]
	if len(slots) == 0 {
		return nil
	}
	out := make(map[string][]string, len(slots))
	for k, set := range slots {
		conns := make([]string, 0, len(set))
		for devConn := range set {
			conns = append(conns, devConn)
		}
		sort.Strings(conns)
		out[k] = conns
	}
	return out
}

func declName(d ast.Decl) string {
	switch d := d.(type) {
	case *ast.ConstDecl:
		return d.Name.Name
	case *ast.DataDecl:
		return d.Name.Name
	case *ast.VarDecl:
		return d.Name.Name
	case *ast.FuncDecl:
		return d.Name.Name
	}
	return ""
}

// mergeDiags appends src diagnostics to dst, skipping duplicates (the shared
// declarations are checked once per chip, so their diagnostics would repeat).
func mergeDiags(dst, src *diag.Bag) {
	seen := map[string]bool{}
	for _, d := range dst.Diags {
		seen[diagKey(d)] = true
	}
	for _, d := range src.Diags {
		k := diagKey(d)
		if seen[k] {
			continue
		}
		seen[k] = true
		dst.Diags = append(dst.Diags, d)
	}
}

func diagKey(d diag.Diagnostic) string {
	return fmt.Sprintf("%d:%d:%d:%s", d.Severity, d.Pos.Offset, d.End.Offset, d.Msg)
}

// better reports whether candidate a is preferable to b: fewer lines first
// (the tighter IC10 budget), then fewer bytes.
func better(a, b string) bool {
	la, lb := strings.Count(a, "\n"), strings.Count(b, "\n")
	if la != lb {
		return la < lb
	}
	return len(a) < len(b)
}

// materializePlan re-runs the winning candidate recipe so tools (Size, Graph)
// inspect exactly the IR/colouring that Compile selected.
func materializePlan(info *sema.Info, base Options, plan *compilePlan) (*ir.Function, Options, error) {
	if plan == nil {
		return nil, base, fmt.Errorf("compile failed")
	}
	noCheck, _, _ := envSwitches()
	o := plan.opts
	fn := lowerAndOptimize(info, o, plan.outline, plan.inlineConstArgs, noCheck, plan.forceNoOpt, &diag.Bag{})
	if fn == nil {
		return nil, o, fmt.Errorf("compile failed")
	}
	if plan.setup {
		if opt.SplitSetup(fn, o.ExtractSetup) == nil {
			return nil, o, fmt.Errorf("compile failed")
		}
		if err := opt.Optimize(fn); err != nil {
			return nil, o, err
		}
	}
	return fn, o, nil
}

// generate runs register allocation and code generation for a lowered function.
// It returns the source line map, the debugger watch table and the number of
// register spill slots used.
func generate(fn *ir.Function, info *sema.Info, opts Options) (string, []int, []Var, int, error) {
	code, _, lineMap, vars, spills, err := generateColored(fn, info, opts)
	return code, lineMap, vars, spills, err
}

// generateColored is generate plus the register colouring, which the
// control-flow graph needs to render instruction text.
func generateColored(fn *ir.Function, info *sema.Info, opts Options) (string, map[*ir.Reg]int, []int, []Var, int, error) {
	reserved := info.DataSize
	if fixedDataBase(opts) > 0 {
		reserved = 0
	}
	spillMode := regalloc.SpillDB
	if opts.SpillStack {
		if fn.ReservedRegs[NumRegs-1] {
			return "", nil, nil, nil, 0, fmt.Errorf("--spill stack uses r15 as its scratch register; reserveRegs must not include r15")
		}
		spillMode = regalloc.SpillStack
	}
	colors, spillCount, err := regalloc.AllocateReservedSpillsMode(fn, NumRegs, reserved, spillMode)
	if err != nil {
		return "", nil, nil, nil, 0, err
	}
	if spillCount > 0 && fixedDataBase(opts) > 0 {
		bottom := 511 - reserved - spillCount + 1
		dataEnd := info.Sentinel + info.DataSize - 1
		if bottom <= dataEnd {
			return "", nil, nil, nil, 0, fmt.Errorf("register spills (%d slots, down to %d) overlap the data segment [%d..%d]",
				spillCount, bottom, info.Sentinel, dataEnd)
		}
	}
	if opts.MergeRenamedTails {
		if opt.MergeTailsRenamed(fn, colors) {
			fn.BuildCFG()
		}
	} else if opt.MergeTailsColored(fn, colors) {
		fn.BuildCFG()
	}
	code, report, err := codegen.GenerateReportWithOptions(fn, colors, codegen.Options{
		RelJump:    opts.RelJump,
		SpillDB:    !opts.SpillStack,
		Limits:     opts.editorLimits(),
		LegacyByID: opts.LegacyByID,
		NaNSafe:    opts.NaNSafe,
	})
	if err != nil {
		return code, colors, nil, nil, spillCount, err
	}
	return code, colors, report.LineMap, debugVars(fn, colors, info), spillCount, err
}

// debugVars builds the debugger watch table: for each source line, the user
// variables live there and the IC10 register (r0..r15) that currently holds
// them. It runs after register allocation, so a variable's register is its
// final colour. Variables without a colour were spilled to the stack and are
// omitted (the register allocator rewrites them away).
//
// IC10 reuses registers across non-overlapping live ranges, so a variable is
// only listed on the lines where it is live; that is what lets a watch window
// say which register currently means which source name.
func debugVars(fn *ir.Function, colors map[*ir.Reg]int, info *sema.Info) []Var {
	if fn == nil {
		return nil
	}
	fn.BuildCFG()
	_, out := ir.Liveness(fn)
	user, types := userVarNames(info)

	type key struct {
		line int
		name string
	}
	// Bound each variable to the span of source lines where it is actually
	// defined and used. Liveness alone is loose around merged blocks (a value
	// needed later in a block reads as live from the block's entry), which made
	// a loop header list variables the body had not computed yet.
	firstDef := map[*ir.Reg]int{}
	lastUse := map[*ir.Reg]int{}
	note := func(v *ir.Reg, line int, use bool) {
		if v == nil || line <= 0 {
			return
		}
		if use {
			if line > lastUse[v] {
				lastUse[v] = line
			}
			return
		}
		if firstDef[v] == 0 || line < firstDef[v] {
			firstDef[v] = line
		}
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			line := instrLine(fn, b, ins)
			use, def := ir.DefUse(ins)
			for _, u := range use {
				note(u, line, true)
			}
			for _, d := range def {
				note(d, line, false)
			}
		}
		line := termLine(fn, b)
		for _, u := range ir.TermUses(b.Term) {
			note(u, line, true)
		}
		for _, d := range ir.TermDefs(b.Term) {
			note(d, line, false)
		}
	}

	seen := map[key]int{}
	var vars []Var
	add := func(line int, live map[*ir.Reg]bool) {
		if line <= 0 {
			return
		}
		for r := range live {
			if !user[r.Name] {
				continue
			}
			c, ok := colors[r]
			if !ok {
				continue
			}
			if f := firstDef[r]; f > 0 && line < f {
				continue // not computed yet at this line
			}
			if line > lastUse[r] {
				continue // already dead
			}
			k := key{line, r.Name}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = c
			vars = append(vars, Var{Line: line, Name: r.Name, Reg: c, Type: types[r.Name]})
		}
	}

	for _, b := range fn.Blocks {
		live := map[*ir.Reg]bool{}
		for r := range out[b] {
			live[r] = true
		}
		for _, u := range ir.TermUses(b.Term) {
			live[u] = true
		}
		add(termLine(fn, b), live)
		for i := len(b.Instrs) - 1; i >= 0; i-- {
			ins := b.Instrs[i]
			line := instrLine(fn, b, ins)
			add(line, live) // live before this instruction
			use, def := ir.DefUse(ins)
			for _, d := range def {
				delete(live, d)
			}
			for _, u := range use {
				live[u] = true
			}
			add(line, live) // live after it (so a just-computed value shows)
		}
	}
	sort.Slice(vars, func(i, j int) bool {
		if vars[i].Line != vars[j].Line {
			return vars[i].Line < vars[j].Line
		}
		return vars[i].Reg < vars[j].Reg
	})
	return vars
}

// instrLine is the 1-based .icg source line an IR instruction was lowered from,
// falling back to its block's line when the per-instruction map has no entry.
func instrLine(fn *ir.Function, b *ir.Block, ins ir.Instr) int {
	if s := fn.SrcLines[ins]; s > 0 {
		return s
	}
	return b.SrcLine
}

// termLine is the 1-based source line a block's terminator was lowered from.
func termLine(fn *ir.Function, b *ir.Block) int {
	if s := fn.SrcTerms[b.Term]; s > 0 {
		return s
	}
	return b.SrcLine
}

// userVarNames returns the set of source variable names (locals, parameters and
// range variables) and their declared types, so debugVars can skip the
// compiler's internal temporaries (which use names like "swlt", "jidx", "read").
func userVarNames(info *sema.Info) (map[string]bool, map[string]string) {
	names := map[string]bool{}
	types := map[string]string{}
	if info == nil {
		return names, types
	}
	for _, fi := range info.Funcs {
		for _, p := range fi.Params {
			names[p] = true
		}
	}
	for id, t := range info.DeclTypes {
		if id == nil {
			continue
		}
		names[id.Name] = true
		types[id.Name] = t.String()
	}
	return names, types
}

// checkStackRegion rejects user stack accesses that reach into the compiler's
// data/spill region. Dynamic addresses and unbounded push are reported by the
// stack report instead: IC10 programs use them, so they are not compile errors.
func checkStackRegion(fn *ir.Function, info *sema.Info, spillCount int, opts Options, diags *diag.Bag) {
	base := userLimit(info, spillCount, opts)
	// Dynamic mode puts the boundary just below the compiler's data/spills, so
	// they always fit; the fixed mode must check that they still do.
	if !opts.DynamicStack {
		if need := info.DataSize + spillCount; need > sema.StackSize-base {
			diags.ErrorfCode("stack-compiler-overflow", info.Main.Pos(),
				"the compiler needs %d stack slots but only %d are above the %d-slot user stack",
				need, sema.StackSize-base, base)
			return
		}
	}
	for _, u := range fn.UserStackUses {
		if u.Dynamic || u.Slot < base {
			continue
		}
		diags.ErrorfCode("stack-overlap", u.Pos,
			"stack slot %d is above the %d-slot user stack [0..%d]; raise --user-stack or use --dynamic-stack",
			u.Slot, base, base-1)
	}
	if d, unbounded := analyzeDepth(fn); !unbounded && d > base {
		diags.ErrorfCode("stack-overlap", info.Main.Pos(),
			"push depth %d exceeds the %d-slot user stack; raise --user-stack or use --dynamic-stack",
			d, base)
	}
}

// parseAndCheck lexes, parses and type-checks the source. For multi-chip files
// it returns the first chip's info; the graph/size/stack tools use it.
func parseAndCheck(name string, src []byte, opts Options) (*sema.Info, *diag.Bag, bool) {
	file := source.NewFile(name, src)
	diags := &diag.Bag{}
	toks := lexer.Tokenize(file, diags)
	tree := parser.Parse(file, toks, diags)
	if diags.HasErrors() {
		return nil, diags, false
	}
	if opts.Imports {
		expandImports(tree, name, opts.LibDirs, diags)
		if diags.HasErrors() {
			return nil, diags, false
		}
	}
	common, chips := splitChips(tree)
	private := resolvePrivateStack(src, len(chips) > 0)
	target := tree
	if len(chips) > 0 {
		target = &ast.File{Decls: mergeDecls(common, chips[0].Decls)}
	}
	info := checkInfo(target, name, diags, opts)
	if info.Main == nil {
		diags.ErrorfCode("no-main", source.Pos{File: name, Line: 1, Col: 1}, "no main function found")
	}
	if diags.HasErrors() {
		return nil, diags, private
	}
	return info, diags, private
}

// checkInfo type-checks one already-parsed program (a single-chip file, or a
// chip merged with the shared declarations). It returns a nil Info only when
// semantic checking failed to produce one.
func checkInfo(tree *ast.File, name string, diags *diag.Bag, opts Options) *sema.Info {
	info := sema.CheckWithOptions(tree, diags, sema.Options{
		FixedDataBase: fixedDataBase(opts),
		AutoTable:     opts.AutoTable,
	})
	if info.DataSize > 0 {
		switch {
		case info.Sentinel < 0:
			// The data segment (with version sentinel) is larger than the whole
			// stack, so the sentinel slot wraps negative. --dynamic-stack skips
			// the user-stack overflow check in checkStackRegion, so this guard is
			// the only thing stopping the loader/runtime from emitting
			// `put/get db -1` and halting the chip on the first instruction
			// (review C5, §2.9-G4).
			diags.ErrorfCode("data-too-large", source.Pos{File: name, Line: 1, Col: 1},
				"data segment needs %d slots but the stack has only %d; reduce the table size",
				info.DataSize, sema.StackSize)
		case info.Sentinel+info.DataSize > sema.StackSize:
			diags.ErrorfCode("data-too-large", source.Pos{File: name, Line: 1, Col: 1},
				"data segment [%d..%d] exceeds the %d-slot stack", info.Sentinel, info.Sentinel+info.DataSize-1, sema.StackSize)
		}
	}
	return info
}

// envSwitches reads the legacy environment switches once at the public API
// boundary. Compiler internals take explicit options.
func envSwitches() (noCheck, noOutline, noOpt bool) {
	return envEnabled("IC10C_NO_CHECK"),
		envEnabled("IC10C_NO_OUTLINE"),
		envEnabled("IC10C_NO_OPT")
}

// lowerAndOptimize lowers a checked program to IR and runs the optimiser.
func lowerAndOptimize(info *sema.Info, opts Options, outline map[string]bool, inlineConstArgs, noCheck, noOpt bool, diags *diag.Bag) *ir.Function {
	fn := lower.Lower(info, diags, lower.Options{
		StableInsOrder:  opts.StableInsOrder,
		DataCheck:       !opts.NoDataCheck && !opts.Unsafe,
		DataAccessStack: opts.DataAccessStack,
		Outline:         outline,
		InlineConstArgs: inlineConstArgs,
		JumpTable:       opts.JumpTable,
		Fast:            opts.Fast,
		TickDispatch:    opts.tickDispatch,
		DispatchTree:    opts.dispatchTree,
		NoCheck:         noCheck,
		// Folding a data read removes the stack load, so it would also bypass
		// --unsafe/--no-data-check (which the tests use to observe the raw
		// stack). Keep the load in that mode.
		FoldData:  !opts.NoFoldDataReads && !opts.NoDataCheck && !opts.Unsafe,
		RecordBus: opts.recordBus,
		// The folding decision depends on the effective per-line limit.
		MaxLineLen: opts.editorLimits().LineLen,
		NoPopBank:  opts.NoPopBank,
	})
	if diags.HasErrors() {
		return nil
	}
	fn.UserLimit = userLimit(info, 0, opts)
	fn.DataBase = compilerBase(info, 0, opts)
	fn.PrivateStack = opts.PrivateStack
	fn.NoMem2Reg = opts.NoMem2Reg
	fn.NoGlobalProp = opts.NoGlobalProp
	fn.NoLICM = opts.NoLICM
	fn.RedundantDeviceWrites = opts.RedundantDeviceWrites
	// Budget skip (docs/fast-statemachine.md P2 cost control): an --fast
	// candidate whose lowered form is far larger than the line budget can
	// ever hold is dropped before the fixpoint optimiser runs — unrolled IR
	// makes the optimiser super-linearly expensive (measured: the aggressive
	// pool spent seconds on IR 4x over budget that codegen was going to
	// reject anyway). The bound is deliberately loose (3x the runtime line
	// limit) and only applies to the aggressive half of the --fast pool;
	// default-mode and conservative candidates compile untouched.
	if opts.Fast && countLoweredInstrs(fn) > 3*opts.editorLimits().Lines {
		return nil
	}
	if !noOpt {
		if err := opt.Optimize(fn); err != nil {
			diags.Errorf(info.Main.Pos(), "internal error: %v", err)
			return nil
		}
	}
	return fn
}

// countLoweredInstrs sums the instructions (including terminators) of a
// freshly lowered function, used as a cheap size proxy before optimisation.
func countLoweredInstrs(fn *ir.Function) int {
	n := 0
	for _, b := range fn.Blocks {
		n += len(b.Instrs)
		if b.Term != nil {
			n++
		}
	}
	return n
}
