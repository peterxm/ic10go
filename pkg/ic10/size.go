package ic10

import (
	"fmt"
	"sort"

	"ic10go/internal/ast"
	"ic10go/internal/codegen"
	"ic10go/internal/diag"
	"ic10go/internal/ir"
	"ic10go/internal/lexer"
	"ic10go/internal/opt"
	"ic10go/internal/parser"
	"ic10go/internal/regalloc"
	"ic10go/internal/sema"
	"ic10go/internal/source"
)

// SizeReport is the compiled program's IC10 line budget broken down by source
// function. A function inlined at several call sites contributes its body once
// per call site, so a high count marks a good candidate for simplification or
// for letting the compiler outline it.
type SizeReport struct {
	Total    int            // total IC10 lines
	Limit    int            // the IC10 line limit in effect (default 128)
	ByFunc   map[string]int // source function -> lines ("" = main)
	Outlined []string       // functions emitted once as subroutines
	PeakLive int            // max virtual registers live at any program point
	Spills   int            // stack slots used for register spilling
	Stack    StackReport    // user vs compiler stack usage
	// Chips holds one report per chip for a multi-chip program; empty for a
	// single-chip program (where this report itself describes the program).
	Chips []ChipSizeReport
}

// ChipSizeReport is one chip's size breakdown in a multi-chip program.
type ChipSizeReport struct {
	Name     string
	Total    int
	Limit    int
	ByFunc   map[string]int
	Outlined []string
	PeakLive int
	Spills   int
	Stack    StackReport
}

// StackReport splits the persistent stack into the region user code may address
// and the region the compiler owns. push/pop and explicit absolute accesses
// (db.stack[addr], poke, get/put db) live in the user region
// [0, UserLimit-1]; the data segment and register spills live in the compiler
// region [UserLimit, Total-1].
type StackReport struct {
	Total         int  // stack slots (512)
	Dynamic       bool // the user limit is the dynamic compiler boundary
	UserLimit     int  // size of the user region
	UserUsed      int  // number of distinct user slots used
	UserMax       int  // highest user slot touched + 1
	UserPush      int  // push/pop depth
	UserManual    int  // highest explicit db.stack[]/poke address + 1
	CompilerBase  int  // first slot of the compiler region (dynamic mode)
	CompilerUsed  int  // data segment + register spills
	DataSlots     int
	SpillSlots    int
	UserUnbounded bool
	UserDynamic   bool // a user stack address is not a compile-time constant
}

// StackWarning returns an advisory when the program addresses the persistent
// stack through a runtime value (db.stack[reg], poke(reg), get/put(db, reg))
// while the compiler owns stack slots (a data segment or register spills). Such
// addresses cannot be checked against the compiler region, so a too-large index
// can silently overwrite the data segment at runtime. It returns "" when there
// is nothing to warn about.
func StackWarning(r StackReport) string {
	if !r.UserDynamic || r.CompilerUsed == 0 {
		return ""
	}
	return fmt.Sprintf("a user stack address is a runtime value (db.stack[reg]/poke(reg)); "+
		"the compiler cannot check it against the compiler region [%d..%d], so keep the "+
		"max index below %d (declare the boundary with --user-stack; --dynamic-stack "+
		"does not check it either)", r.CompilerBase, StackSize-1, r.CompilerBase)
}

// Size compiles the source and returns a per-function line breakdown. It uses
// the same candidate selection as Compile (including pragmas, dispatch-tree,
// pop-bank/LICM/global-propagation variants and --fast scoring).
func Size(name string, src []byte, opts Options) (*SizeReport, error) {
	rep, _, err := SizeWithDiagnostics(name, src, opts)
	return rep, err
}

// SizeWithDiagnostics is Size plus the compilation diagnostics, so CLI tools
// can render parse/semantic errors with carets.
func SizeWithDiagnostics(name string, src []byte, opts Options) (*SizeReport, *diag.Bag, error) {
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
		return nil, diags, fmt.Errorf("compile failed")
	}
	if opts.Imports {
		expandImports(tree, name, opts.LibDirs, diags)
		if diags.HasErrors() {
			return nil, diags, fmt.Errorf("compile failed")
		}
	}
	common, chips := splitChips(tree)
	private := resolvePrivateStack(src, len(chips) > 0)
	if len(chips) == 0 {
		info := checkInfo(tree, name, diags, opts)
		if info.Main == nil {
			diags.ErrorfCode("no-main", source.Pos{File: name, Line: 1, Col: 1}, "no main function found")
		}
		if info == nil || diags.HasErrors() {
			return nil, diags, fmt.Errorf("compile failed")
		}
		rep, err := sizeInfo(info, opts, private, diags)
		return rep, diags, err
	}
	rep := &SizeReport{}
	var firstErr error
	if top := topMain(common); top != nil {
		diags.Errorf(top.Pos(), "top-level main cannot be mixed with chip blocks; move it into a chip")
	}
	for _, ch := range chips {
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
		cr, err := sizeInfo(info, opts, private, cdiags)
		mergeDiags(diags, cdiags)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		rep.Chips = append(rep.Chips, ChipSizeReport{
			Name:     ch.Name.Name,
			Total:    cr.Total,
			Limit:    cr.Limit,
			ByFunc:   cr.ByFunc,
			Outlined: cr.Outlined,
			PeakLive: cr.PeakLive,
			Spills:   cr.Spills,
			Stack:    cr.Stack,
		})
		if len(rep.Chips) == 1 {
			rep.Total, rep.Limit, rep.ByFunc, rep.Outlined = cr.Total, cr.Limit, cr.ByFunc, cr.Outlined
			rep.PeakLive, rep.Spills, rep.Stack = cr.PeakLive, cr.Spills, cr.Stack
		}
	}
	if diags.HasErrors() {
		return nil, diags, firstErr
	}
	if len(rep.Chips) == 0 {
		return nil, diags, firstErr
	}
	return rep, diags, firstErr
}

// sizeInfo analyses one checked program/chip and returns its size report.
func sizeInfo(info *sema.Info, opts Options, private bool, diags *diag.Bag) (*SizeReport, error) {
	opts.PrivateStack = private
	cbag := &diag.Bag{}
	res, err := compileInfo(info, opts, cbag)
	mergeDiags(diags, cbag)
	if err != nil {
		return nil, err
	}
	if res.plan == nil || res.Code == "" {
		return nil, fmt.Errorf("compile failed")
	}
	fn, o, err := materializePlan(info, opts, res.plan)
	if err != nil {
		return nil, err
	}
	reserved := info.DataSize
	if fixedDataBase(o) > 0 {
		reserved = 0
	}
	spillMode := regalloc.SpillDB
	if o.SpillStack {
		if fn.ReservedRegs[NumRegs-1] {
			return nil, fmt.Errorf("--spill stack uses r15 as its scratch register; reserveRegs must not include r15")
		}
		spillMode = regalloc.SpillStack
	}
	colors, spillCount, err := regalloc.AllocateReservedSpillsMode(fn, NumRegs, reserved, spillMode)
	if err != nil {
		return nil, err
	}
	if o.MergeRenamedTails {
		if opt.MergeTailsRenamed(fn, colors) {
			fn.BuildCFG()
		}
	} else if opt.MergeTailsColored(fn, colors) {
		fn.BuildCFG()
	}
	_, rep, err := codegen.GenerateReportWithOptions(fn, colors, codegen.Options{
		RelJump:    o.RelJump,
		SpillDB:    !o.SpillStack,
		Limits:     o.editorLimits(),
		LegacyByID: o.LegacyByID,
		NaNSafe:    o.NaNSafe,
	})
	if err != nil {
		return nil, err
	}
	report := &SizeReport{
		Total:    rep.Total,
		Limit:    o.editorLimits().Lines,
		ByFunc:   rep.ByFunc,
		PeakLive: maxPressure(fn),
		Spills:   spillCount,
		Stack:    stackReport(fn, info, spillCount, o),
	}
	if res.plan.outline != nil {
		for n := range res.plan.outline {
			report.Outlined = append(report.Outlined, n)
		}
		sort.Strings(report.Outlined)
	}
	return report, nil
}

// compilerBase returns the first stack slot the compiler owns: the data segment
// and register spills sit at the top, so the base is the lowest slot either
// occupies. User code may address [0, base-1].
func compilerBase(info *sema.Info, spillSlots int, opts Options) int {
	if fixedDataBase(opts) > 0 {
		// "middle" layout: data starts at FixedDataBase and spills grow down
		// from the top; the region between is compiler-owned too.
		return sema.FixedDataBase
	}
	base := sema.StackSize - info.DataSize - spillSlots
	if base < 0 {
		base = 0
	}
	return base
}

// userLimit is the size of the user stack region. By default it is the fixed
// UserStackLimit (DefaultUserStack when unset); with DynamicStack it is the
// boundary below the compiler's data/spill region.
func userLimit(info *sema.Info, spillSlots int, opts Options) int {
	if opts.DynamicStack {
		return compilerBase(info, spillSlots, opts)
	}
	n := opts.UserStackLimit
	if n <= 0 {
		n = DefaultUserStack
	}
	if n > sema.StackSize {
		n = sema.StackSize
	}
	return n
}

// stackReport combines the CFG push depth with explicit absolute accesses and
// the compiler's data/spill usage into one report.
func stackReport(fn *ir.Function, info *sema.Info, spillSlots int, opts Options) StackReport {
	push, unbounded := analyzeDepth(fn)
	// UserUsed counts the distinct slots the user touches: the push/pop range
	// [0, push-1] plus each explicit db.stack[]/poke slot.
	used := map[int]bool{}
	if !unbounded {
		for i := 0; i < push; i++ {
			used[i] = true
		}
	}
	for _, u := range fn.UserStackUses {
		if !u.Dynamic {
			used[u.Slot] = true
		}
	}
	max := 0
	for slot := range used {
		if slot+1 > max {
			max = slot + 1
		}
	}
	base := compilerBase(info, spillSlots, opts)
	return StackReport{
		Total:         sema.StackSize,
		Dynamic:       opts.DynamicStack,
		UserLimit:     userLimit(info, spillSlots, opts),
		UserUsed:      len(used),
		UserMax:       max,
		UserPush:      push,
		UserManual:    fn.UserStackManual,
		CompilerBase:  base,
		CompilerUsed:  info.DataSize + spillSlots,
		DataSlots:     info.DataSize,
		SpillSlots:    spillSlots,
		UserUnbounded: unbounded,
		UserDynamic:   fn.UserStackDynamic,
	}
}

// maxPressure returns the maximum number of virtual registers live at any
// program point — the register pressure the allocator must fit into 16.
func maxPressure(fn *ir.Function) int {
	_, out := ir.Liveness(fn)
	peak := 0
	for _, b := range fn.Blocks {
		live := map[*ir.Reg]bool{}
		for r := range out[b] {
			live[r] = true
		}
		for _, r := range ir.TermUses(b.Term) {
			live[r] = true
		}
		if len(live) > peak {
			peak = len(live)
		}
		for i := len(b.Instrs) - 1; i >= 0; i-- {
			u, d := ir.DefUse(b.Instrs[i])
			for _, r := range d {
				delete(live, r)
			}
			for _, r := range u {
				live[r] = true
			}
			if len(live) > peak {
				peak = len(live)
			}
		}
	}
	return peak
}
