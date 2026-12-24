// Package lower translates a type-checked AST into IR. Functions are inlined at
// this stage, so the resulting IR contains no calls.
package lower

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"ic10go/internal/ast"
	"ic10go/internal/builtin"
	"ic10go/internal/diag"
	"ic10go/internal/ir"
	"ic10go/internal/sema"
	"ic10go/internal/source"
	"ic10go/internal/token"
)

// Options controls lowering.
type Options struct {
	// StableInsOrder emits IC10 "ins" with the stable branch's argument order
	// (offset length field) instead of the documented (field offset length).
	StableInsOrder bool
	// DataCheck emits a runtime check that the persistent data segment is
	// installed (version sentinel matches) before running main.
	DataCheck bool
	// DataAccessStack reads the data segment through the local stack
	// (poke/peek with sp save/restore) instead of get/put db. This works on a
	// device host, where db is the device rather than the chip housing.
	DataAccessStack bool
	// Outline lists user functions to emit once as subroutines instead of
	// inlining them at every call site. See PlanOutlines.
	Outline map[string]bool
	// InlineConstArgs keeps the old specialisation: a call whose arguments are
	// all compile-time constants is inlined so the optimiser can fold the body,
	// even when the function is otherwise outlined. When false, constant-arg
	// calls are outlined too, which lets the size model share a large body that
	// cannot fold away (e.g. one keyed on device ports).
	InlineConstArgs bool
	// JumpTable lowers dense integer switches to a computed jump through a
	// table of `j` instructions. Off by default.
	JumpTable bool
	// TickDispatch enables the switch-dispatch transforms for tick cost:
	// constant cases are tested in descending body-cost order (minimax on the
	// worst path). Pairs with --fast's scoring; off by default so default
	// builds stay byte-identical.
	TickDispatch bool
	// DispatchTree lowers eligible constant switches (whole-number distinct
	// values, >= treeDispatchMin) to a balanced compare tree with per-leaf
	// equality re-checks instead of the linear chain. Implies TickDispatch
	// eligibility checks. See docs/fast-statemachine.md P3b.
	DispatchTree bool
	// Fast prefers per-tick speed over size: it relaxes the loop-unroll gates
	// (larger trip/body, calls allowed) and enables the tick-priority
	// candidate model in pkg/ic10 (see docs/fast-statemachine.md).
	Fast bool
	// NoCheck disables logic-type validation.
	NoCheck bool
	// FoldData folds constant-index data-table reads to their literal value
	// instead of emitting a get from the data segment.
	FoldData bool
	// RecordBus, when set, is called for every `Bus.slot` read (write=false) or
	// write (write=true) with the access point used, so the caller can check
	// producer/consumer counts and wire a multi-chip VM.
	RecordBus func(bus, slot, devConn string, write bool)
	// MaxLineLen is the IC10 per-line character limit. It caps how long a
	// data-table literal may be for constant folding to inline it (see
	// dataConst), so folding cannot push a line over the limit. Zero uses the
	// conservative 90-character default.
	MaxLineLen int
	// NoPopBank disables folding a run of consecutive pop() into one `pop rrN`
	// bank loop. The compiler tries both and keeps the shorter.
	NoPopBank bool
}

// emitDataCheck verifies the persistent data segment is installed: it reads the
// version sentinel and halts the chip when it does not match.
func (l *lowerer) emitDataCheck() {
	body := l.newBlock()
	halt := l.newBlock()
	r := l.emitDataRead(&ir.Const{V: float64(l.info.Sentinel)})
	l.b.SetTerm(&ir.Br{Cond: ir.Ne, A: r, B: &ir.Const{V: l.info.DataVersion}, Then: halt, Else: body})
	l.b.SetBlock(halt)
	// 9999 is the halt marker; codegen renders it as a line past the configured
	// program length (see codegen.haltMarker/haltTarget).
	l.b.SetTerm(&ir.JmpDyn{Target: &ir.Const{V: 9999}})
	l.b.SetBlock(body)
}

// emitDataRead reads one data-segment slot. In get mode it is a single
// get(db, addr); in stack mode it saves sp, points sp just past addr, peeks,
// then restores sp (device-host compatible).
func (l *lowerer) emitDataRead(addr ir.Value) ir.Value {
	r := l.b.NewReg("data")
	if !l.opts.DataAccessStack {
		l.b.Emit(&ir.Builtin{Name: "get", Dst: r, Args: []ir.Value{&ir.Device{Name: "db"}, addr}})
		return r
	}
	saved := l.b.NewReg("spsave")
	l.b.Emit(&ir.LoadSpecial{Dst: saved, Name: "sp"})
	top := l.b.NewReg("sptop")
	l.emitBin(ir.Add, top, addr, &ir.Const{V: 1})
	l.b.Emit(&ir.StoreSpecial{Name: "sp", Src: top})
	l.b.Emit(&ir.Builtin{Name: "peek", Dst: r})
	l.b.Emit(&ir.StoreSpecial{Name: "sp", Src: saved})
	return r
}

// Lower compiles the program's main function into an IR function.
func Lower(info *sema.Info, diags *diag.Bag, opts Options) *ir.Function {
	l := &lowerer{
		b:            ir.NewBuilder("main"),
		info:         info,
		diags:        diags,
		labels:       map[string]*ir.Block{},
		devices:      info.Devices,
		labelDef:     map[string]source.Pos{},
		labelUse:     map[string]source.Pos{},
		noCheck:      opts.NoCheck,
		opts:         opts,
		outline:      opts.Outline,
		outlined:     map[string]*outlinedFunc{},
		pureFuncs:    computePureFuncs(info),
		labeledFuncs: computeLabeledFuncs(info),
	}
	l.labelNames = map[string]bool{}
	l.srcLines = map[ir.Instr]int{}
	l.srcTerms = map[ir.Term]int{}
	l.b.OnEmit = func(ins ir.Instr) {
		if l.srcLine > 0 {
			l.srcLines[ins] = l.srcLine
		}
	}
	l.b.OnTerm = func(t ir.Term) {
		if l.srcLine > 0 {
			l.srcTerms[t] = l.srcLine
		}
	}
	collectLabels(info.Main.Body.List, l.labelNames)
	for _, fi := range info.Funcs {
		collectLabels(fi.Decl.Body.List, l.labelNames)
	}
	scope := map[string]ir.Value{}
	for name, v := range info.Consts {
		if _, deferred := info.ConstExprs[name]; deferred {
			continue // lowered from the original expression on each use
		}
		if math.IsNaN(v) {
			scope[name] = &ir.Const{V: math.NaN(), Special: "nan"}
			continue
		}
		scope[name] = &ir.Const{V: v}
	}
	for name, raw := range info.RawConsts {
		scope[name] = &ir.Const{Raw: raw}
	}
	l.scopes = append(l.scopes, scope)
	l.pushScope() // main's body has its own lexical scope; functions see only globals

	if info.Main != nil {
		l.notePos(info.Main.Pos())
	}
	end := l.newBlock()
	l.inline = append(l.inline, inlineCtx{end: end})

	if len(info.Data) > 0 && opts.DataCheck {
		l.emitDataCheck()
	}

	l.lowerStmts(info.Main.Body.List)
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: end})
	}
	l.b.SetBlock(end)
	l.b.SetTerm(&ir.Ret{})
	l.popScope() // back to globals for outlined function bodies

	// Emit the bodies of outlined functions once, after the main flow. Lowering
	// one body can discover another outlined callee (a non-leaf body calls an
	// outlined function), so use a worklist: a slice range would freeze the
	// length and silently drop those bodies.
	for i := 0; i < len(l.pending); i++ {
		l.lowerOutlined(l.pending[i])
	}

	for name, pos := range l.labelUse {
		if _, ok := l.labelDef[name]; !ok {
			l.diags.Errorf(pos, "undefined label %q", name)
		}
	}

	fn := l.b.Fn()
	// An unresolved computed jump (jump(reg)) could target any instruction. If
	// we can see it only carries label values / ra (the decompiled call-return
	// idiom), keep just those label blocks reachable; otherwise it could be any
	// line number and every block must stay reachable for layout/DCE.
	blockByID := map[int]*ir.Block{}
	for _, blk := range fn.Blocks {
		blockByID[blk.ID] = blk
	}
	defsByReg := map[*ir.Reg][]ir.Instr{}
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if d := ir.DefOf(ins); d != nil {
				defsByReg[d] = append(defsByReg[d], ins)
			}
		}
	}
	for _, blk := range fn.Blocks {
		jd, ok := blk.Term.(*ir.JmpDyn)
		if !ok || jd.Relative || len(jd.Table) != 0 {
			continue
		}
		if c, isConst := jd.Target.(*ir.Const); isConst && c.Raw == "" && c.Special == "" && int(c.V) == 9999 {
			continue // halt marker
		}
		targetReg, isReg := jd.Target.(*ir.Reg)
		if !isReg {
			jd.All = append([]*ir.Block(nil), fn.Blocks...)
			continue
		}
		wild := false
		var targets []*ir.Block
		for _, ins := range defsByReg[targetReg] {
			switch v := ins.(type) {
			case *ir.Assign:
				switch src := v.Src.(type) {
				case *ir.Reg:
					// another register copy (e.g. the value moved out of ra)
				case *ir.Const:
					if id, ok := ir.LabelRefID(src.Raw); ok {
						if tb := blockByID[id]; tb != nil {
							targets = append(targets, tb)
						}
					} else if src.Raw == "" && src.Special == "" && src.V == 9999 {
						// halt marker
					} else if src.Raw == "" && src.Special == "" {
						// A numeric 0 comes from a variable's zero initializer
						// (the real target is assigned a label/ra value before
						// the jump); nonzero numeric targets could address any
						// line, so keep every block.
						if src.V != 0 {
							wild = true
						}
					} else {
						wild = true // unknown raw/special address
					}
				default:
					wild = true
				}
			case *ir.LoadSpecial:
				// `x := ra` is the subroutine return idiom; calls already carry
				// their return edge.
			default:
				wild = true
			}
		}
		if wild {
			jd.All = append([]*ir.Block(nil), fn.Blocks...)
		} else {
			jd.All = targets
		}
	}
	fn.SrcLines = l.srcLines
	fn.SrcTerms = l.srcTerms
	fn.UserStackManual = l.userStackMax
	fn.UserStackDynamic = l.userStackDyn
	fn.UserStackUses = l.userStackUses
	for _, blk := range fn.Blocks {
		if blk.Term == nil {
			blk.Term = &ir.Ret{}
		}
	}
	fn.BuildCFG()
	simplify(fn)
	return fn
}

// noteUserStack records an explicit user access to the persistent stack at addr
// (an already-lowered value). The partition between the user region and the
// compiler's data/spill region is only known after register allocation, so the
// access is recorded here and checked by the caller. Addresses outside the
// 512-slot stack are always rejected.
func (l *lowerer) noteUserStack(pos source.Pos, addr ir.Value) {
	c, ok := addr.(*ir.Const)
	if !ok || c.Raw != "" || c.Special != "" {
		l.userStackDyn = true
		l.userStackUses = append(l.userStackUses, ir.UserStackUse{Dynamic: true, Pos: pos})
		return
	}
	slot := int(c.V)
	if float64(slot) != c.V || slot < 0 || slot >= sema.StackSize {
		l.diags.ErrorfCode("stack-addr-range", pos,
			"stack slot %v is out of range [0, %d]", c.V, sema.StackSize-1)
		return
	}
	l.userStackUses = append(l.userStackUses, ir.UserStackUse{Slot: slot, Pos: pos})
	if slot+1 > l.userStackMax {
		l.userStackMax = slot + 1
	}
}

// simplify redirects jumps through empty blocks so that later stages can avoid
// emitting redundant branches.
func simplify(fn *ir.Function) {
	resolve := func(b *ir.Block) *ir.Block {
		seen := map[*ir.Block]bool{}
		for b != nil && !seen[b] {
			seen[b] = true
			if len(b.Instrs) != 0 {
				return b
			}
			j, ok := b.Term.(*ir.Jmp)
			if !ok {
				return b
			}
			b = j.Target
		}
		return b
	}
	for _, b := range fn.Blocks {
		// Only branch-like terminators are collapsed. Call/BrCall are excluded:
		// codegen relies on their return block being laid out immediately after
		// the call, so collapsing it through an empty trampoline would move it.
		switch t := b.Term.(type) {
		case *ir.Jmp:
			t.Target = resolve(t.Target)
		case *ir.Br:
			t.Then = resolve(t.Then)
			t.Else = resolve(t.Else)
		case *ir.BrApprox:
			t.Then = resolve(t.Then)
			t.Else = resolve(t.Else)
		case *ir.BrApproxZero:
			t.Then = resolve(t.Then)
			t.Else = resolve(t.Else)
		}
	}
	fn.BuildCFG()
}

type inlineCtx struct {
	result  *ir.Reg
	results []*ir.Reg
	end     *ir.Block
}

type loopCtx struct {
	breakB    *ir.Block
	continueB *ir.Block
	label     string // name of the loop label (from a preceding `label Name:`)
}

type lowerer struct {
	b     *ir.Builder
	info  *sema.Info
	diags *diag.Bag

	scopes []map[string]ir.Value
	inline []inlineCtx
	loops  []loopCtx
	stack  []string // names of functions currently being inlined
	// pendingLoopLabel is the label of the loop about to be lowered (a
	// `label Name:` immediately preceding a for/range/switch).
	pendingLoopLabel string
	// srcLine is the .icg source line of the statement currently being lowered;
	// new blocks are tagged with it for the source line map.
	srcLine int
	// inOutlineBody is set while lowering an outlined function's body: every
	// call inside must be inlined, so the body holds no `jal` and IC10's single
	// return-address register stays safe (D3a).
	inOutlineBody bool
	// srcLines / srcTerms record the source line each instruction and
	// terminator was emitted from, for the codegen line map.
	srcLines map[ir.Instr]int
	srcTerms map[ir.Term]int
	// outline marks functions emitted once as subroutines instead of inlined.
	outline  map[string]bool
	outlined map[string]*outlinedFunc
	pending  []string
	// pureFuncs marks user functions free of observable side effects.
	pureFuncs map[string]bool
	// labeledFuncs marks functions containing low-level labels (or calling
	// such a function); they must not be inlined or unrolled twice.
	labeledFuncs map[string]bool
	labels       map[string]*ir.Block
	// devices maps a const device alias to its port (d0..d5 / db).
	devices map[string]string
	// devScopes and dataScopes bind inlined function parameters that receive a
	// device port or a data table (scoped so the same function can be inlined
	// with different arguments).
	devScopes  []map[string]string
	dataScopes []map[string]*sema.DataTable
	// labelDef and labelUse track low-level label definitions and references.
	labelDef map[string]source.Pos
	labelUse map[string]source.Pos
	// labelNames holds every label defined in the program, so a bare label
	// used as a value (IC10 branch operand) can be told apart from a typo.
	labelNames map[string]bool
	noCheck    bool
	opts       Options
	// userStackMax is the highest user stack slot touched by an explicit
	// absolute access (db.stack[addr], poke, get/put db), stored as slot+1.
	userStackMax int
	// userStackDyn is set when such an address is not a compile-time constant.
	userStackDyn bool
	// userStackUses records every explicit access for the partition check.
	userStackUses []ir.UserStackUse
	// tmpSeq names compiler-generated locals used to snapshot LHS subexpressions.
	tmpSeq int
	// suppressNaN suppresses constant-math warnings while lowering a top-level
	// NaN constant expression: sema already warned at its declaration.
	suppressNaN int
	// constExprStack guards against cycles while lowering ConstExprs.
	constExprStack map[string]bool
}

func (l *lowerer) freshTemp() string {
	for {
		l.tmpSeq++
		name := "__lhs" + strconv.Itoa(l.tmpSeq)
		if _, exists := l.lookup(name); !exists {
			return name
		}
	}
}

// resultType returns the declared result type of fi, treating void as no value.
func resultType(fi *sema.FuncInfo) string {
	if fi.Decl.Result == "void" {
		return ""
	}
	return fi.Decl.Result
}

// funcName is the source function currently being lowered ("" for main).
func (l *lowerer) funcName() string {
	if len(l.stack) > 0 {
		return l.stack[len(l.stack)-1]
	}
	return ""
}

// newBlock creates a block tagged with the function currently being lowered, so
// a size report can attribute emitted lines to source functions.
func (l *lowerer) newBlock() *ir.Block {
	b := l.b.NewBlock()
	b.Func = l.funcName()
	b.SrcLine = l.srcLine
	return b
}

// notePos records the source line of the statement being lowered so blocks
// created while lowering it carry it for the line map.
func (l *lowerer) notePos(p source.Pos) {
	if p.IsValid() {
		l.srcLine = p.Line
	}
}

// adoptLine tags the current block with the statement's line when the block is
// still empty, so a fresh loop/if body maps to its first statement rather than
// the enclosing for/if line.
func (l *lowerer) adoptLine() {
	if b := l.b.Cur(); b != nil && len(b.Instrs) == 0 && b.Term == nil && l.srcLine > 0 {
		b.SrcLine = l.srcLine
	}
}

// ---------------------------------------------------------------------------
// Statements
// ---------------------------------------------------------------------------

func (l *lowerer) ensure() {
	if l.b.Cur().Term != nil {
		l.b.SetBlock(l.newBlock())
	}
}

func (l *lowerer) lowerStmts(list []ast.Stmt) {
	for i := 0; i < len(list); i++ {
		l.ensure()
		l.noteLoopLabel(list, i)
		if n, ok := l.tryPopBank(list, i); ok {
			i += n - 1
			l.pendingLoopLabel = ""
			continue
		}
		l.lowerStmt(list[i])
		l.pendingLoopLabel = ""
	}
}

// popBankMin is the smallest run of consecutive pop() the compiler folds into
// one `pop rrN` loop. Four pops break even (four lines either way), so five is
// the first length that saves a line.
const popBankMin = 5

// tryPopBank folds a run of `x := pop()` at list[i:] into IC10's rrN idiom: a
// counter walks a bank of consecutive physical registers and a loop pops into
// rrCounter. It reports the number of statements consumed. The fold only runs
// for single-function programs (no outlining): reserving physical registers is
// per-function, so a second function's allocator would not know to keep them
// free.
func (l *lowerer) tryPopBank(list []ast.Stmt, i int) (int, bool) {
	if l.opts.NoPopBank || len(l.opts.Outline) > 0 || l.inOutlineBody {
		return 0, false
	}
	var names []string
	for j := i; j < len(list); j++ {
		nm, ok := popAssignName(list[j])
		if !ok {
			break
		}
		names = append(names, nm)
	}
	if len(names) < popBankMin {
		return 0, false
	}
	base, ok := l.reservePopBank(len(names))
	if !ok {
		return 0, false
	}
	// counter := base; do { pop into rrCounter; counter++ } while counter <= last
	// A bottom-tested loop so the codegen emits the IC10 idiom in four lines:
	// `move rC base` / `pop rrC` / `add rC rC 1` / `ble rC last body`.
	last := &ir.Const{V: float64(base + len(names) - 1)}
	counter := l.b.NewReg("popidx")
	l.b.Emit(&ir.Assign{Dst: counter, Src: &ir.Const{V: float64(base)}})
	body := l.newBlock()
	done := l.newBlock()
	l.b.SetTerm(&ir.Jmp{Target: body}) // elided: body is the layout successor
	l.b.SetBlock(body)
	tmp := l.b.NewReg("poptmp")
	l.b.Emit(&ir.Builtin{Name: "pop", Dst: tmp})
	l.b.Emit(&ir.StoreIndirect{Ptr: counter, Src: tmp})
	l.b.Emit(&ir.Bin{Op: ir.Add, Dst: counter, A: counter, B: &ir.Const{V: 1}})
	l.b.SetTerm(&ir.Br{Cond: ir.Le, A: counter, B: last, Then: body, Else: done})
	l.b.SetBlock(done)
	for k, nm := range names {
		l.bind(nm, &ir.Const{Raw: "r" + strconv.Itoa(base+k)})
	}
	l.b.Fn().PopBankApplied = true
	return len(names), true
}

// popAssignName matches `x := pop()` / `x = pop()` and returns x.
func popAssignName(s ast.Stmt) (string, bool) {
	a, ok := s.(*ast.AssignStmt)
	if !ok || a.Op != token.Define {
		return "", false
	}
	id, ok := a.Lhs.(*ast.Ident)
	if !ok {
		return "", false
	}
	call, ok := a.Rhs.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || fn.Name != "pop" || len(call.Args) != 0 {
		return "", false
	}
	return id.Name, true
}

// reservePopBank finds n consecutive physical registers to use as a pop bank
// and marks them reserved. It stays below 15, the stack-spill scratch register.
func (l *lowerer) reservePopBank(n int) (int, bool) {
	fn := l.b.Fn()
	if n <= 0 || n > 14 {
		return 0, false
	}
scan:
	for base := 0; base+n-1 < 15; base++ {
		for r := base; r < base+n; r++ {
			if fn.ReservedRegs[r] {
				continue scan
			}
		}
		for r := base; r < base+n; r++ {
			fn.ReservedRegs[r] = true
		}
		return base, true
	}
	return 0, false
}

// physRegIndex reports the physical register number of a constant operand that
// names one (e.g. a bank variable bound to `r5`).
func physRegIndex(c *ir.Const) (int, bool) {
	if c == nil || c.Raw == "" || c.Raw[0] != 'r' || len(c.Raw) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(c.Raw[1:])
	if err != nil || n < 0 || n > 15 {
		return 0, false
	}
	return n, true
}

func (l *lowerer) lowerBlock(b *ast.BlockStmt) {
	l.pushScope()
	l.lowerStmts(b.List)
	l.popScope()
}

// lowerStmtsCont lowers a statement list whose fall-through continuation is
// cont. Only the final statement can diverge (an if/else or a nested block).
func (l *lowerer) lowerStmtsCont(list []ast.Stmt, cont *ir.Block) {
	for i, s := range list {
		l.ensure()
		l.noteLoopLabel(list, i)
		if i == len(list)-1 {
			l.lowerStmtCont(s, cont)
			l.pendingLoopLabel = ""
			return
		}
		l.lowerStmt(s)
		l.pendingLoopLabel = ""
	}
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: cont})
	}
}

// noteLoopLabel records a `label Name:` that immediately precedes a loop, so
// the loop registers the label for `break Name` / `continue Name`.
func (l *lowerer) noteLoopLabel(list []ast.Stmt, i int) {
	if i == 0 {
		return
	}
	lbl, ok := list[i-1].(*ast.LabelStmt)
	if !ok {
		return
	}
	switch list[i].(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt:
		l.pendingLoopLabel = lbl.Name.Name
	}
}

// lowerStmtCont lowers a statement whose fall-through target is cont. Plain
// statements simply fall through; only control-flow statements need cont.
func (l *lowerer) lowerStmtCont(s ast.Stmt, cont *ir.Block) {
	l.notePos(s.Pos())
	l.adoptLine()
	switch v := s.(type) {
	case *ast.BlockStmt:
		l.pushScope()
		l.lowerStmtsCont(v.List, cont)
		l.popScope()
	case *ast.IfStmt:
		l.lowerIfCont(v, cont)
	default:
		l.lowerStmt(s)
		if l.b.Cur().Term == nil {
			l.b.SetTerm(&ir.Jmp{Target: cont})
		}
	}
}

func (l *lowerer) lowerStmt(s ast.Stmt) {
	l.notePos(s.Pos())
	l.adoptLine()
	switch s := s.(type) {
	case *ast.BlockStmt:
		l.lowerBlock(s)
	case *ast.DeclStmt:
		l.lowerDecl(s.Decl)
	case *ast.ExprStmt:
		l.lowerCallExpr(s.X, false)
	case *ast.AssignStmt:
		l.lowerAssign(s)
	case *ast.IncDecStmt:
		l.lowerIncDec(s)
	case *ast.IfStmt:
		l.lowerIf(s)
	case *ast.ForStmt:
		l.lowerFor(s)
	case *ast.RangeStmt:
		l.lowerRange(s)
	case *ast.SwitchStmt:
		l.lowerSwitch(s)
	case *ast.BreakStmt:
		if b := l.breakTarget(s.Label, s.Pos()); b != nil {
			l.b.SetTerm(&ir.Jmp{Target: b})
		}
	case *ast.ContinueStmt:
		if b := l.continueTarget(s.Label, s.Pos()); b != nil {
			l.b.SetTerm(&ir.Jmp{Target: b})
		}
	case *ast.ReturnStmt:
		l.lowerReturn(s)
	case *ast.LabelStmt:
		l.lowerLabel(s)
	case *ast.GotoStmt:
		l.b.SetTerm(&ir.Goto{Target: l.useLabel(s.Name.Name, s.Name.Pos())})
	case *ast.CallStmt:
		target := l.useLabel(s.Name.Name, s.Name.Pos())
		ret := l.newBlock()
		l.b.SetTerm(&ir.Call{Target: target, Return: ret, Nested: l.inOutlineBody})
		l.b.SetBlock(ret)
	case *ast.RetStmt:
		l.b.SetTerm(&ir.JmpRA{})
	}
}

// breakTarget resolves a break to the innermost enclosing loop/switch, or to
// the one named by the optional label.
func (l *lowerer) breakTarget(label *ast.Ident, pos source.Pos) *ir.Block {
	if label == nil {
		if len(l.loops) == 0 {
			l.diags.Errorf(pos, "break outside of loop or switch")
			return nil
		}
		return l.loops[len(l.loops)-1].breakB
	}
	for i := len(l.loops) - 1; i >= 0; i-- {
		if l.loops[i].label == label.Name {
			return l.loops[i].breakB
		}
	}
	l.diags.Errorf(pos, "no enclosing loop labeled %q", label.Name)
	return nil
}

// continueTarget resolves a continue to the innermost enclosing loop, or to
// the one named by the optional label.
func (l *lowerer) continueTarget(label *ast.Ident, pos source.Pos) *ir.Block {
	if label == nil {
		// A continue targets the innermost enclosing *loop*; a switch only gets a
		// break frame (continueB == nil) and is skipped, as in Go.
		for i := len(l.loops) - 1; i >= 0; i-- {
			if l.loops[i].continueB != nil {
				return l.loops[i].continueB
			}
		}
		l.diags.Errorf(pos, "continue outside of loop")
		return nil
	}
	for i := len(l.loops) - 1; i >= 0; i-- {
		if l.loops[i].label == label.Name {
			if l.loops[i].continueB == nil {
				l.diags.Errorf(pos, "cannot continue a switch labeled %q", label.Name)
				return nil
			}
			return l.loops[i].continueB
		}
	}
	l.diags.Errorf(pos, "no enclosing loop labeled %q", label.Name)
	return nil
}

// useLabel records a reference to a label and returns its block.
func (l *lowerer) useLabel(name string, pos source.Pos) *ir.Block {
	if _, ok := l.labelUse[name]; !ok {
		l.labelUse[name] = pos
	}
	return l.labelBlock(name)
}

// labelBlock returns (creating if needed) the block associated with a label.
func (l *lowerer) labelBlock(name string) *ir.Block {
	if b, ok := l.labels[name]; ok {
		return b
	}
	b := l.newBlock()
	l.labels[name] = b
	return b
}

func (l *lowerer) lowerLabel(s *ast.LabelStmt) {
	name := s.Name.Name
	if prev, ok := l.labelDef[name]; ok {
		l.diags.Errorf(s.Name.Pos(), "label %q already defined at %s", name, prev)
		return
	}
	l.labelDef[name] = s.Name.Pos()

	cur := l.b.Cur()
	if b, ok := l.labels[name]; ok {
		if b == cur {
			return
		}
		if cur.Term == nil {
			l.b.SetTerm(&ir.Jmp{Target: b})
		}
		l.b.SetBlock(b)
		return
	}
	if cur.Term == nil && len(cur.Instrs) == 0 {
		l.labels[name] = cur
		return
	}
	b := l.newBlock()
	if cur.Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: b})
	}
	l.labels[name] = b
	l.b.SetBlock(b)
}

// collectLabels records every label defined in a statement list.
func collectLabels(list []ast.Stmt, out map[string]bool) {
	for _, s := range list {
		walkStmt(s, func(s ast.Stmt) {
			if ls, ok := s.(*ast.LabelStmt); ok {
				out[ls.Name.Name] = true
			}
		})
	}
}

func (l *lowerer) lowerDecl(d ast.Decl) {
	switch d := d.(type) {
	case *ast.ConstDecl:
		if raw, ok := sema.EvalRaw(d.Value); ok {
			l.bind(d.Name.Name, &ir.Const{Raw: raw})
			return
		}
		v, ok := sema.Eval(d.Value, l.constEnv())
		if !ok {
			l.diags.Errorf(d.Value.Pos(), "constant %q is not a compile-time expression", d.Name.Name)
			return
		}
		if math.IsNaN(v) {
			// Keep a computed NaN as a runtime instruction (a bare nan literal
			// halts the chip); lowerExpr also warns for it.
			l.bind(d.Name.Name, l.lowerExpr(d.Value))
			return
		}
		l.bind(d.Name.Name, &ir.Const{V: v})
	case *ast.VarDecl:
		r := l.b.NewReg(d.Name.Name)
		var init ir.Value = &ir.Const{V: 0}
		if d.Value != nil {
			init = l.lowerExpr(d.Value)
		}
		l.b.Emit(&ir.Assign{Dst: r, Src: init})
		l.bind(d.Name.Name, r)
	}
}

func (l *lowerer) lowerAssign(s *ast.AssignStmt) {
	if tup, ok := s.Lhs.(*ast.TupleExpr); ok {
		l.lowerTupleAssign(s, tup)
		return
	}
	// Compound assignment is desugared into load-op-store. Resolve the target
	// once, before the RHS, so side-effecting index expressions are evaluated
	// exactly once and in lexical order.
	if s.Op != token.Assign && s.Op != token.Define {
		op, ok := compoundBinOp(s.Op)
		if !ok {
			l.diags.Errorf(s.Pos(), "unsupported assignment operator %s", s.Op)
			return
		}
		lhs := l.prepareTarget(s.Lhs)
		cur := l.lowerExpr(lhs)
		rhs := l.lowerExpr(s.Rhs)
		res := l.b.NewReg("assign")
		l.emitBin(op, res, cur, rhs)
		l.storeTo(lhs, res)
		return
	}

	if s.Op == token.Define {
		id, ok := s.Lhs.(*ast.Ident)
		if !ok {
			l.diags.Errorf(s.Lhs.Pos(), "left side of := must be an identifier")
			return
		}
		r := l.b.NewReg(id.Name)
		if l.lowerInsInto(r, s.Rhs) {
			l.bind(id.Name, r)
			return
		}
		l.b.Emit(&ir.Assign{Dst: r, Src: l.lowerExpr(s.Rhs)})
		l.bind(id.Name, r)
		return
	}

	// Plain assignment.
	if id, ok := s.Lhs.(*ast.Ident); ok {
		v, ok := l.lookup(id.Name)
		if !ok {
			if isSpecialReg(id.Name) {
				l.b.Emit(&ir.StoreSpecial{Name: id.Name, Src: l.lowerExpr(s.Rhs)})
				return
			}
			l.diags.Errorf(id.Pos(), "undefined variable %q", id.Name)
			return
		}
		if c, isConst := v.(*ir.Const); isConst {
			if n, isPhys := physRegIndex(c); isPhys {
				l.b.Emit(&ir.StoreIndirect{Ptr: &ir.Const{V: float64(n)}, Src: l.lowerExpr(s.Rhs)})
				return
			}
			l.diags.Errorf(id.Pos(), "cannot assign to constant %q", id.Name)
			return
		}
		r := v.(*ir.Reg)
		// ins reads its destination, so it must be lowered directly into the
		// assignment target rather than into a fresh temporary.
		if l.lowerInsInto(r, s.Rhs) {
			return
		}
		l.b.Emit(&ir.Assign{Dst: r, Src: l.lowerExpr(s.Rhs)})
		return
	}
	lhs := l.prepareTarget(s.Lhs)
	val := l.lowerExpr(s.Rhs)
	l.storeTo(lhs, val)
}

// lowerTupleAssign handles `x, y := f()` / `x, y = f()`: the right side must be
// a multi-value function, which is always inlined, so the results bind straight
// to the names.
func (l *lowerer) lowerTupleAssign(s *ast.AssignStmt, tup *ast.TupleExpr) {
	if s.Op != token.Define && s.Op != token.Assign {
		l.diags.Errorf(s.Pos(), "multiple assignment supports only := or =")
		return
	}
	call, ok := s.Rhs.(*ast.CallExpr)
	if !ok {
		l.diags.Errorf(s.Rhs.Pos(), "multiple assignment needs a call returning several values")
		return
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		l.diags.Errorf(call.Pos(), "multiple assignment needs a direct function call")
		return
	}
	fi, ok := l.info.Funcs[id.Name]
	if !ok {
		l.diags.Errorf(call.Pos(), "%s does not return several values", id.Name)
		return
	}
	results := l.inlineMulti(id, fi, call.Args)
	if len(results) == 0 {
		return // inlineMulti already reported the problem
	}
	if len(results) != len(tup.Elems) {
		l.diags.Errorf(call.Pos(), "%s returns %d values, but %d names are assigned", id.Name, len(results), len(tup.Elems))
		return
	}
	for i, el := range tup.Elems {
		ident, ok := el.(*ast.Ident)
		if !ok {
			l.diags.Errorf(el.Pos(), "multiple assignment target must be a name")
			continue
		}
		if s.Op == token.Define {
			r := l.b.NewReg(ident.Name)
			l.b.Emit(&ir.Assign{Dst: r, Src: results[i]})
			l.bind(ident.Name, r)
			continue
		}
		l.storeTo(ident, results[i])
	}
}

// lowerInsInto lowers an ins(...) call directly into dst, whose previous value// is the base the field is inserted into (IC10 read-modify-write). It returns
// false when e is not an ins call.
func (l *lowerer) lowerInsInto(dst *ir.Reg, e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok || id.Name != "ins" {
		return false
	}
	if len(call.Args) != 3 {
		l.diags.Errorf(call.Pos(), "ins expects 3 arguments, got %d", len(call.Args))
		return true
	}
	field := l.lowerExpr(call.Args[0])
	off := l.lowerExpr(call.Args[1])
	length := l.lowerExpr(call.Args[2])
	args := []ir.Value{field, off, length}
	if l.opts.StableInsOrder {
		args = []ir.Value{off, length, field}
	}
	l.b.Emit(&ir.Builtin{Name: "ins", Dst: dst, Args: args})
	return true
}

func (l *lowerer) lowerIncDec(s *ast.IncDecStmt) {
	op := ir.Add
	if s.Op == token.MinusMinus {
		op = ir.Sub
	}
	lhs := l.prepareTarget(s.X)
	cur := l.lowerExpr(lhs)
	res := l.b.NewReg("incdec")
	l.emitBin(op, res, cur, &ir.Const{V: 1})
	l.storeTo(lhs, res)
}

// snapshotTargetExpr evaluates an index/address expression once into a local
// temporary before the RHS is evaluated, preserving Go-style left-to-right
// order and preventing double evaluation in compound assignments.
func (l *lowerer) snapshotTargetExpr(e ast.Expr) ast.Expr {
	switch e.(type) {
	case nil, *ast.NumberLit, *ast.BoolLit, *ast.SpecialLit, *ast.Ident, *ast.DeviceLit, *ast.StringLit:
		return e
	}
	r := l.b.NewReg("lhs")
	l.b.Emit(&ir.Assign{Dst: r, Src: l.lowerExpr(e)})
	name := l.freshTemp()
	l.bind(name, r)
	return &ast.Ident{Name: name}
}

// prepareTarget rewrites an assignment target so side-effecting index/address
// subexpressions are evaluated once before the RHS.
func (l *lowerer) prepareTarget(e ast.Expr) ast.Expr {
	switch t := e.(type) {
	case *ast.SelectorExpr:
		if idx, ok := t.X.(*ast.IndexExpr); ok {
			if sel, ok := idx.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "slot" {
				newIdxExpr := l.snapshotTargetExpr(idx.Index)
				if newIdxExpr != idx.Index {
					idxCopy := *idx
					idxCopy.Index = newIdxExpr
					tCopy := *t
					tCopy.X = &idxCopy
					return &tCopy
				}
			}
		}
		return t
	case *ast.IndexExpr:
		if _, _, ok := l.stackOf(t); ok {
			newAddr := l.snapshotTargetExpr(t.Index)
			if newAddr != t.Index {
				cp := *t
				cp.Index = newAddr
				return &cp
			}
		}
		return t
	}
	return e
}

// storeTo writes a value to an assignment target (identifier, device or slot).
func (l *lowerer) storeTo(target ast.Expr, val ir.Value) {
	switch t := target.(type) {
	case *ast.Ident:
		v, ok := l.lookup(t.Name)
		if !ok {
			if isSpecialReg(t.Name) {
				l.b.Emit(&ir.StoreSpecial{Name: t.Name, Src: val})
				return
			}
			l.diags.Errorf(t.Pos(), "undefined variable %q", t.Name)
			return
		}
		if c, isConst := v.(*ir.Const); isConst {
			if n, isPhys := physRegIndex(c); isPhys {
				// A pop-bank variable: write the physical register directly.
				l.b.Emit(&ir.StoreIndirect{Ptr: &ir.Const{V: float64(n)}, Src: val})
				return
			}
		}
		r, ok := v.(*ir.Reg)
		if !ok {
			l.diags.Errorf(t.Pos(), "cannot assign to constant %q", t.Name)
			return
		}
		l.b.Emit(&ir.Assign{Dst: r, Src: val})
	case *ast.SelectorExpr:
		// Bus slot: `Bus.slot = v` writes a named network channel.
		if id, ok := t.X.(*ast.Ident); ok {
			if bi, isBus := l.busLookup(id.Name); isBus {
				ch, isSlot := bi.Slots[t.Sel.Name]
				if !isSlot {
					l.diags.Errorf(t.Sel.Pos(), "bus %q has no slot %q", id.Name, t.Sel.Name)
					return
				}
				dev, ok := l.busDefault(id.Name)
				if !ok {
					l.diags.Errorf(t.Sel.Pos(), "bus %q has no default access point in this chip; add `use %s on dev:conn` or write %s.%s[dev][conn]", id.Name, id.Name, id.Name, t.Sel.Name)
					return
				}
				l.b.Emit(&ir.Store{Dev: dev, Logic: "Channel" + itoa(float64(ch)), Src: val})
				if l.opts.RecordBus != nil {
					l.opts.RecordBus(id.Name, t.Sel.Name, dev, true)
				}
				return
			}
		}
		if dev, ok := l.deviceName(t.X); ok {
			l.checkLogic(t.Sel.Pos(), t.Sel.Name)
			l.b.Emit(&ir.Store{Dev: dev, Logic: t.Sel.Name, Src: val})
			return
		}
		if dev, idx, ok := l.slotOf(t.X); ok {
			l.checkSlot(t.Sel.Pos(), t.Sel.Name)
			l.b.Emit(&ir.StoreSlot{Dev: dev, Index: l.lowerExpr(idx), Logic: t.Sel.Name, Src: val})
			return
		}
		// Runtime-selected device: `x.Prop = v` where x holds a port index.
		if ptr, idx, ok := l.dynamicSlotOf(t.X); ok {
			l.checkSlot(t.Sel.Pos(), t.Sel.Name)
			l.b.Emit(&ir.StoreSlot{DevPtr: ptr, Index: l.lowerExpr(idx), Logic: t.Sel.Name, Src: val})
			return
		}
		if ptr, ok := l.dynamicDevice(t.X); ok {
			l.checkLogic(t.Sel.Pos(), t.Sel.Name)
			l.b.Emit(&ir.StoreDyn{DevPtr: ptr, Logic: &ir.Const{Raw: t.Sel.Name}, Src: val})
			return
		}
		l.diags.Errorf(t.Pos(), "unsupported assignment target")
	case *ast.IndexExpr:
		if dev, conn, ch, ok := l.channelOf(t); ok {
			if !l.checkChannelRange(t, conn, ch) {
				return
			}
			l.b.Emit(&ir.Store{Dev: channelDev(dev, conn), Logic: "Channel" + itoa(ch), Src: val})
			return
		}
		if dev, addr, ok := l.stackOf(t); ok {
			dv := l.deviceOperand(dev)
			av := l.lowerExpr(addr)
			if d, ok := dv.(*ir.Device); ok && d.Name == "db" {
				l.noteUserStack(t.Pos(), av)
			}
			l.b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{dv, av, val}})
			return
		}
		if bus, slot, dev, ch, ok := l.busSlotAccess(t); ok {
			if dev == "" {
				return
			}
			l.b.Emit(&ir.Store{Dev: dev, Logic: "Channel" + itoa(float64(ch)), Src: val})
			if l.opts.RecordBus != nil {
				l.opts.RecordBus(bus, slot, dev, true)
			}
			return
		}
		l.diags.Errorf(t.Pos(), "unsupported assignment target")
	default:
		l.diags.Errorf(target.Pos(), "unsupported assignment target")
	}
}

func (l *lowerer) lowerReturn(s *ast.ReturnStmt) {
	ctx := l.inline[len(l.inline)-1]
	switch {
	case len(s.Results) > 0:
		if len(ctx.results) != len(s.Results) {
			l.diags.Errorf(s.Pos(), "function returns %d values, but this returns %d", len(ctx.results), len(s.Results))
			break
		}
		for i, e := range s.Results {
			l.b.Emit(&ir.Assign{Dst: ctx.results[i], Src: l.lowerExpr(e)})
		}
	case s.Result != nil:
		v := l.lowerExpr(s.Result)
		if ctx.result != nil {
			l.b.Emit(&ir.Assign{Dst: ctx.result, Src: v})
		} else {
			l.diags.Errorf(s.Pos(), "return with a value in a void function")
		}
	}
	l.b.SetTerm(&ir.Jmp{Target: ctx.end})
}

func (l *lowerer) lowerIf(s *ast.IfStmt) {
	if s.Else == nil && s.Init == nil && l.tryLowerCondCall(s) {
		return
	}
	endB := l.newBlock()
	l.lowerIfCont(s, endB)
	l.b.SetBlock(endB)
}

// tryLowerCondCall lowers `if cond { call L }` (no else) to a single
// conditional call (IC10 b<cond>al). It reports false when the shape does not
// match or the condition is a branch-only builtin.
func (l *lowerer) tryLowerCondCall(s *ast.IfStmt) bool {
	if len(s.Then.List) != 1 {
		return false
	}
	call, ok := s.Then.List[0].(*ast.CallStmt)
	if !ok {
		return false
	}
	if !condCallSupported(s.Cond) {
		return false
	}
	endB := l.newBlock()
	target := l.useLabel(call.Name.Name, call.Name.Pos())
	cond, a, b := l.lowerCond(s.Cond)
	l.b.SetTerm(&ir.BrCall{Cond: cond, A: a, B: b, Target: target, Return: endB, Nested: l.inOutlineBody})
	l.b.SetBlock(endB)
	return true
}

// condCallSupported reports whether a condition can be lowered with lowerCond
// (i.e. it is not one of the branch-only validity builtins).
func condCallSupported(e ast.Expr) bool {
	inner := e
	if un, ok := e.(*ast.UnaryExpr); ok && un.Op == token.Not {
		inner = un.X
	}
	if call, ok := inner.(*ast.CallExpr); ok {
		if id, ok := call.Fun.(*ast.Ident); ok {
			if id.Name == "isLoadValid" || id.Name == "isStoreValid" {
				return false
			}
		}
	}
	return true
}

// lowerIfCont lowers an if/else-if chain so that every branch converges on the
// shared endB rather than each nested if allocating its own join. Flattening the
// chain lets identical branch tails (such as a call inlined into several
// branches) share one terminator, which tail merging can then factor.
func (l *lowerer) lowerIfCont(s *ast.IfStmt, endB *ir.Block) {
	if s.Init != nil {
		l.pushScope()
		defer l.popScope()
		l.lowerStmt(s.Init)
	}
	thenB := l.newBlock()
	elseB := l.newBlock()
	l.branchCond(s.Cond, thenB, elseB)

	l.b.SetBlock(thenB)
	l.pushScope()
	l.lowerStmtsCont(s.Then.List, endB)
	l.popScope()

	l.b.SetBlock(elseB)
	if s.Else == nil {
		l.b.SetTerm(&ir.Jmp{Target: endB})
		return
	}
	if nested, ok := s.Else.(*ast.IfStmt); ok {
		l.lowerIfCont(nested, endB)
		return
	}
	l.lowerStmtCont(s.Else, endB)
}

// tryUnrollFor unrolls a small constant `for i := lo; i < hi; i++` loop whose
// body neither modifies i nor jumps out. The loop variable becomes a constant,
// so table reads `T[i]` fold to a single get with a constant address. Returns
// false when the loop is not a safe candidate.
func (l *lowerer) tryUnrollFor(s *ast.ForStmt) bool {
	name, lo, ok := l.loopInit(s.Init)
	if !ok {
		return false
	}
	hi, ok := l.loopBound(s.Cond, name)
	maxTrip, maxBody := 4, 2
	if l.opts.Fast {
		maxTrip, maxBody = 8, 4
	}
	if !ok || hi <= lo || hi-lo > maxTrip {
		return false
	}
	id, ok := s.Post.(*ast.IncDecStmt)
	if !ok || id.Op != token.PlusPlus {
		return false
	}
	if pid, ok := id.X.(*ast.Ident); !ok || pid.Name != name {
		return false
	}
	if unrollUnsafe(s.Body, name) || countStatements(s.Body) > maxBody || l.bodyCallsLabeled(s.Body) {
		return false
	}
	if !l.opts.Fast && l.bodyCallsUserFunc(s.Body) {
		return false
	}
	l.pushScope()
	for k := lo; k < hi; k++ {
		l.bind(name, &ir.Const{V: float64(k)})
		l.lowerBlock(s.Body)
	}
	l.popScope()
	return true
}

// bodyCallsLabeled reports whether a body calls a function containing a label.
// Duplicating such a call would define the label twice.
func (l *lowerer) bodyCallsLabeled(body *ast.BlockStmt) bool {
	found := false
	forEachCall(body, func(c *ast.CallExpr) {
		if id, ok := c.Fun.(*ast.Ident); ok && l.labeledFuncs[id.Name] {
			found = true
		}
	})
	return found
}

// bodyCallsUserFunc reports whether a body calls a user function. Unrolling
// such a loop would duplicate the (inlined) body, which usually costs more
// lines than the loop it replaces.
func (l *lowerer) bodyCallsUserFunc(body *ast.BlockStmt) bool {
	found := false
	forEachCall(body, func(c *ast.CallExpr) {
		if id, ok := c.Fun.(*ast.Ident); ok {
			if _, isFunc := l.info.Funcs[id.Name]; isFunc {
				found = true
			}
		}
	})
	return found
}

// loopInit extracts the loop variable and its constant start from a for-init.
func (l *lowerer) loopInit(init ast.Stmt) (string, int, bool) {
	var name string
	var rhs ast.Expr
	switch v := init.(type) {
	case *ast.AssignStmt:
		if v.Op != token.Define {
			return "", 0, false
		}
		id, ok := v.Lhs.(*ast.Ident)
		if !ok {
			return "", 0, false
		}
		name, rhs = id.Name, v.Rhs
	case *ast.DeclStmt:
		vd, ok := v.Decl.(*ast.VarDecl)
		if !ok || vd.Value == nil {
			return "", 0, false
		}
		name, rhs = vd.Name.Name, vd.Value
	default:
		return "", 0, false
	}
	f, ok := sema.Eval(rhs, l.info.Consts)
	if !ok || f != math.Trunc(f) {
		return "", 0, false
	}
	return name, int(f), true
}

// loopBound extracts the exclusive upper bound from `i < hi` / `i <= hi`.
func (l *lowerer) loopBound(cond ast.Expr, name string) (int, bool) {
	be, ok := cond.(*ast.BinaryExpr)
	if !ok || (be.Op != token.Lt && be.Op != token.Le) {
		return 0, false
	}
	id, ok := be.X.(*ast.Ident)
	if !ok || id.Name != name {
		return 0, false
	}
	f, ok := sema.Eval(be.Y, l.info.Consts)
	if !ok || f != math.Trunc(f) {
		return 0, false
	}
	if be.Op == token.Le {
		return int(f) + 1, true
	}
	return int(f), true
}

// unrollUnsafe reports whether a loop body prevents unrolling: it assigns to
// the loop variable, or contains control flow that could escape the body.
func unrollUnsafe(body *ast.BlockStmt, name string) bool {
	unsafe := false
	walkStmt(body, func(s ast.Stmt) {
		switch v := s.(type) {
		case *ast.AssignStmt:
			if id, ok := v.Lhs.(*ast.Ident); ok && id.Name == name {
				unsafe = true
			}
		case *ast.IncDecStmt:
			if id, ok := v.X.(*ast.Ident); ok && id.Name == name {
				unsafe = true
			}
		case *ast.LabelStmt, *ast.BreakStmt, *ast.ContinueStmt, *ast.GotoStmt, *ast.CallStmt,
			*ast.RetStmt, *ast.ReturnStmt, *ast.ForStmt, *ast.RangeStmt:
			unsafe = true
		}
	})
	return unsafe
}

func (l *lowerer) lowerFor(s *ast.ForStmt) {
	label := l.pendingLoopLabel
	l.pendingLoopLabel = ""
	if l.tryUnrollFor(s) {
		return
	}
	l.pushScope()
	if s.Init != nil {
		l.lowerStmt(s.Init)
	}
	condB := l.newBlock()
	bodyB := l.newBlock()
	postB := l.newBlock()
	endB := l.newBlock()

	l.b.SetTerm(&ir.Jmp{Target: condB})

	l.b.SetBlock(condB)
	if s.Cond != nil {
		l.branchCond(s.Cond, bodyB, endB)
	} else {
		l.b.SetTerm(&ir.Jmp{Target: bodyB})
	}

	l.b.SetBlock(bodyB)
	l.loops = append(l.loops, loopCtx{breakB: endB, continueB: postB, label: label})
	l.lowerBlock(s.Body)
	l.loops = l.loops[:len(l.loops)-1]
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: postB})
	}

	l.b.SetBlock(postB)
	if s.Post != nil {
		l.lowerStmt(s.Post)
	}
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: condB})
	}

	l.b.SetBlock(endB)
	l.popScope()
}

// lowerRange lowers `for key [, value] := range X`. X may be a `data` table
// (value binds Table[key]) or a runtime count (0..X-1). It desugars to an
// equivalent three-part for loop so the existing optimizer (small-loop
// unrolling, Table[i] constant folding) applies unchanged.
func (l *lowerer) lowerRange(s *ast.RangeStmt) {
	base := ast.NodeBase{Pos_: s.Pos()}
	bound := s.X
	var valueExpr ast.Expr
	if t, ok := l.dataTable(s.X); ok {
		bound = &ast.NumberLit{NodeBase: base, Value: float64(len(t.Values))}
		if s.Value != nil {
			valueExpr = &ast.IndexExpr{
				NodeBase: base,
				X:        s.X,
				Index:    &ast.Ident{NodeBase: ast.NodeBase{Pos_: s.Key.Pos()}, Name: s.Key.Name},
			}
		}
	}
	body := s.Body
	if valueExpr != nil {
		valueAssign := &ast.AssignStmt{
			NodeBase: ast.NodeBase{Pos_: s.Value.Pos()},
			Lhs:      s.Value,
			Op:       token.Define,
			Rhs:      valueExpr,
		}
		body = &ast.BlockStmt{NodeBase: base, List: append([]ast.Stmt{valueAssign}, s.Body.List...)}
	}
	// A constant bound keeps the constant expression so loop unrolling still
	// recognises it. A runtime bound is snapshotted once, before the loop, so
	// mutating it in the body cannot change the iteration count.
	if v, ok := sema.Eval(bound, l.constEnv()); ok && !math.IsNaN(v) {
		bound = &ast.NumberLit{NodeBase: base, Value: v}
	} else {
		boundVal := l.lowerExpr(bound)
		snap := l.b.NewReg("rangebound")
		l.b.Emit(&ir.Assign{Dst: snap, Src: boundVal})
		boundName := l.freshTemp()
		l.bind(boundName, snap)
		bound = &ast.Ident{NodeBase: base, Name: boundName}
	}
	l.lowerFor(&ast.ForStmt{
		NodeBase: base,
		Init: &ast.AssignStmt{
			NodeBase: base,
			Lhs:      s.Key,
			Op:       token.Define,
			Rhs:      &ast.NumberLit{NodeBase: base, Value: 0},
		},
		Cond: &ast.BinaryExpr{NodeBase: base, Op: token.Lt, X: s.Key, Y: bound},
		Post: &ast.IncDecStmt{NodeBase: base, X: s.Key, Op: token.PlusPlus},
		Body: body,
	})
}

func (l *lowerer) lowerSwitch(s *ast.SwitchStmt) {
	label := l.pendingLoopLabel
	l.pendingLoopLabel = ""
	if s.Init != nil {
		l.pushScope()
		defer l.popScope()
		l.lowerStmt(s.Init)
	}
	if ts, ok := l.info.TableSwitches[s]; ok {
		l.lowerTableSwitch(s, ts, label)
		return
	}
	if l.opts.JumpTable && l.lowerJumpTable(s, label) {
		return
	}
	endB := l.newBlock()
	l.loops = append(l.loops, loopCtx{breakB: endB, label: label})
	defer func() { l.loops = l.loops[:len(l.loops)-1] }()

	var tag ir.Value
	if s.Tag != nil {
		tag = l.lowerExpr(s.Tag)
	}

	bodyBlocks := make([]*ir.Block, len(s.Cases))
	for i := range s.Cases {
		bodyBlocks[i] = l.newBlock()
	}

	defaultIdx := -1
	for i, c := range s.Cases {
		if c.Default {
			defaultIdx = i
		}
	}

	// Tick-cost dispatch (docs/fast-statemachine.md P3): for switches whose
	// cases are distinct compile-time constants, either a balanced compare
	// tree (worst path ~log2 n + 1 recheck) or a chain ordered by descending
	// body cost (minimax: worst = max_k k tests + body_k). Bodies are lowered
	// first here so their instruction counts can drive the choice; the
	// original chain below is untouched for every other shape.
	if s.Tag != nil && l.opts.TickDispatch {
		if vals, ok := l.constCaseValues(s); ok {
			// Bodies are lowered first so their measured costs can order the
			// dispatch; remember the block the switch statement sits in and
			// return to it for the chain/tree, or the dispatch would attach to
			// the last lowered body block and strand the entry.
			cur := l.b.Cur()
			costs := l.lowerSwitchBodies(s, bodyBlocks, endB)
			ints := true
			for _, e := range vals {
				if e.v != math.Trunc(e.v) {
					ints = false
				}
			}
			l.b.SetBlock(cur)
			if l.opts.DispatchTree && ints && len(vals) >= treeDispatchMin {
				l.b.Fn().DispatchTreed++
				l.lowerSwitchTree(cur, tag, vals, bodyBlocks, defaultIdx, endB)
				l.b.SetBlock(endB)
				return
			}
			l.lowerSwitchSortedChain(tag, s, bodyBlocks, costs, defaultIdx, endB)
			l.b.SetBlock(endB)
			return
		}
	}

	for i, c := range s.Cases {
		if c.Default {
			continue
		}
		for _, ce := range c.Exprs {
			l.ensure()
			next := l.newBlock()
			if s.Tag != nil {
				if re, ok := ce.(*ast.RangeExpr); ok {
					lo := l.lowerExpr(re.Lo)
					hi := l.lowerExpr(re.Hi)
					// Both branch tests are false for NaN, so NaN falls through to
					// the next case/default rather than matching the range.
					mid := l.newBlock()
					l.b.SetTerm(&ir.Br{Cond: ir.Lt, A: tag, B: lo, Then: next, Else: mid})
					l.b.SetBlock(mid)
					l.b.SetTerm(&ir.Br{Cond: ir.Le, A: tag, B: hi, Then: bodyBlocks[i], Else: next})
				} else {
					v := l.lowerExpr(ce)
					cmp := l.b.NewReg("swcmp")
					l.b.Emit(&ir.Cmp{Cond: ir.Eq, Dst: cmp, A: tag, B: v})
					l.b.SetTerm(&ir.Br{Cond: ir.NonZero, A: cmp, Then: bodyBlocks[i], Else: next})
				}
			} else {
				if _, ok := ce.(*ast.RangeExpr); ok {
					l.diags.Errorf(ce.Pos(), "range case requires a switch tag")
					l.b.SetBlock(next)
					continue
				}
				v := l.lowerExpr(ce)
				l.b.SetTerm(&ir.Br{Cond: ir.NonZero, A: v, Then: bodyBlocks[i], Else: next})
			}
			l.b.SetBlock(next)
		}
	}

	// Fallthrough after all tests.
	l.ensure()
	if defaultIdx >= 0 {
		l.b.SetTerm(&ir.Jmp{Target: bodyBlocks[defaultIdx]})
	} else {
		l.b.SetTerm(&ir.Jmp{Target: endB})
	}

	for i, c := range s.Cases {
		l.b.SetBlock(bodyBlocks[i])
		l.lowerStmts(c.Body)
		if l.b.Cur().Term == nil {
			l.b.SetTerm(&ir.Jmp{Target: endB})
		}
	}

	l.b.SetBlock(endB)
}

// ---------------------------------------------------------------------------
// Expressions
// ---------------------------------------------------------------------------

// jumpTableMin is the smallest dense switch worth a jump table.
const jumpTableMin = 8

// lowerJumpTable lowers a dense integer switch to a computed jump through a
// table of `j` instructions. It returns false when the switch is not a
// candidate.
func (l *lowerer) lowerJumpTable(s *ast.SwitchStmt, label string) bool {
	if s.Tag == nil {
		return false
	}
	type entry struct {
		val  int
		body []ast.Stmt
	}
	var entries []entry
	for _, c := range s.Cases {
		if c.Default {
			continue
		}
		if len(c.Exprs) != 1 {
			return false
		}
		v, ok := sema.Eval(c.Exprs[0], l.info.Consts)
		if !ok || v != math.Trunc(v) {
			return false
		}
		entries = append(entries, entry{int(v), c.Body})
	}
	if len(entries) < jumpTableMin {
		return false
	}
	lo, hi := entries[0].val, entries[0].val
	for _, e := range entries {
		if e.val < lo {
			lo = e.val
		}
		if e.val > hi {
			hi = e.val
		}
	}
	seen := map[int]bool{}
	for _, e := range entries {
		if seen[e.val] {
			return false // duplicate case with a missing value
		}
		seen[e.val] = true
	}
	if hi-lo+1 != len(entries) {
		return false // must be dense
	}
	// Only simple case bodies: a single assignment or call, with no control
	// flow. More complex bodies create blocks that the jump-table layout does
	// not order safely.
	for _, e := range entries {
		if len(e.body) != 1 {
			return false
		}
		switch b := e.body[0].(type) {
		case *ast.AssignStmt:
		case *ast.ExprStmt:
			if _, isCall := b.X.(*ast.CallExpr); !isCall {
				return false
			}
		default:
			return false
		}
	}

	endB := l.newBlock()
	l.loops = append(l.loops, loopCtx{breakB: endB, label: label})
	defer func() { l.loops = l.loops[:len(l.loops)-1] }()

	tag := l.lowerExpr(s.Tag)
	idx := l.b.NewReg("jidx")
	l.emitBin(ir.Sub, idx, tag, &ir.Const{V: float64(lo)})
	lt := l.b.NewReg("jlt")
	l.b.Emit(&ir.Cmp{Cond: ir.Lt, Dst: lt, A: idx, B: &ir.Const{V: 0}})
	gt := l.b.NewReg("jgt")
	l.b.Emit(&ir.Cmp{Cond: ir.Gt, Dst: gt, A: idx, B: &ir.Const{V: float64(hi - lo)}})
	bad0 := l.b.NewReg("jbad")
	l.emitBin(ir.BitOr, bad0, lt, gt)
	tr := l.b.NewReg("jtrunc")
	l.b.Emit(&ir.Builtin{Name: "trunc", Dst: tr, Args: []ir.Value{tag}})
	nonInt := l.b.NewReg("jfrac")
	l.b.Emit(&ir.Cmp{Cond: ir.Ne, Dst: nonInt, A: tag, B: tr})
	bad := l.b.NewReg("jbad2")
	l.emitBin(ir.BitOr, bad, bad0, nonInt)
	defaultB := l.newBlock()
	tableB := l.newBlock()
	l.b.SetTerm(&ir.Br{Cond: ir.NonZero, A: bad, Then: defaultB, Else: tableB})

	l.b.SetBlock(defaultB)
	for _, c := range s.Cases {
		if c.Default {
			l.lowerStmts(c.Body)
			break
		}
	}
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: endB})
	}

	l.b.SetBlock(tableB)
	caseBlocks := make([]*ir.Block, hi-lo+1)
	for i := range caseBlocks {
		caseBlocks[i] = l.newBlock()
	}
	l.b.SetTerm(&ir.JmpDyn{Target: idx, Table: caseBlocks})

	for _, e := range entries {
		l.b.SetBlock(caseBlocks[e.val-lo])
		l.lowerStmts(e.body)
		if l.b.Cur().Term == nil {
			l.b.SetTerm(&ir.Jmp{Target: endB})
		}
	}
	l.b.SetBlock(endB)
	return true
}

// lowerTableSwitch lowers a `switch tag table` into a bounds check plus one
// table read per assignment target.
func (l *lowerer) lowerTableSwitch(s *ast.SwitchStmt, ts *sema.TableSwitch, label string) {
	endB := l.newBlock()
	l.loops = append(l.loops, loopCtx{breakB: endB, label: label})
	defer func() { l.loops = l.loops[:len(l.loops)-1] }()

	inB := l.newBlock()
	outB := l.newBlock()

	tag := l.lowerExpr(s.Tag)
	lt := l.b.NewReg("swlt")
	l.b.Emit(&ir.Cmp{Cond: ir.Lt, Dst: lt, A: tag, B: &ir.Const{V: float64(ts.Low)}})
	gt := l.b.NewReg("swgt")
	l.b.Emit(&ir.Cmp{Cond: ir.Gt, Dst: gt, A: tag, B: &ir.Const{V: float64(ts.High)}})
	bad0 := l.b.NewReg("swbad")
	l.emitBin(ir.BitOr, bad0, lt, gt)
	// Fractional tags are not table indices, and NaN must not pass the bounds
	// tests (`NaN < x` and `NaN > x` are both false). `tag != trunc(tag)` is
	// true for both fractional and NaN tags.
	tr := l.b.NewReg("swtrunc")
	l.b.Emit(&ir.Builtin{Name: "trunc", Dst: tr, Args: []ir.Value{tag}})
	nonInt := l.b.NewReg("swfrac")
	l.b.Emit(&ir.Cmp{Cond: ir.Ne, Dst: nonInt, A: tag, B: tr})
	bad := l.b.NewReg("swbad2")
	l.emitBin(ir.BitOr, bad, bad0, nonInt)
	l.b.SetTerm(&ir.Br{Cond: ir.NonZero, A: bad, Then: outB, Else: inB})

	// Out of range: run the default body (if any), then skip.
	l.b.SetBlock(outB)
	for _, c := range s.Cases {
		if c.Default {
			l.lowerStmts(c.Body)
			break
		}
	}
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: endB})
	}

	// In range: read each generated table.
	l.b.SetBlock(inB)
	idx := l.b.NewReg("swidx")
	l.emitBin(ir.Sub, idx, tag, &ir.Const{V: float64(ts.Low)})
	for _, tt := range ts.Targets {
		addr := l.b.NewReg("swaddr")
		l.emitBin(ir.Add, addr, &ir.Const{V: float64(tt.Table.Base)}, idx)
		l.storeTo(tt.Assign.Lhs, l.emitDataRead(addr))
	}
	l.b.SetTerm(&ir.Jmp{Target: endB})

	l.b.SetBlock(endB)
}

// lowerExpr lowers an expression into an IR value.
func (l *lowerer) lowerExpr(e ast.Expr) ir.Value {
	switch e := e.(type) {
	case *ast.NumberLit:
		return &ir.Const{V: e.Value}
	case *ast.BoolLit:
		if e.Value {
			return &ir.Const{V: 1}
		}
		return &ir.Const{V: 0}
	case *ast.SpecialLit:
		return &ir.Const{Special: e.Name}
	case *ast.ParenExpr:
		return l.lowerExpr(e.X)
	case *ast.Ident:
		if v, ok := l.lookup(e.Name); ok {
			return v
		}
		// A top-level constant that evaluated to NaN is kept as its original
		// expression so it lowers to runtime math rather than a bare `nan`.
		if expr, ok := l.info.ConstExprs[e.Name]; ok {
			if l.constExprStack == nil {
				l.constExprStack = map[string]bool{}
			}
			if !l.constExprStack[e.Name] {
				l.constExprStack[e.Name] = true
				l.suppressNaN++
				v := l.lowerExpr(expr)
				l.suppressNaN--
				delete(l.constExprStack, e.Name)
				return v
			}
		}
		// Bare game enum constants such as the sorter CONDOP names
		// (Equals / Greater / Less / NotEquals). User names shadow them.
		if v, ok := builtin.EnumConstants[e.Name]; ok {
			return &ir.Const{V: v}
		}
		// Game numeric constants (pi / deg2rad / ...) are emitted verbatim so
		// the game resolves their exact value.
		if _, ok := builtin.RawConstants[e.Name]; ok {
			return &ir.Const{Raw: e.Name}
		}
		if isSpecialReg(e.Name) {
			r := l.b.NewReg(e.Name)
			l.b.Emit(&ir.LoadSpecial{Dst: r, Name: e.Name})
			return r
		}
		// A label used as a value: IC10 lets a branch operand name a label,
		// which the assembler resolves to its line number.
		if l.labelNames[e.Name] {
			return &ir.Const{Raw: ir.LabelRef(l.labelBlock(e.Name).ID)}
		}
		l.diags.Errorf(e.Pos(), "undefined variable %q", e.Name)
		return &ir.Const{V: 0}
	case *ast.UnaryExpr:
		return l.lowerUnary(e)
	case *ast.BinaryExpr:
		return l.lowerBinary(e)
	case *ast.TernaryExpr:
		return l.lowerTernary(e)
	case *ast.CallExpr:
		return l.lowerCallExpr(e, true)
	case *ast.SelectorExpr:
		return l.lowerDeviceRead(e)
	case *ast.IndexExpr:
		if t, ok := l.dataTable(e.X); ok {
			if l.opts.FoldData {
				if i, ok := sema.Eval(e.Index, l.constEnv()); ok && i == math.Trunc(i) &&
					i >= 0 && i < float64(len(t.Values)) {
					if v, ok := dataConst(t.Values[int(i)], l.opts.MaxLineLen); ok {
						return v
					}
				}
			}
			idx := l.lowerExpr(e.Index)
			addr := l.b.NewReg("dataaddr")
			l.emitBin(ir.Add, addr, &ir.Const{V: float64(t.Base)}, idx)
			return l.emitDataRead(addr)
		}
		if dev, conn, ch, ok := l.channelOf(e); ok {
			if !l.checkChannelRange(e, conn, ch) {
				return &ir.Const{V: 0}
			}
			r := l.b.NewReg("channel")
			l.b.Emit(&ir.Load{Dst: r, Dev: channelDev(dev, conn), Logic: "Channel" + itoa(ch)})
			return r
		}
		if dev, addr, ok := l.stackOf(e); ok {
			r := l.b.NewReg("stack")
			dv := l.deviceOperand(dev)
			av := l.lowerExpr(addr)
			if d, ok := dv.(*ir.Device); ok && d.Name == "db" {
				l.noteUserStack(e.Pos(), av)
			}
			l.b.Emit(&ir.Builtin{Name: "get", Dst: r, Args: []ir.Value{dv, av}})
			return r
		}
		if bus, slot, dev, ch, ok := l.busSlotAccess(e); ok {
			if dev == "" {
				return &ir.Const{V: 0}
			}
			r := l.b.NewReg(slot)
			l.b.Emit(&ir.Load{Dst: r, Dev: dev, Logic: "Channel" + itoa(float64(ch))})
			if l.opts.RecordBus != nil {
				l.opts.RecordBus(bus, slot, dev, false)
			}
			return r
		}
		l.diags.Errorf(e.Pos(), "index expression is not a value")
		return &ir.Const{V: 0}
	case *ast.DeviceLit:
		l.diags.Errorf(e.Pos(), "device %q cannot be used as a value", e.Name)
		return &ir.Const{V: 0}
	default:
		l.diags.Errorf(e.Pos(), "unsupported expression")
		return &ir.Const{V: 0}
	}
}

// lowerCond lowers a condition into a branch condition, fusing comparisons so
// that a separate comparison instruction is not materialised.
// branchCond emits a branch for a condition, recognising the device load/store
// validity builtins (isLoadValid / isStoreValid).
func (l *lowerer) branchCond(e ast.Expr, thenB, elseB *ir.Block) {
	neg := false
	inner := e
	if un, ok := e.(*ast.UnaryExpr); ok && un.Op == token.Not {
		neg = true
		inner = un.X
	}
	if call, ok := inner.(*ast.CallExpr); ok {
		if id, ok := call.Fun.(*ast.Ident); ok {
			switch id.Name {
			case "isLoadValid", "isStoreValid":
				dev, devPtr, logic, ok := l.validArgs(call)
				if !ok {
					return
				}
				valid, invalid := thenB, elseB
				if neg {
					valid, invalid = elseB, thenB
				}
				l.b.SetTerm(&ir.BrValid{
					Dev:     dev,
					DevPtr:  devPtr,
					Logic:   logic,
					Store:   id.Name == "isStoreValid",
					Valid:   valid,
					Invalid: invalid,
				})
				return
			case "isSet", "isUnset":
				// if isSet(d) { } -> bdse/bdns d (no separate sdse line).
				if len(call.Args) != 1 {
					break
				}
				set := id.Name == "isSet"
				if neg {
					set = !set
				}
				if dev, ok := l.deviceName(call.Args[0]); ok {
					l.b.SetTerm(&ir.BrSet{Dev: dev, Set: set, Then: thenB, Else: elseB})
					return
				}
				// A runtime device operand (a register holding a ReferenceId, or
				// an id) is valid too: `bdse r?` / `bdns r?`.
				l.b.SetTerm(&ir.BrSet{DevPtr: l.lowerExpr(call.Args[0]), Set: set, Then: thenB, Else: elseB})
				return
			case "approx", "notApprox":
				if len(call.Args) == 3 {
					l.b.SetTerm(&ir.BrApprox{
						A:      l.lowerExpr(call.Args[0]),
						B:      l.lowerExpr(call.Args[1]),
						Tol:    l.lowerExpr(call.Args[2]),
						Negate: neg != (id.Name == "notApprox"),
						Then:   thenB,
						Else:   elseB,
					})
					return
				}
			case "approxZero", "notApproxZero":
				if len(call.Args) == 2 {
					l.b.SetTerm(&ir.BrApproxZero{
						A:      l.lowerExpr(call.Args[0]),
						Tol:    l.lowerExpr(call.Args[1]),
						Negate: neg != (id.Name == "notApproxZero"),
						Then:   thenB,
						Else:   elseB,
					})
					return
				}
			case "isNaN", "isNotNaN":
				if len(call.Args) != 1 {
					break
				}
				nan := id.Name == "isNaN"
				if neg {
					nan = !nan
				}
				a := l.lowerExpr(call.Args[0])
				// IC10 has only `bnan`, so pick the target instead of negating.
				if nan {
					l.b.SetTerm(&ir.Br{Cond: ir.NaN, A: a, Then: thenB, Else: elseB})
				} else {
					l.b.SetTerm(&ir.Br{Cond: ir.NaN, A: a, Then: elseB, Else: thenB})
				}
				return
			}
		}
	}
	cond, a, b := l.lowerCond(e)
	l.b.SetTerm(&ir.Br{Cond: cond, A: a, B: b, Then: thenB, Else: elseB})
}

// validArgs parses (device, "logicType") for the validity builtins. The device
// may be a compile-time port (returned in dev) or a runtime operand such as a
// register holding a ReferenceId (returned in devPtr); IC10's bdnvl/bdnvs take
// a `device(d?|r?|id)`.
func (l *lowerer) validArgs(call *ast.CallExpr) (dev string, devPtr ir.Value, logic string, ok bool) {
	if len(call.Args) != 2 {
		l.diags.Errorf(call.Pos(), "expected a device and a logic type")
		return "", nil, "", false
	}
	s, isStr := call.Args[1].(*ast.StringLit)
	if !isStr {
		l.diags.Errorf(call.Args[1].Pos(), "expected a logic type string as the second argument")
		return "", nil, "", false
	}
	if d, isDev := l.deviceName(call.Args[0]); isDev {
		dev = d
	} else {
		devPtr = l.lowerExpr(call.Args[0])
	}
	return dev, devPtr, s.Value, true
}

func (l *lowerer) lowerCond(e ast.Expr) (ir.Cond, ir.Value, ir.Value) {
	if bin, ok := e.(*ast.BinaryExpr); ok {
		if c, ok := condOf(bin.Op); ok {
			a := l.lowerExpr(bin.X)
			b := l.lowerExpr(bin.Y)
			return c, a, b
		}
	}
	v := l.lowerExpr(e)
	return ir.NonZero, v, nil
}

func (l *lowerer) lowerUnary(e *ast.UnaryExpr) ir.Value {
	x := l.lowerExpr(e.X)
	if c, ok := x.(*ir.Const); ok {
		if f, ok := foldUnary(e.Op, c); ok {
			return f
		}
	}
	r := l.b.NewReg("un")
	switch e.Op {
	case token.Minus:
		l.b.Emit(&ir.Un{Op: ir.Neg, Dst: r, A: x})
	case token.Tilde:
		l.b.Emit(&ir.Un{Op: ir.BitNot, Dst: r, A: x})
	case token.Not:
		l.b.Emit(&ir.Cmp{Cond: ir.Zero, Dst: r, A: x})
	case token.Plus:
		return x
	}
	return r
}

func (l *lowerer) lowerBinary(e *ast.BinaryExpr) ir.Value {
	switch e.Op {
	case token.And:
		return l.lowerShortCircuit(e, true)
	case token.Or:
		return l.lowerShortCircuit(e, false)
	}

	a := l.lowerExpr(e.X)
	b := l.lowerExpr(e.Y)

	if ca, ok := a.(*ir.Const); ok {
		if cb, ok := b.(*ir.Const); ok {
			if l.suppressNaN == 0 {
				if msg := constBinWarn(e.Op, ca, cb); msg != "" {
					l.diags.Warnf(e.Pos(), "%s", msg)
				}
			}
			if cond, ok := condOf(e.Op); ok {
				if f, ok := foldCmp(cond, ca, cb); ok {
					return f
				}
			}
			if op, ok := binOpOf(e.Op); ok {
				if f, ok := foldBin(op, ca, cb); ok {
					return f
				}
			}
		}
	}

	r := l.b.NewReg("bin")
	if cond, ok := condOf(e.Op); ok {
		l.b.Emit(&ir.Cmp{Cond: cond, Dst: r, A: a, B: b})
		return r
	}
	op, ok := binOpOf(e.Op)
	if !ok {
		l.diags.Errorf(e.Pos(), "unsupported operator %s", e.Op)
		return &ir.Const{V: 0}
	}
	l.emitBin(op, r, a, b)
	return r
}

func (l *lowerer) emitBin(op ir.BinOp, dst *ir.Reg, a, b ir.Value) {
	if ca, ok := a.(*ir.Const); ok {
		if cb, ok := b.(*ir.Const); ok {
			if f, ok := foldBin(op, ca, cb); ok {
				l.b.Emit(&ir.Assign{Dst: dst, Src: f})
				return
			}
		}
	}
	l.b.Emit(&ir.Bin{Op: op, Dst: dst, A: a, B: b})
}

// stringExpr folds a compile-time string literal concatenation.
func stringExpr(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.StringLit:
		return x.Value, true
	case *ast.ParenExpr:
		return stringExpr(x.X)
	case *ast.BinaryExpr:
		if x.Op == token.Plus {
			a, ok1 := stringExpr(x.X)
			b, ok2 := stringExpr(x.Y)
			if ok1 && ok2 {
				return a + b, true
			}
		}
	}
	return "", false
}

func (l *lowerer) lowerShortCircuit(e *ast.BinaryExpr, isAnd bool) ir.Value {
	// IC10's min/max implement logical AND/OR only for 0/1 operands. Normalise
	// arbitrary numeric truthiness to 0/1 first; comparisons and other boolean
	// constructs are already normalised, so the common case gains no line.
	boolVal := func(x ast.Expr) ir.Value {
		v := l.lowerExpr(x)
		if l.boolValued(x) {
			return v
		}
		return l.asBool(v)
	}
	if l.isPure(e.X) && l.isPure(e.Y) {
		a := boolVal(e.X)
		b := boolVal(e.Y)
		op := ir.Min
		if !isAnd {
			op = ir.Max
		}
		r := l.b.NewReg("logic")
		l.emitBin(op, r, a, b)
		return r
	}

	a := boolVal(e.X)
	res := l.b.NewReg("logic")
	endB := l.newBlock()
	contB := l.newBlock()
	if isAnd {
		l.b.Emit(&ir.Assign{Dst: res, Src: &ir.Const{V: 0}})
		l.b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: contB, Else: endB})
	} else {
		l.b.Emit(&ir.Assign{Dst: res, Src: a})
		l.b.SetTerm(&ir.Br{Cond: ir.Zero, A: a, Then: contB, Else: endB})
	}
	l.b.SetBlock(contB)
	b := boolVal(e.Y)
	l.b.Emit(&ir.Assign{Dst: res, Src: b})
	l.b.SetTerm(&ir.Jmp{Target: endB})
	l.b.SetBlock(endB)
	return res
}

// boolValued reports whether an expression already evaluates to 0 or 1. The
// short-circuit lowering relies on this to avoid extra normalisation lines for
// the usual comparison/boolean expressions.
func (l *lowerer) boolValued(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.BoolLit:
		return true
	case *ast.ParenExpr:
		return l.boolValued(x.X)
	case *ast.UnaryExpr:
		return x.Op == token.Not
	case *ast.BinaryExpr:
		switch x.Op {
		case token.Eq, token.Ne, token.Lt, token.Le, token.Gt, token.Ge, token.And, token.Or:
			return true
		}
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok {
			switch id.Name {
			case "isSet", "isUnset", "isNaN", "isNotNaN",
				"approx", "approxZero", "notApprox", "notApproxZero",
				"isLoadValid", "isStoreValid":
				return true
			}
		}
	}
	return false
}

// asBool converts a value to IC10's 0/1 truth value. Numeric constants fold.
func (l *lowerer) asBool(v ir.Value) ir.Value {
	if c, ok := v.(*ir.Const); ok && c.Special == "" && c.Raw == "" {
		if c.V != 0 {
			return &ir.Const{V: 1}
		}
		return &ir.Const{V: 0}
	}
	r := l.b.NewReg("bool")
	l.b.Emit(&ir.Cmp{Cond: ir.Ne, Dst: r, A: v, B: &ir.Const{V: 0}})
	return r
}

func (l *lowerer) lowerTernary(e *ast.TernaryExpr) ir.Value {
	cond, a, b := l.lowerCond(e.Cond)
	res := l.b.NewReg("tern")
	thenB := l.newBlock()
	elseB := l.newBlock()
	endB := l.newBlock()
	l.b.SetTerm(&ir.Br{Cond: cond, A: a, B: b, Then: thenB, Else: elseB})

	l.b.SetBlock(thenB)
	l.b.Emit(&ir.Assign{Dst: res, Src: l.lowerExpr(e.Then)})
	l.b.SetTerm(&ir.Jmp{Target: endB})

	l.b.SetBlock(elseB)
	l.b.Emit(&ir.Assign{Dst: res, Src: l.lowerExpr(e.Else)})
	l.b.SetTerm(&ir.Jmp{Target: endB})

	l.b.SetBlock(endB)
	return res
}

func (l *lowerer) lowerDeviceRead(e *ast.SelectorExpr) ir.Value {
	// Bus slot: `Bus.slot` is a named network channel.
	if id, ok := e.X.(*ast.Ident); ok {
		if bi, isBus := l.busLookup(id.Name); isBus {
			ch, isSlot := bi.Slots[e.Sel.Name]
			if !isSlot {
				l.diags.Errorf(e.Sel.Pos(), "bus %q has no slot %q", id.Name, e.Sel.Name)
				return &ir.Const{V: 0}
			}
			dev, ok := l.busDefault(id.Name)
			if !ok {
				l.diags.Errorf(e.Sel.Pos(), "bus %q has no default access point in this chip; add `use %s on dev:conn` or write %s.%s[dev][conn]", id.Name, id.Name, id.Name, e.Sel.Name)
				return &ir.Const{V: 0}
			}
			r := l.b.NewReg(e.Sel.Name)
			l.b.Emit(&ir.Load{Dst: r, Dev: dev, Logic: "Channel" + itoa(float64(ch))})
			if l.opts.RecordBus != nil {
				l.opts.RecordBus(id.Name, e.Sel.Name, dev, false)
			}
			return r
		}
	}
	if dev, ok := l.deviceName(e.X); ok {
		l.checkLogic(e.Sel.Pos(), e.Sel.Name)
		r := l.b.NewReg(e.Sel.Name)
		l.b.Emit(&ir.Load{Dst: r, Dev: dev, Logic: e.Sel.Name})
		return r
	}
	if dev, idx, ok := l.slotOf(e.X); ok {
		l.checkSlot(e.Sel.Pos(), e.Sel.Name)
		r := l.b.NewReg(e.Sel.Name)
		l.b.Emit(&ir.LoadSlot{Dst: r, Dev: dev, Index: l.lowerExpr(idx), Logic: e.Sel.Name})
		return r
	}
	// Runtime-selected device: `x.Prop` where x holds a port index. Lowered to
	// IC10's register-selected device operand (drN), the same mechanism as
	// readDev/writeDev; this is what lets a device-parameter helper work when
	// its argument is not a compile-time port.
	if ptr, idx, ok := l.dynamicSlotOf(e.X); ok {
		l.checkSlot(e.Sel.Pos(), e.Sel.Name)
		r := l.b.NewReg(e.Sel.Name)
		l.b.Emit(&ir.LoadSlot{Dst: r, DevPtr: ptr, Index: l.lowerExpr(idx), Logic: e.Sel.Name})
		return r
	}
	if ptr, ok := l.dynamicDevice(e.X); ok {
		l.checkLogic(e.Sel.Pos(), e.Sel.Name)
		r := l.b.NewReg(e.Sel.Name)
		l.b.Emit(&ir.LoadDyn{Dst: r, DevPtr: ptr, Logic: &ir.Const{Raw: e.Sel.Name}})
		return r
	}
	// Game enum constants such as SorterInstruction.FilterPrefabHashEquals.
	if id, ok := e.X.(*ast.Ident); ok {
		if v, ok := builtin.EnumConstants[id.Name+"."+e.Sel.Name]; ok {
			return &ir.Const{V: v}
		}
		// LogicType members are emitted verbatim; the game assembler resolves
		// them, so the compiler does not need their numeric values. But a typo
		// like `LogicType.Openn` was also emitted verbatim with no diagnostic
		// (the game rejects it at runtime); validate against the known set and
		// suggest (review L3, §2.1). A genuinely new LogicType not yet in the
		// table still emits verbatim — it only warns.
		if id.Name == "LogicType" {
			l.checkLogic(e.Sel.Pos(), e.Sel.Name)
			return &ir.Const{Raw: "LogicType." + e.Sel.Name}
		}
		// Escape hatch: an unknown `Enum.Member` is emitted verbatim so new
		// game enums work without a compiler update (the game assembler
		// resolves the name). Warn so typos are still visible.
		full := id.Name + "." + e.Sel.Name
		if fix := builtin.ClosestEnumMember(full); fix != "" {
			l.diags.WarnfCode("unknown-enum", e.Sel.Pos(),
				"unknown enum %q; did you mean %q? (emitting verbatim; add it to builtin.EnumConstants for a numeric value)", full, fix)
			return &ir.Const{Raw: full}
		}
		l.diags.WarnfCode("unknown-enum", e.Sel.Pos(),
			"unknown enum %q; emitting verbatim (add it to builtin.EnumConstants for a numeric value)", full)
		return &ir.Const{Raw: full}
	}
	l.diags.Errorf(e.Pos(), "unsupported device access")
	return &ir.Const{V: 0}
}

// checkLogic warns about a logic type that is not in the built-in table.
func (l *lowerer) checkLogic(pos source.Pos, name string) {
	if l.noCheck || builtin.LogicTypes[name] {
		return
	}
	if fix := builtin.ClosestLogicType(name); fix != "" {
		l.diags.WarnfCode("unknown-logic-type", pos, "unknown logic type %q; did you mean %q?", name, fix)
		return
	}
	l.diags.WarnfCode("unknown-logic-type", pos, "unknown logic type %q", name)
}

// checkSlot warns about a slot type that is not in the built-in table.
func (l *lowerer) checkSlot(pos source.Pos, name string) {
	if l.noCheck || builtin.SlotTypes[name] {
		return
	}
	if fix := builtin.ClosestSlotType(name); fix != "" {
		l.diags.WarnfCode("unknown-slot-type", pos, "unknown slot type %q; did you mean %q?", name, fix)
		return
	}
	l.diags.WarnfCode("unknown-slot-type", pos, "unknown slot type %q", name)
}

// ---------------------------------------------------------------------------
// Calls and inlining
// ---------------------------------------------------------------------------

func (l *lowerer) lowerCallExpr(e ast.Expr, needResult bool) ir.Value {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		if needResult {
			return l.lowerExpr(e)
		}
		l.lowerExpr(e)
		return &ir.Const{V: 0}
	}
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if base, ok := sel.X.(*ast.Ident); ok {
			switch base.Name {
			case "batch":
				return l.lowerBatchCall(call, sel.Sel.Name, needResult)
			case "sorter":
				return l.lowerSorterCall(call, sel.Sel.Name)
			case "printer":
				return l.lowerPrinterCall(call, sel.Sel.Name)
			}
		}
		l.diags.Errorf(call.Pos(), "unsupported call target")
		return &ir.Const{V: 0}
	}

	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		l.diags.Errorf(call.Pos(), "unsupported call target")
		return &ir.Const{V: 0}
	}

	// hash("...") is a compile-time constant.
	if id.Name == "hash" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "hash expects one string argument")
			return &ir.Const{V: 0}
		}
		s, ok := stringExpr(call.Args[0])
		if !ok {
			l.diags.Errorf(call.Args[0].Pos(), "hash expects a string literal")
			return &ir.Const{V: 0}
		}
		return &ir.Const{V: float64(int32(builtin.Hash(s)))}
	}

	// reserveRegs(lo, hi) marks physical registers the program will access
	// indirectly (IC10 rrN via ireg/setIreg). The allocator keeps them free,
	// which makes indirect access safe.
	if id.Name == "reserveRegs" {
		if len(call.Args) != 2 {
			l.diags.Errorf(call.Pos(), "reserveRegs expects lo and hi")
			return &ir.Const{V: 0}
		}
		lo, ok1 := sema.Eval(call.Args[0], l.constEnv())
		hi, ok2 := sema.Eval(call.Args[1], l.constEnv())
		if !ok1 || !ok2 {
			l.diags.Errorf(call.Pos(), "reserveRegs expects constant bounds")
			return &ir.Const{V: 0}
		}
		fn := l.b.Fn()
		for i := int(lo); i <= int(hi); i++ {
			if i >= 0 && i < len(fn.ReservedRegs) {
				fn.ReservedRegs[i] = true
			}
		}
		return &ir.Const{V: 0}
	}

	// str("...") produces a display string hash.
	if id.Name == "str" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "str expects one string argument")
			return &ir.Const{V: 0}
		}
		s, ok := stringExpr(call.Args[0])
		if !ok {
			l.diags.Errorf(call.Args[0].Pos(), "str expects a string literal")
			return &ir.Const{V: 0}
		}
		return &ir.Const{Raw: "STR(" + strconv.Quote(s) + ")"}
	}

	// raw("...") emits its argument verbatim as an IC10 operand. It is the
	// escape hatch for game constants the compiler does not know (e.g. a bare
	// enum member or a new assembler keyword).
	if id.Name == "raw" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "raw expects one string argument")
			return &ir.Const{V: 0}
		}
		s, ok := stringExpr(call.Args[0])
		if !ok {
			l.diags.Errorf(call.Args[0].Pos(), "raw expects a string literal")
			return &ir.Const{V: 0}
		}
		return &ir.Const{Raw: s}
	}

	// isLoadValid / isStoreValid are condition-only builtins.
	if id.Name == "isLoadValid" || id.Name == "isStoreValid" {
		l.diags.Errorf(call.Pos(), "%s can only be used in an if/for condition", id.Name)
		return &ir.Const{V: 0}
	}

	// read(dev, lt) / write(dev, lt, v) use a runtime logic type (IC10 "l r? d? rN").
	if id.Name == "read" {
		if len(call.Args) != 2 {
			l.diags.Errorf(call.Pos(), "read expects a device and a logic type")
			return &ir.Const{V: 0}
		}
		dev, ok := l.deviceName(call.Args[0])
		if !ok {
			l.diags.Errorf(call.Args[0].Pos(), "read expects a device as its first argument")
			return &ir.Const{V: 0}
		}
		logic := l.deviceLogic(call.Args[1])
		r := l.b.NewReg("read")
		l.b.Emit(&ir.LoadDyn{Dst: r, Dev: dev, Logic: logic})
		return r
	}
	if id.Name == "write" {
		if len(call.Args) != 3 {
			l.diags.Errorf(call.Pos(), "write expects a device, a logic type and a value")
			return &ir.Const{V: 0}
		}
		dev, ok := l.deviceName(call.Args[0])
		if !ok {
			l.diags.Errorf(call.Args[0].Pos(), "write expects a device as its first argument")
			return &ir.Const{V: 0}
		}
		logic := l.deviceLogic(call.Args[1])
		src := l.lowerExpr(call.Args[2])
		l.b.Emit(&ir.StoreDyn{Dev: dev, Logic: logic, Src: src})
		return &ir.Const{V: 0}
	}

	// readById(id, lt) / writeById(id, lt, v) address a device by its
	// ReferenceId (IC10 "ld r? id rN" / "sd id rN r?").
	if id.Name == "readById" {
		if len(call.Args) != 2 {
			l.diags.Errorf(call.Pos(), "readById expects a device id and a logic type")
			return &ir.Const{V: 0}
		}
		devID := l.lowerExpr(call.Args[0])
		logic := l.deviceLogic(call.Args[1])
		r := l.b.NewReg("read")
		l.b.Emit(&ir.LoadDyn{Dst: r, DevID: devID, Logic: logic})
		return r
	}
	if id.Name == "writeById" {
		if len(call.Args) != 3 {
			l.diags.Errorf(call.Pos(), "writeById expects a device id, a logic type and a value")
			return &ir.Const{V: 0}
		}
		devID := l.lowerExpr(call.Args[0])
		logic := l.deviceLogic(call.Args[1])
		src := l.lowerExpr(call.Args[2])
		l.b.Emit(&ir.StoreDyn{DevID: devID, Logic: logic, Src: src})
		return &ir.Const{V: 0}
	}

	// readDev(reg, lt) / writeDev(reg, lt, v) select the device port from a
	// register at runtime (IC10 "l r? drN rM" / "s drN rM r?").
	if id.Name == "readDev" {
		if len(call.Args) != 2 {
			l.diags.Errorf(call.Pos(), "readDev expects a register and a logic type")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		logic := l.deviceLogic(call.Args[1])
		r := l.b.NewReg("read")
		l.b.Emit(&ir.LoadDyn{Dst: r, DevPtr: ptr, Logic: logic})
		return r
	}
	if id.Name == "writeDev" {
		if len(call.Args) != 3 {
			l.diags.Errorf(call.Pos(), "writeDev expects a register, a logic type and a value")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		logic := l.deviceLogic(call.Args[1])
		src := l.lowerExpr(call.Args[2])
		l.b.Emit(&ir.StoreDyn{DevPtr: ptr, Logic: logic, Src: src})
		return &ir.Const{V: 0}
	}

	// readReagent(reg, mode, key) reads a reagent from a device port chosen at
	// runtime (IC10 "lr r? drN mode key"). With a dN/db device it falls through
	// to the ordinary builtin.
	if id.Name == "readReagent" && len(call.Args) == 3 {
		if _, ok := l.deviceName(call.Args[0]); !ok {
			ptr := l.lowerExpr(call.Args[0])
			mode := l.lowerExpr(call.Args[1])
			key := l.lowerExpr(call.Args[2])
			r := l.b.NewReg("readreagent")
			l.b.Emit(&ir.LoadDyn{Dst: r, DevPtr: ptr, Logic: mode, Reagent: key})
			return r
		}
	}

	// readReagentById(reg, mode, key) reads a reagent from a device addressed by
	// a ReferenceId (IC10 "lr r? rN mode key").
	if id.Name == "readReagentById" && len(call.Args) == 3 {
		devID := l.lowerExpr(call.Args[0])
		mode := l.lowerExpr(call.Args[1])
		key := l.lowerExpr(call.Args[2])
		r := l.b.NewReg("readreagent")
		l.b.Emit(&ir.LoadDyn{Dst: r, DevID: devID, Logic: mode, Reagent: key})
		return r
	}

	// readDevSlot(reg, index, slt) / writeDevSlot(reg, index, slt, v) select the
	// device port from a register for slot access (IC10 "ls r? drN i slt" /
	// "ss drN i slt r?").
	if id.Name == "readDevSlot" {
		if len(call.Args) != 3 {
			l.diags.Errorf(call.Pos(), "readDevSlot expects a register, a slot index and a slot type")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		index := l.lowerExpr(call.Args[1])
		logic, ok := l.logicName(call.Args[2])
		if !ok {
			l.diags.Errorf(call.Args[2].Pos(), "expected a slot type name")
			return &ir.Const{V: 0}
		}
		l.checkSlot(call.Args[2].Pos(), logic)
		r := l.b.NewReg("readslot")
		l.b.Emit(&ir.LoadSlot{Dst: r, DevPtr: ptr, Index: index, Logic: logic})
		return r
	}
	if id.Name == "writeDevSlot" {
		if len(call.Args) != 4 {
			l.diags.Errorf(call.Pos(), "writeDevSlot expects a register, a slot index, a slot type and a value")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		index := l.lowerExpr(call.Args[1])
		logic, ok := l.logicName(call.Args[2])
		if !ok {
			l.diags.Errorf(call.Args[2].Pos(), "expected a slot type name")
			return &ir.Const{V: 0}
		}
		l.checkSlot(call.Args[2].Pos(), logic)
		src := l.lowerExpr(call.Args[3])
		l.b.Emit(&ir.StoreSlot{DevPtr: ptr, Index: index, Logic: logic, Src: src})
		return &ir.Const{V: 0}
	}

	// readByIdSlot(id, index, slt) / writeByIdSlot(id, index, slt, v) read or
	// write a device slot by ReferenceId (IC10 "ls r? rN i slt" / "ss rN i slt r?").
	if id.Name == "readByIdSlot" {
		if len(call.Args) != 3 {
			l.diags.Errorf(call.Pos(), "readByIdSlot expects a device id, a slot index and a slot type")
			return &ir.Const{V: 0}
		}
		devID := l.lowerExpr(call.Args[0])
		index := l.lowerExpr(call.Args[1])
		slt, ok := l.logicName(call.Args[2])
		if !ok {
			l.diags.Errorf(call.Args[2].Pos(), "expected a slot type name")
			return &ir.Const{V: 0}
		}
		l.checkSlot(call.Args[2].Pos(), slt)
		r := l.b.NewReg("readslot")
		l.b.Emit(&ir.Builtin{Name: "readByIdSlot", Dst: r,
			Args: []ir.Value{devID, index, &ir.Const{Raw: slt}}})
		return r
	}
	if id.Name == "writeByIdSlot" {
		if len(call.Args) != 4 {
			l.diags.Errorf(call.Pos(), "writeByIdSlot expects a device id, a slot index, a slot type and a value")
			return &ir.Const{V: 0}
		}
		devID := l.lowerExpr(call.Args[0])
		index := l.lowerExpr(call.Args[1])
		slt, ok := l.logicName(call.Args[2])
		if !ok {
			l.diags.Errorf(call.Args[2].Pos(), "expected a slot type name")
			return &ir.Const{V: 0}
		}
		l.checkSlot(call.Args[2].Pos(), slt)
		src := l.lowerExpr(call.Args[3])
		l.b.Emit(&ir.Builtin{Name: "writeByIdSlot",
			Args: []ir.Value{devID, index, &ir.Const{Raw: slt}, src}})
		return &ir.Const{V: 0}
	}

	// jump(expr) performs a computed jump (IC10 "j r0").
	if id.Name == "jumpRel" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "jumpRel expects one argument")
			return &ir.Const{V: 0}
		}
		v := l.lowerExpr(call.Args[0])
		l.b.SetTerm(&ir.JmpDyn{Target: v, Relative: true})
		return &ir.Const{V: 0}
	}
	if id.Name == "jump" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "jump expects one argument")
			return &ir.Const{V: 0}
		}
		// jump(ra) is a subroutine return (IC10 "j ra"). Model it as JmpRA so the
		// CFG/liveness treat it as returning to a call site (keeping the callee's
		// register writes visible to the caller) and the code generator emits
		// `j ra` directly instead of a computed jump through a scratch register.
		if ident, ok := call.Args[0].(*ast.Ident); ok && ident.Name == "ra" {
			l.b.SetTerm(&ir.JmpRA{})
			return &ir.Const{V: 0}
		}
		// A bare label name is a known CFG edge; keep it as a normal jump so the
		// block is not treated as unreachable.
		if ident, ok := call.Args[0].(*ast.Ident); ok && l.labelNames[ident.Name] {
			if _, shadowed := l.lookup(ident.Name); !shadowed {
				l.b.SetTerm(&ir.Jmp{Target: l.useLabel(ident.Name, ident.Pos())})
				return &ir.Const{V: 0}
			}
		}
		v := l.lowerExpr(call.Args[0])
		l.b.SetTerm(&ir.JmpDyn{Target: v})
		return &ir.Const{V: 0}
	}

	// ireg(ptr) / setIreg(ptr, v) access indirect registers (IC10 rrN).
	if id.Name == "ireg" {
		if len(call.Args) != 1 {
			l.diags.Errorf(call.Pos(), "ireg expects one argument")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		// A constant index is a direct physical-register read, so it can be
		// used as an operand without a copy. It must be reserved so the
		// allocator does not place another value there.
		if c, ok := ptr.(*ir.Const); ok && c.Raw == "" && c.Special == "" {
			n := int(c.V)
			if c.V != float64(n) || n < 0 || n >= 16 {
				l.diags.Errorf(call.Pos(), "ireg index must be an integer in [0..15]")
				return &ir.Const{V: 0}
			}
			if !l.b.Fn().ReservedRegs[n] {
				l.diags.Errorf(call.Pos(), "ireg(%d) needs reserveRegs to cover r%d", n, n)
			}
			return &ir.Const{Raw: "r" + strconv.Itoa(n)}
		}
		dst := l.b.NewReg("ireg")
		l.b.Emit(&ir.LoadIndirect{Dst: dst, Ptr: ptr})
		return dst
	}
	if id.Name == "setIreg" {
		if len(call.Args) != 2 {
			l.diags.Errorf(call.Pos(), "setIreg expects two arguments")
			return &ir.Const{V: 0}
		}
		ptr := l.lowerExpr(call.Args[0])
		if c, ok := ptr.(*ir.Const); ok && c.Raw == "" && c.Special == "" {
			n := int(c.V)
			if c.V != float64(n) || n < 0 || n >= 16 {
				l.diags.Errorf(call.Pos(), "setIreg index must be an integer in [0..15]")
				return &ir.Const{V: 0}
			}
			if !l.b.Fn().ReservedRegs[n] {
				l.diags.Errorf(call.Pos(), "setIreg(%d, ...) needs reserveRegs to cover r%d", n, n)
			}
		}
		src := l.lowerExpr(call.Args[1])
		l.b.Emit(&ir.StoreIndirect{Ptr: ptr, Src: src})
		return &ir.Const{V: 0}
	}

	// User-defined functions take precedence over built-ins.
	if fi, ok := l.info.Funcs[id.Name]; ok {
		if l.outline[id.Name] && !l.hasDataArg(call.Args) {
			return l.outlineCall(id, fi, call.Args, needResult)
		}
		return l.inlineCall(id, fi, call.Args, needResult)
	}

	if f, ok := builtin.Funcs[id.Name]; ok {
		if needResult && !f.Result {
			l.diags.Errorf(call.Pos(), "%s does not return a value", id.Name)
			return &ir.Const{V: 0}
		}
		if len(call.Args) != f.Args {
			l.diags.Errorf(call.Pos(), "%s expects %d arguments, got %d", id.Name, f.Args, len(call.Args))
			return &ir.Const{V: 0}
		}
		args := make([]ir.Value, len(call.Args))
		for i, a := range call.Args {
			if i == 0 && builtin.SemOf(id.Name).DeviceArg >= 0 {
				if d, ok := l.deviceName(a); ok {
					args[i] = &ir.Device{Name: d}
					continue
				}
				// The game's device operand is `d?|r?|id`, so a register or a
				// device id is allowed for the builtins that take a full
				// device operand (get/put and the device queries below).
				switch id.Name {
				case "get", "put", "isSet", "isUnset", "rmap", "clr":
					args[i] = l.lowerExpr(a)
					continue
				}
				l.diags.Errorf(a.Pos(), "%s expects a device as its first argument", id.Name)
				return &ir.Const{V: 0}
			}
			args[i] = l.lowerExpr(a)
		}
		// The stable game branch emits "ins" as offset-length-field.
		if id.Name == "ins" && l.opts.StableInsOrder && len(args) == 3 {
			args = []ir.Value{args[1], args[2], args[0]}
		}
		switch id.Name {
		case "poke":
			l.noteUserStack(call.Pos(), args[0])
		case "get", "put":
			if d, ok := args[0].(*ir.Device); ok && d.Name == "db" {
				l.noteUserStack(call.Pos(), args[1])
			}
		}
		var consts []*ir.Const
		allConst := true
		for _, a := range args {
			c, ok := a.(*ir.Const)
			if !ok {
				allConst = false
				break
			}
			consts = append(consts, c)
		}
		if allConst && l.suppressNaN == 0 {
			if msg := constBuiltinWarn(id.Name, consts); msg != "" {
				l.diags.Warnf(call.Pos(), "%s", msg)
			}
		}
		b := &ir.Builtin{Name: id.Name, Args: args}
		if f.Result {
			b.Dst = l.b.NewReg(id.Name)
		}
		l.b.Emit(b)
		if b.Dst != nil {
			return b.Dst
		}
		return &ir.Const{V: 0}
	}

	l.diags.Errorf(call.Pos(), "undefined function %q", id.Name)
	return &ir.Const{V: 0}
}

// packField is one bit-field of a device stack instruction.
type packField struct {
	value ir.Value
	shift float64
}

// packBits builds `base | (value << shift) | ...` as IR. Constant operands are
// folded immediately by emitBin, so the whole expression usually collapses to a
// single number.
func (l *lowerer) packBits(base float64, fields ...packField) ir.Value {
	acc := ir.Value(&ir.Const{V: base})
	for _, f := range fields {
		v := f.value
		if f.shift != 0 {
			sh := l.b.NewReg("pack")
			l.emitBin(ir.Shl, sh, v, &ir.Const{V: f.shift})
			v = sh
		}
		r := l.b.NewReg("pack")
		l.emitBin(ir.BitOr, r, acc, v)
		acc = r
	}
	return acc
}

// packArg lowers an unsigned stack-instruction field and, when it is a
// compile-time constant, checks that it fits in the field's bit width, so e.g.
// a quantity that would overflow into the next field is reported instead of
// silently packed. Negative constants are rejected for unsigned fields.
func (l *lowerer) packArg(e ast.Expr, bits int, what string) ir.Value {
	return l.packField(e, bits, what, false)
}

// packSignedArg is packArg for a signed field (prefab/reagent hashes); negative
// constants are accepted down to the signed minimum and rejected above the
// signed maximum.
func (l *lowerer) packSignedArg(e ast.Expr, bits int, what string) ir.Value {
	return l.packField(e, bits, what, true)
}

func (l *lowerer) packField(e ast.Expr, bits int, what string, signed bool) ir.Value {
	v := l.lowerExpr(e)
	if c, ok := v.(*ir.Const); ok && c.Raw == "" && c.Special == "" {
		ok := fitsBits(c.V, bits, signed)
		kind := "unsigned"
		if signed {
			kind = "signed"
		}
		if !ok {
			l.diags.Errorf(e.Pos(), "%s %v does not fit in %d-bit %s field", what, c.V, bits, kind)
		}
	}
	return v
}

// fitsBits reports whether v is an integer in the range of a `bits`-wide
// signed or unsigned field.
func fitsBits(v float64, bits int, signed bool) bool {
	if v != math.Trunc(v) {
		return false
	}
	if signed {
		lo := -math.Pow(2, float64(bits-1))
		hi := math.Pow(2, float64(bits-1)) - 1
		return v >= lo && v <= hi
	}
	hi := math.Pow(2, float64(bits)) - 1
	return v >= 0 && v <= hi
}

// lowerSorterCall lowers the sorter.* stack-instruction builders.
func (l *lowerer) lowerSorterCall(call *ast.CallExpr, method string) ir.Value {
	want := func(n int) bool {
		if len(call.Args) != n {
			l.diags.Errorf(call.Pos(), "sorter.%s expects %d arguments, got %d", method, n, len(call.Args))
			return false
		}
		return true
	}
	switch method {
	case "filterPrefabHash":
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(1, packField{l.packSignedArg(call.Args[0], 32, "prefab hash"), 8})
	case "filterPrefabHashNotEquals":
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(2, packField{l.packSignedArg(call.Args[0], 32, "prefab hash"), 8})
	case "filterSortingClass":
		if !want(2) {
			return &ir.Const{V: 0}
		}
		return l.packBits(3,
			packField{l.packArg(call.Args[0], 8, "condition operation"), 8},
			packField{l.packArg(call.Args[1], 16, "sorting class"), 16})
	case "filterSlotType":
		if !want(2) {
			return &ir.Const{V: 0}
		}
		return l.packBits(4,
			packField{l.packArg(call.Args[0], 8, "condition operation"), 8},
			packField{l.packArg(call.Args[1], 16, "slot class"), 16})
	case "filterQuantity":
		if !want(2) {
			return &ir.Const{V: 0}
		}
		return l.packBits(5,
			packField{l.packArg(call.Args[0], 8, "condition operation"), 8},
			packField{l.packArg(call.Args[1], 16, "quantity"), 16})
	case "limitNextExecutionByCount":
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(6, packField{l.packArg(call.Args[0], 32, "count"), 8})
	}
	l.diags.Errorf(call.Pos(), "unknown sorter instruction %q", method)
	return &ir.Const{V: 0}
}

// lowerPrinterCall lowers the printer.* stack-instruction builders. The field
// layouts are taken from the in-game Stationpedia (PrinterInstruction). Note
// the placement constraints: StackPointer is only valid at stack address 63,
// MissingRecipeReagent at 54..62, and the rest at 0..53.
func (l *lowerer) lowerPrinterCall(call *ast.CallExpr, method string) ir.Value {
	want := func(n int) bool {
		if len(call.Args) != n {
			l.diags.Errorf(call.Pos(), "printer.%s expects %d arguments, got %d", method, n, len(call.Args))
			return false
		}
		return true
	}
	opOnly := func(op float64, n int) ir.Value {
		if !want(n) {
			return &ir.Const{V: 0}
		}
		return &ir.Const{V: op}
	}
	switch method {
	case "none":
		return opOnly(0, 0)
	case "stackPointer": // address 63: OP | index<<8
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(1, packField{l.packArg(call.Args[0], 16, "index"), 8})
	case "executeRecipe": // addresses 0..53: OP | quantity<<8 | prefabHash<<16
		if !want(2) {
			return &ir.Const{V: 0}
		}
		return l.packBits(2,
			packField{l.packArg(call.Args[0], 8, "quantity"), 8},
			packField{l.packSignedArg(call.Args[1], 32, "prefab hash"), 16})
	case "waitUntilNextValid":
		return opOnly(3, 0)
	case "jumpIfNextInvalid": // addresses 0..53: OP | stackAddress<<8
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(4, packField{l.packArg(call.Args[0], 16, "stack address"), 8})
	case "jumpToAddress": // addresses 0..53: OP | stackAddress<<8
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(5, packField{l.packArg(call.Args[0], 16, "stack address"), 8})
	case "deviceSetLock": // addresses 0..53: OP | lockState<<8
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(6, packField{l.packArg(call.Args[0], 8, "lock state"), 8})
	case "ejectReagent": // addresses 0..53: OP | reagentHash<<8
		if !want(1) {
			return &ir.Const{V: 0}
		}
		return l.packBits(7, packField{l.packSignedArg(call.Args[0], 32, "reagent hash"), 8})
	case "ejectAllReagents":
		return opOnly(8, 0)
	case "missingRecipeReagent": // addresses 54..62: OP | quantityCeil<<8 | reagentHash<<16
		if !want(2) {
			return &ir.Const{V: 0}
		}
		return l.packBits(9,
			packField{l.packArg(call.Args[0], 8, "quantity ceil"), 8},
			packField{l.packArg(call.Args[1], 32, "reagent hash"), 16})
	}
	l.diags.Errorf(call.Pos(), "unknown printer instruction %q", method)
	return &ir.Const{V: 0}
}

// lowerBatchCall handles the batch.read / batch.write family.
func (l *lowerer) lowerBatchCall(call *ast.CallExpr, method string, needResult bool) ir.Value {
	n := len(call.Args)
	switch method {
	case "read", "readName", "readSlot", "readNameSlot":
		var want int
		switch method {
		case "read":
			want = 3 // device, logic, mode
		case "readName":
			want = 4 // device, name, logic, mode
		case "readSlot":
			want = 4 // device, slot, logic, mode
		case "readNameSlot":
			want = 5 // device, name, slot, logic, mode
		}
		if n != want {
			l.diags.Errorf(call.Pos(), "batch.%s expects %d arguments, got %d", method, want, n)
			return &ir.Const{V: 0}
		}
		dst := l.b.NewReg("batch")
		b := &ir.Batch{Dst: dst, Device: l.lowerExpr(call.Args[0])}
		idx := 1
		if method == "readName" || method == "readNameSlot" {
			b.Name = l.lowerExpr(call.Args[idx])
			idx++
		}
		if method == "readSlot" || method == "readNameSlot" {
			b.Slot = l.lowerExpr(call.Args[idx])
			idx++
		}
		logic, ok := l.logicName(call.Args[idx])
		if !ok {
			l.diags.Errorf(call.Args[idx].Pos(), "expected a logic type name")
			return &ir.Const{V: 0}
		}
		b.Logic = logic
		idx++
		mode, ok := l.modeValue(call.Args[idx])
		if !ok {
			l.diags.Errorf(call.Args[idx].Pos(), "invalid batch mode")
			return &ir.Const{V: 0}
		}
		b.Mode = mode
		switch method {
		case "read":
			b.Kind = ir.BatchLoad
		case "readName":
			b.Kind = ir.BatchLoadName
		case "readSlot":
			b.Kind = ir.BatchLoadSlot
		case "readNameSlot":
			b.Kind = ir.BatchLoadNameSlot
		}
		l.b.Emit(b)
		return dst
	case "write", "writeName", "writeSlot":
		var want int
		switch method {
		case "write":
			want = 3 // device, logic, value
		case "writeName":
			want = 4 // device, name, logic, value
		case "writeSlot":
			want = 4 // device, slot, logic, value
		}
		if n != want {
			l.diags.Errorf(call.Pos(), "batch.%s expects %d arguments, got %d", method, want, n)
			return &ir.Const{V: 0}
		}
		b := &ir.Batch{Device: l.lowerExpr(call.Args[0])}
		idx := 1
		if method == "writeName" {
			b.Name = l.lowerExpr(call.Args[idx])
			idx++
		}
		if method == "writeSlot" {
			b.Slot = l.lowerExpr(call.Args[idx])
			idx++
		}
		logic, ok := l.logicName(call.Args[idx])
		if !ok {
			l.diags.Errorf(call.Args[idx].Pos(), "expected a logic type name")
			return &ir.Const{V: 0}
		}
		b.Logic = logic
		idx++
		b.Src = l.lowerExpr(call.Args[idx])
		switch method {
		case "write":
			b.Kind = ir.BatchStore
		case "writeName":
			b.Kind = ir.BatchStoreName
		case "writeSlot":
			b.Kind = ir.BatchStoreSlot
		}
		l.b.Emit(b)
		return &ir.Const{V: 0}
	}
	l.diags.Errorf(call.Pos(), "unknown batch function %q", method)
	return &ir.Const{V: 0}
}

// logicName extracts a logic type name from a string literal or identifier.
func (l *lowerer) logicName(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.StringLit:
		return x.Value, true
	case *ast.Ident:
		return x.Name, true
	}
	return "", false
}

// modeValue resolves a batch mode to a numeric constant when possible.
func (l *lowerer) modeValue(e ast.Expr) (ir.Value, bool) {
	switch x := e.(type) {
	case *ast.StringLit:
		v, ok := builtin.BatchModes[x.Value]
		return &ir.Const{V: v}, ok
	case *ast.Ident:
		if v, ok := builtin.BatchModes[x.Name]; ok {
			return &ir.Const{V: v}, true
		}
	case *ast.NumberLit:
		return &ir.Const{V: x.Value}, true
	}
	return l.lowerExpr(e), true
}

func (l *lowerer) inlineCall(id *ast.Ident, fi *sema.FuncInfo, args []ast.Expr, needResult bool) ir.Value {
	v, _ := l.inlineInto(id, fi, args, needResult, false)
	return v
}

// inlineMulti inlines a call to a function returning several values and returns
// the result registers.
func (l *lowerer) inlineMulti(id *ast.Ident, fi *sema.FuncInfo, args []ast.Expr) []*ir.Reg {
	_, results := l.inlineInto(id, fi, args, true, true)
	return results
}

func (l *lowerer) inlineInto(id *ast.Ident, fi *sema.FuncInfo, args []ast.Expr, needResult, multi bool) (ir.Value, []*ir.Reg) {
	for _, n := range l.stack {
		if n == id.Name {
			l.diags.Errorf(id.Pos(), "recursion is not supported (function %q)", id.Name)
			return &ir.Const{V: 0}, nil
		}
	}
	if len(args) != len(fi.Decl.Params) {
		l.diags.Errorf(id.Pos(), "%s expects %d arguments, got %d", id.Name, len(fi.Decl.Params), len(args))
		return &ir.Const{V: 0}, nil
	}
	switch {
	case multi:
		if len(fi.Decl.Results) == 0 {
			l.diags.Errorf(id.Pos(), "function %q does not return several values", id.Name)
			return &ir.Const{V: 0}, nil
		}
	case len(fi.Decl.Results) > 0:
		l.diags.Errorf(id.Pos(), "function %q returns several values; assign them to names", id.Name)
		return &ir.Const{V: 0}, nil
	case needResult && resultType(fi) == "":
		l.diags.Errorf(id.Pos(), "function %q does not return a value", id.Name)
		return &ir.Const{V: 0}, nil
	}

	vals := make([]ir.Value, len(args))
	devArgs := make([]string, len(args))
	dataArgs := make([]*sema.DataTable, len(args))
	isDev := make([]bool, len(args))
	isData := make([]bool, len(args))
	for i, a := range args {
		if dev, ok := l.deviceName(a); ok {
			devArgs[i], isDev[i] = dev, true
			vals[i] = &ir.Const{V: 0}
			continue
		}
		if t, ok := l.dataTable(a); ok {
			dataArgs[i], isData[i] = t, true
			vals[i] = &ir.Const{V: 0}
			continue
		}
		vals[i] = l.lowerExpr(a)
	}

	end := l.newBlock()
	ctx := inlineCtx{end: end}
	switch {
	case multi:
		for range fi.Decl.Results {
			ctx.results = append(ctx.results, l.b.NewReg(id.Name+"$ret"))
		}
	case resultType(fi) != "":
		ctx.result = l.b.NewReg(id.Name + "$ret")
	}
	l.inline = append(l.inline, ctx)
	l.stack = append(l.stack, id.Name)

	// A callee is resolved in the globals plus its own parameters/locals only;
	// caller locals and caller loop contexts must not leak into an inlined body.
	savedScopes, savedDev, savedData, savedLoops := l.scopes, l.devScopes, l.dataScopes, l.loops
	globals := l.scopes[:1]
	l.scopes = append([]map[string]ir.Value(nil), globals...)
	l.devScopes, l.dataScopes, l.loops = nil, nil, nil

	scope := map[string]ir.Value{}
	for i, p := range fi.Decl.Params {
		if isDev[i] || isData[i] {
			continue
		}
		r := l.b.NewReg(id.Name + "$" + p.Name.Name)
		l.b.Emit(&ir.Assign{Dst: r, Src: vals[i]})
		scope[p.Name.Name] = r
	}
	l.scopes = append(l.scopes, scope)
	l.pushDevScope()
	l.pushDataScope()
	for i, p := range fi.Decl.Params {
		if isDev[i] {
			l.bindDev(p.Name.Name, devArgs[i])
		}
		if isData[i] {
			l.bindData(p.Name.Name, dataArgs[i])
		}
	}

	l.lowerStmtsCont(fi.Decl.Body.List, end)

	l.popDataScope()
	l.popDevScope()
	l.scopes = l.scopes[:len(l.scopes)-1]
	l.stack = l.stack[:len(l.stack)-1]
	l.inline = l.inline[:len(l.inline)-1]
	l.scopes, l.devScopes, l.dataScopes, l.loops = savedScopes, savedDev, savedData, savedLoops
	l.b.SetBlock(end)

	if ctx.result != nil {
		return ctx.result, nil
	}
	return &ir.Const{V: 0}, ctx.results
}

// outlineCall emits a call to an outlined function: arguments are moved into the
// function's parameter registers, then a jal is emitted. The body itself is
// emitted once later, by lowerOutlined.
func (l *lowerer) outlineCall(id *ast.Ident, fi *sema.FuncInfo, args []ast.Expr, needResult bool) ir.Value {
	// Optional specialisation: a constant-argument call can fold, so keep it
	// inline when the size model asked for that. Otherwise constant calls are
	// outlined too, and any argument that is the same at every call site folds
	// in the shared body via global constant propagation.
	if l.opts.InlineConstArgs && l.argsConstant(args) {
		return l.inlineCall(id, fi, args, needResult)
	}
	// Every argument must fit a parameter register. Data tables have no
	// register form; device ports are passed as their port number and accessed
	// through the register-selected device operand (drN), except the host stack
	// (`db`), which has no tested number. Anything unsupported falls back to
	// inlining, which binds it as a compile-time symbol instead.
	for _, a := range args {
		if _, ok := l.dataTable(a); ok {
			return l.inlineCall(id, fi, args, needResult)
		}
		if dev, ok := l.deviceName(a); ok {
			if _, ok := devicePortNumber(dev); !ok {
				return l.inlineCall(id, fi, args, needResult)
			}
		}
	}
	if len(args) != len(fi.Decl.Params) {
		l.diags.Errorf(id.Pos(), "%s expects %d arguments, got %d", id.Name, len(fi.Decl.Params), len(args))
		return &ir.Const{V: 0}
	}
	if needResult && resultType(fi) == "" {
		l.diags.Errorf(id.Pos(), "function %q does not return a value", id.Name)
		return &ir.Const{V: 0}
	}

	of := l.outlined[id.Name]
	if of == nil {
		of = &outlinedFunc{fi: fi, entry: l.newBlock(), epilogue: l.newBlock()}
		for _, p := range fi.Decl.Params {
			of.params = append(of.params, l.b.NewReg(id.Name+"$"+p.Name.Name))
		}
		if resultType(fi) != "" {
			of.result = l.b.NewReg(id.Name + "$ret")
		}
		l.outlined[id.Name] = of
		l.pending = append(l.pending, id.Name)
	}

	// Evaluate every argument before writing any parameter register: an
	// argument may itself call this function and clobber the parameters.
	vals := make([]ir.Value, len(args))
	for i, a := range args {
		if dev, ok := l.deviceName(a); ok {
			if n, ok := devicePortNumber(dev); ok {
				vals[i] = &ir.Const{V: float64(n)}
				continue
			}
		}
		vals[i] = l.lowerExpr(a)
	}
	for i := range of.params {
		l.b.Emit(&ir.Assign{Dst: of.params[i], Src: vals[i]})
	}
	ret := l.newBlock()
	l.b.SetTerm(&ir.Call{Target: of.entry, Return: ret, Nested: l.inOutlineBody, Result: of.result})
	l.b.SetBlock(ret)
	if needResult {
		// Copy the result out of the function's fixed result register: a later
		// call would otherwise clobber a result the caller still needs.
		tmp := l.b.NewReg(id.Name + "$res")
		l.b.Emit(&ir.Assign{Dst: tmp, Src: of.result})
		return tmp
	}
	return &ir.Const{V: 0}
}

// devicePortNumber maps a compile-time device port to the port number a
// register-selected device operand (drN) expects: d0..d5 -> 0..5. The host
// stack (db) has no tested number and is not passed by register.
func devicePortNumber(dev string) (int, bool) {
	if len(dev) == 2 && dev[0] == 'd' && dev[1] >= '0' && dev[1] <= '5' {
		return int(dev[1] - '0'), true
	}
	return 0, false
}

// argsConstant reports whether every argument is a compile-time constant, so an
// inlined call would fold.
func (l *lowerer) argsConstant(args []ast.Expr) bool {
	for _, a := range args {
		if _, ok := sema.Eval(a, l.info.Consts); !ok {
			return false
		}
	}
	return true
}

// dynamicLogic lowers a runtime logic-type operand. IC10's dynamic form
// (l r? d? rN) requires a register, so a constant id is materialised into one.
func (l *lowerer) dynamicLogic(e ast.Expr) ir.Value {
	v := l.lowerExpr(e)
	if _, isConst := v.(*ir.Const); isConst {
		r := l.b.NewReg("lt")
		l.b.Emit(&ir.Assign{Dst: r, Src: v})
		return r
	}
	return v
}

// deviceLogic lowers the logic-type argument of readDev/writeDev/readById/
// writeById. A LogicType.X selector is emitted as its bare member name so the
// code generator can use it directly (`l r? drN X` / `ld r? id X`): the game
// only accepts the bare name as a logic-type operand (`LogicType.X` is valid
// only in a value / pure-data position). Anything else is a runtime value.
// This also avoids materialising the enum constant into a register (which the
// allocator then tends to spill into a data table).
func (l *lowerer) deviceLogic(e ast.Expr) ir.Value {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "LogicType" {
			return &ir.Const{Raw: sel.Sel.Name}
		}
	}
	// A string literal names the logic type too, matching the `batch.*` form
	// (`batch.write(prefab, "On", v)`); it is validated at compile time and
	// emitted verbatim, exactly like `LogicType.On`.
	if s, ok := e.(*ast.StringLit); ok {
		l.checkLogic(s.Pos(), s.Value)
		return &ir.Const{Raw: s.Value}
	}
	return l.dynamicLogic(e)
}

// lowerOutlined emits the body of an outlined function once. Only leaf
// functions are outlined, so a single return-address register is safe.
func (l *lowerer) lowerOutlined(name string) {
	of := l.outlined[name]
	of.entry.Func = name
	of.epilogue.Func = name
	l.b.SetBlock(of.entry)

	savedScopes, savedDev, savedData, savedLoops := l.scopes, l.devScopes, l.dataScopes, l.loops
	l.scopes = append([]map[string]ir.Value(nil), l.scopes[:1]...)
	l.devScopes, l.dataScopes, l.loops = nil, nil, nil
	scope := map[string]ir.Value{}
	for i, p := range of.fi.Decl.Params {
		scope[p.Name.Name] = of.params[i]
	}
	l.scopes = append(l.scopes, scope)
	l.inline = append(l.inline, inlineCtx{end: of.epilogue, result: of.result})
	l.stack = append(l.stack, name)
	// Calls in the body may target other outlined functions: those become
	// nested calls (ir.Call.Nested), and the code generator saves/restores ra
	// around them (push ra / pop ra) so IC10's single return-address register
	// stays safe.
	l.inOutlineBody = true

	l.lowerStmts(of.fi.Decl.Body.List)
	if l.b.Cur().Term == nil {
		l.b.SetTerm(&ir.Jmp{Target: of.epilogue})
	}
	l.inOutlineBody = false

	l.stack = l.stack[:len(l.stack)-1]
	l.inline = l.inline[:len(l.inline)-1]
	l.scopes, l.devScopes, l.dataScopes, l.loops = savedScopes, savedDev, savedData, savedLoops
	l.b.SetBlock(of.epilogue)
	l.b.SetTerm(&ir.JmpRA{})
}

// ---------------------------------------------------------------------------
// Scopes
// ---------------------------------------------------------------------------

func (l *lowerer) pushScope() { l.scopes = append(l.scopes, map[string]ir.Value{}) }
func (l *lowerer) popScope()  { l.scopes = l.scopes[:len(l.scopes)-1] }

// Device and data-table parameter scopes, pushed around inlined function bodies.
func (l *lowerer) pushDevScope() { l.devScopes = append(l.devScopes, map[string]string{}) }
func (l *lowerer) popDevScope()  { l.devScopes = l.devScopes[:len(l.devScopes)-1] }

func (l *lowerer) bindDev(name, dev string) { l.devScopes[len(l.devScopes)-1][name] = dev }

func (l *lowerer) lookupDev(name string) (string, bool) {
	for i := len(l.devScopes) - 1; i >= 0; i-- {
		if d, ok := l.devScopes[i][name]; ok {
			return d, true
		}
	}
	return "", false
}

func (l *lowerer) pushDataScope() {
	l.dataScopes = append(l.dataScopes, map[string]*sema.DataTable{})
}
func (l *lowerer) popDataScope() { l.dataScopes = l.dataScopes[:len(l.dataScopes)-1] }

func (l *lowerer) bindData(name string, t *sema.DataTable) {
	l.dataScopes[len(l.dataScopes)-1][name] = t
}

func (l *lowerer) lookupData(name string) (*sema.DataTable, bool) {
	for i := len(l.dataScopes) - 1; i >= 0; i-- {
		if t, ok := l.dataScopes[i][name]; ok {
			return t, true
		}
	}
	return nil, false
}

func (l *lowerer) bind(name string, v ir.Value) {
	l.scopes[len(l.scopes)-1][name] = v
}

func (l *lowerer) lookup(name string) (ir.Value, bool) {
	for i := len(l.scopes) - 1; i >= 0; i-- {
		if v, ok := l.scopes[i][name]; ok {
			return v, true
		}
	}
	return nil, false
}

// dataFoldLineMargin is the room a line needs besides the literal itself
// (mnemonic, destination, device, logic, separators). It turns the per-line
// character limit into the longest foldable literal: at the original
// 90-character limit this gives the original 40-character cap.
const dataFoldLineMargin = 50

// dataConst turns a data-table literal back into an IR constant. A numeric
// literal folds further; anything else (enum member, raw text) is emitted
// verbatim. Literals too long to fold without overrunning maxLineLen are left
// unfolded; the compiler also compares the folded and unfolded variants and
// keeps the shorter.
func dataConst(s string, maxLineLen int) (ir.Value, bool) {
	maxLiteral := 40
	if maxLineLen > 0 {
		maxLiteral = maxLineLen - dataFoldLineMargin
	}
	if utf8.RuneCountInString(s) > maxLiteral {
		return nil, false
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return &ir.Const{V: v}, true
	}
	return &ir.Const{Raw: s}, true
}

func (l *lowerer) constEnv() map[string]float64 {
	env := map[string]float64{}
	if l.info != nil {
		for name, v := range l.info.Consts {
			env[name] = v
		}
	}
	for _, scope := range l.scopes {
		for name, v := range scope {
			if c, ok := v.(*ir.Const); ok {
				env[name] = c.V
			}
		}
	}
	return env
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// isSpecialReg reports whether a name is a special IC10 register.
func isSpecialReg(name string) bool { return name == "ra" || name == "sp" }

// deviceName resolves an expression to a device port: a device literal
// (d0..d5 / db) or a const device alias.
func (l *lowerer) deviceName(e ast.Expr) (string, bool) {
	if d, ok := e.(*ast.DeviceLit); ok {
		return d.Name, true
	}
	if id, ok := e.(*ast.Ident); ok {
		if dev, ok := l.lookupDev(id.Name); ok {
			return dev, true
		}
		if _, shadowed := l.lookup(id.Name); shadowed {
			return "", false
		}
		if dev, ok := l.devices[id.Name]; ok {
			return dev, true
		}
	}
	return "", false
}

// dynamicDevice resolves an expression that holds a device port index only at
// run time: a local variable, a function parameter, or a numeric constant.
// Compile-time device aliases (dN/db or a const device) are handled by
// deviceName first, so this only fires for values the compiler cannot fold.
// Such an operand is lowered as IC10's register-selected device (drN), the same
// mechanism readDev/writeDev use.
func (l *lowerer) dynamicDevice(e ast.Expr) (ir.Value, bool) {
	if _, ok := l.deviceName(e); ok {
		return nil, false
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return nil, false
	}
	v, ok := l.lookup(id.Name)
	if !ok {
		return nil, false
	}
	return v, true
}

// dynamicSlotOf recognises `dev.slot[i]` where dev is a runtime device operand.
func (l *lowerer) dynamicSlotOf(e ast.Expr) (ir.Value, ast.Expr, bool) {
	idx, isIdx := e.(*ast.IndexExpr)
	if !isIdx {
		return nil, nil, false
	}
	sel, isSel := idx.X.(*ast.SelectorExpr)
	if !isSel || sel.Sel.Name != "slot" {
		return nil, nil, false
	}
	ptr, ok := l.dynamicDevice(sel.X)
	if !ok {
		return nil, nil, false
	}
	return ptr, idx.Index, true
}

// hasDataArg reports whether any call argument is a data table. A data table's
// base is a compile-time symbol with no register form, so such a call must be
// inlined even when the function is otherwise outlined. Device ports are no
// longer a veto: they are passed as a port number and accessed through drN.
func (l *lowerer) hasDataArg(args []ast.Expr) bool {
	for _, a := range args {
		if _, ok := l.dataTable(a); ok {
			return true
		}
	}
	return false
}

// isPure reports whether an expression has no observable side effects, so it is
// safe to evaluate unconditionally.
func (l *lowerer) isPure(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.NumberLit, *ast.BoolLit, *ast.SpecialLit, *ast.Ident, *ast.DeviceLit:
		return true
	case *ast.ParenExpr:
		return l.isPure(x.X)
	case *ast.UnaryExpr:
		return l.isPure(x.X)
	case *ast.BinaryExpr:
		return l.isPure(x.X) && l.isPure(x.Y)
	case *ast.TernaryExpr:
		return l.isPure(x.Cond) && l.isPure(x.Then) && l.isPure(x.Else)
	case *ast.SelectorExpr:
		return l.isPure(x.X)
	case *ast.IndexExpr:
		return l.isPure(x.X) && l.isPure(x.Index)
	case *ast.CallExpr:
		id, ok := x.Fun.(*ast.Ident)
		if !ok {
			// batch.read* are pure reads; batch.write* are not.
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				return !strings.HasPrefix(sel.Sel.Name, "write")
			}
			return false
		}
		if _, isFunc := l.info.Funcs[id.Name]; isFunc {
			return l.pureFuncs[id.Name]
		}
		if _, ok := builtin.Funcs[id.Name]; !ok {
			return false
		}
		if builtin.SemOf(id.Name).SideEffect {
			return false
		}
		for _, a := range x.Args {
			if !l.isPure(a) {
				return false
			}
		}
		return true
	}
	return false
}

// slotOf recognises d.slot[i] and returns the device and index expression.
func (l *lowerer) slotOf(e ast.Expr) (dev string, index ast.Expr, ok bool) {
	idx, isIdx := e.(*ast.IndexExpr)
	if !isIdx {
		return "", nil, false
	}
	sel, isSel := idx.X.(*ast.SelectorExpr)
	if !isSel || sel.Sel.Name != "slot" {
		return "", nil, false
	}
	d, isDev := l.deviceName(sel.X)
	if !isDev {
		return "", nil, false
	}
	return d, idx.Index, true
}

// channelOf recognises d.channel[conn][ch] where both indices are compile-time
// constants.
// stackOf matches `dev.stack[addr]`, the device stack access sugar (IC10
// get/put). dev may be a port (d0/db) or any expression resolving to a device
// id; deviceOperand turns it into the right operand.
func (l *lowerer) stackOf(e ast.Expr) (dev ast.Expr, addr ast.Expr, ok bool) {
	idx, isIdx := e.(*ast.IndexExpr)
	if !isIdx {
		return nil, nil, false
	}
	sel, isSel := idx.X.(*ast.SelectorExpr)
	if !isSel || sel.Sel.Name != "stack" {
		return nil, nil, false
	}
	return sel.X, idx.Index, true
}

// deviceOperand lowers a device operand: a port becomes ir.Device, otherwise
// the expression is lowered (a device id or a register holding one).
func (l *lowerer) deviceOperand(e ast.Expr) ir.Value {
	if d, ok := l.deviceName(e); ok {
		return &ir.Device{Name: d}
	}
	return l.lowerExpr(e)
}

func (l *lowerer) channelOf(e ast.Expr) (dev string, conn, ch float64, ok bool) {
	chIdx, isIdx := e.(*ast.IndexExpr)
	if !isIdx {
		return "", 0, 0, false
	}
	connIdx, isIdx := chIdx.X.(*ast.IndexExpr)
	if !isIdx {
		return "", 0, 0, false
	}
	sel, isSel := connIdx.X.(*ast.SelectorExpr)
	if !isSel || sel.Sel.Name != "channel" {
		return "", 0, 0, false
	}
	d, isDev := l.deviceName(sel.X)
	if !isDev {
		return "", 0, 0, false
	}
	env := l.constEnv()
	conn, ok = sema.Eval(connIdx.Index, env)
	if !ok {
		return "", 0, 0, false
	}
	ch, ok = sema.Eval(chIdx.Index, env)
	if !ok {
		return "", 0, 0, false
	}
	return d, conn, ch, true
}

// checkChannelRange validates a parsed connection/channel pair. IC10 has 8
// channels (Channel0..Channel7) per connection and 8 connections; higher
// indices emit `Channel9`/`d0:9` which the game rejects at runtime with no
// compile-time diagnostic (review M5, §2.1). The outer IndexExpr
// `d.channel[conn][ch]` is passed so positions point at each index. Returns
// true when in range; otherwise reports and returns false so the caller can
// bail without emitting an invalid Channel write/load (and without falling
// through to a misleading "unsupported target").
func (l *lowerer) checkChannelRange(t *ast.IndexExpr, conn, ch float64) bool {
	connIdx, ok := t.X.(*ast.IndexExpr)
	if !ok {
		return true // channelOf already confirmed the shape; defensive
	}
	return l.checkChannelValues(connIdx.Index.Pos(), conn, t.Index.Pos(), ch)
}

// checkChannelValues validates one connection/channel pair (both 0..7) at the
// given source positions. It is shared by d.channel[conn][ch] and bus use/inline
// access points.
func (l *lowerer) checkChannelValues(connPos source.Pos, conn float64, chPos source.Pos, ch float64) bool {
	valid := true
	if conn != math.Trunc(conn) || conn < 0 || conn > 7 {
		l.diags.Errorf(connPos, "connection index %v out of range [0..7]", conn)
		valid = false
	}
	if ch != math.Trunc(ch) || ch < 0 || ch > 7 {
		l.diags.Errorf(chPos, "channel index %v out of range [0..7]", ch)
		valid = false
	}
	return valid
}

// dataTable reports whether e names a top-level `data` table (not shadowed by a
// local variable).
func (l *lowerer) dataTable(e ast.Expr) (*sema.DataTable, bool) {
	id, ok := e.(*ast.Ident)
	if !ok {
		return nil, false
	}
	if _, bound := l.lookup(id.Name); bound {
		return nil, false
	}
	if t, ok := l.lookupData(id.Name); ok {
		return t, true
	}
	t, ok := l.info.DataIndex[id.Name]
	return t, ok
}

func channelDev(dev string, conn float64) string {
	return dev + ":" + strconv.FormatInt(int64(conn), 10)
}

// busLookup resolves a bus name unless a local variable shadows it.
func (l *lowerer) busLookup(name string) (*sema.BusInfo, bool) {
	if _, shadowed := l.lookup(name); shadowed {
		return nil, false
	}
	bi, ok := l.info.Buses[name]
	return bi, ok
}

// busDefault returns the device operand of the chip's default access point for
// a bus (from `use Bus on dev:conn`).
func (l *lowerer) busDefault(bus string) (dev string, ok bool) {
	b, ok := l.info.BusBindings[bus]
	if !ok {
		return "", false
	}
	return channelDev(b.Device, float64(b.Conn)), true
}

// busSlotAccess recognises `Bus.slot[dev][conn]`: an explicit access point for
// a bus slot. The channel is the slot's index in the bus.
func (l *lowerer) busSlotAccess(e ast.Expr) (bus, slot, dev string, ch int, ok bool) {
	connIdx, isIdx := e.(*ast.IndexExpr)
	if !isIdx {
		return "", "", "", 0, false
	}
	devIdx, isIdx := connIdx.X.(*ast.IndexExpr)
	if !isIdx {
		return "", "", "", 0, false
	}
	sel, isSel := devIdx.X.(*ast.SelectorExpr)
	if !isSel {
		return "", "", "", 0, false
	}
	id, isID := sel.X.(*ast.Ident)
	if !isID {
		return "", "", "", 0, false
	}
	bi, isBus := l.busLookup(id.Name)
	if !isBus {
		return "", "", "", 0, false
	}
	c, isSlot := bi.Slots[sel.Sel.Name]
	if !isSlot {
		l.diags.Errorf(sel.Sel.Pos(), "bus %q has no slot %q", id.Name, sel.Sel.Name)
		return "", "", "", 0, false
	}
	d, isDev := l.deviceName(devIdx.Index)
	if !isDev {
		l.diags.Errorf(devIdx.Index.Pos(), "expected a device port (db/d0..d5) or alias")
		return "", "", "", 0, false
	}
	connV, isConn := sema.Eval(connIdx.Index, l.constEnv())
	if !isConn {
		l.diags.Errorf(connIdx.Index.Pos(), "connection index must be a compile-time constant")
		return "", "", "", 0, false
	}
	if !l.checkChannelValues(connIdx.Index.Pos(), connV, sel.Sel.Pos(), float64(c)) {
		return "", "", "", 0, true
	}
	return id.Name, sel.Sel.Name, channelDev(d, connV), c, true
}

func itoa(v float64) string {
	return strconv.FormatInt(int64(v), 10)
}

func binOpOf(k token.Kind) (ir.BinOp, bool) {
	switch k {
	case token.Plus:
		return ir.Add, true
	case token.Minus:
		return ir.Sub, true
	case token.Star:
		return ir.Mul, true
	case token.Slash:
		return ir.Div, true
	case token.Percent:
		return ir.Mod, true
	case token.Amp:
		return ir.BitAnd, true
	case token.Pipe:
		return ir.BitOr, true
	case token.Caret:
		return ir.BitXor, true
	case token.Shl:
		return ir.Shl, true
	case token.Shr:
		return ir.Shr, true
	}
	return 0, false
}

func condOf(k token.Kind) (ir.Cond, bool) {
	switch k {
	case token.Eq:
		return ir.Eq, true
	case token.Ne:
		return ir.Ne, true
	case token.Lt:
		return ir.Lt, true
	case token.Le:
		return ir.Le, true
	case token.Gt:
		return ir.Gt, true
	case token.Ge:
		return ir.Ge, true
	}
	return 0, false
}

func compoundBinOp(k token.Kind) (ir.BinOp, bool) {
	switch k {
	case token.PlusAssign:
		return ir.Add, true
	case token.MinusAssign:
		return ir.Sub, true
	case token.StarAssign:
		return ir.Mul, true
	case token.SlashAssign:
		return ir.Div, true
	case token.PercentAssign:
		return ir.Mod, true
	case token.AmpAssign:
		return ir.BitAnd, true
	case token.PipeAssign:
		return ir.BitOr, true
	case token.CaretAssign:
		return ir.BitXor, true
	case token.ShlAssign:
		return ir.Shl, true
	case token.ShrAssign:
		return ir.Shr, true
	}
	return 0, false
}

func foldUnary(op token.Kind, c *ir.Const) (*ir.Const, bool) {
	if c.Special != "" || c.Raw != "" {
		return nil, false
	}
	switch op {
	case token.Minus:
		return &ir.Const{V: -c.V}, true
	case token.Plus:
		return c, true
	case token.Tilde:
		return &ir.Const{V: float64(^int64(c.V))}, true
	}
	return nil, false
}

// ic10Mod matches IC10's mod instruction: the result sign follows the divisor.
func ic10Mod(x, y float64) float64 {
	r := math.Mod(x, y)
	if r != 0 && (r < 0) != (y < 0) {
		r += y
	}
	return r
}

func foldBin(op ir.BinOp, a, b *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || b.Special != "" || a.Raw != "" || b.Raw != "" {
		return nil, false
	}
	x, y := a.V, b.V
	fold := func(r float64) (*ir.Const, bool) {
		if math.IsNaN(r) {
			return nil, false // keep NaN as a runtime op (no bare nan literal)
		}
		return &ir.Const{V: r}, true
	}
	switch op {
	case ir.Add:
		return fold(x + y)
	case ir.Sub:
		return fold(x - y)
	case ir.Mul:
		return fold(x * y)
	case ir.Div:
		// IC10 arithmetic is pure IEEE (review §2.9-G1, verified against the
		// decompiled game `_DIV_Operation`): `1/0`→+Inf, `-1/0`→-Inf, `0/0`→NaN.
		// Go's native float division follows IEEE 754. The previous special-case
		// `y == 0 → NaN` was doubly wrong: the value was incorrect AND the
		// resulting NaN constant was the injection source for the C1 compiler
		// hang (opt constProp never converged because NaN != NaN).
		//
		// A NaN is *not* folded to a constant: a bare `nan` literal written to a
		// device halts the chip (review §2.9-G2: TryParseValueAsValue rejects it).
		// NaN must reach the device through a register (the runtime `div` path),
		// so return ok=false and keep the Bin instruction. ±Inf folds normally
		// (it is a value; the device stores 0, matching the game's behaviour).
		r := x / y
		if math.IsNaN(r) {
			return nil, false
		}
		return &ir.Const{V: r}, true
	case ir.Mod:
		// As with Div: `%0` yields NaN (IEEE/G1). Keep it a runtime op so the
		// NaN reaches devices via a register, never as a bare `nan` literal (G2).
		r := ic10Mod(x, y)
		if math.IsNaN(r) {
			return nil, false
		}
		return &ir.Const{V: r}, true
	case ir.BitAnd:
		return &ir.Const{V: float64(int64(x) & int64(y))}, true
	case ir.BitOr:
		return &ir.Const{V: float64(int64(x) | int64(y))}, true
	case ir.BitXor:
		return &ir.Const{V: float64(int64(x) ^ int64(y))}, true
	case ir.Shl:
		return &ir.Const{V: float64(int64(x) << uint(int64(y)&63))}, true
	case ir.Shr:
		return &ir.Const{V: float64(int64(x) >> uint(int64(y)&63))}, true
	case ir.Min:
		return fold(math.Min(x, y))
	case ir.Max:
		return fold(math.Max(x, y))
	}
	return nil, false
}

// constNum converts an IR constant to a float64, including the nan/pinf/ninf
// specials. It reports false for raw (non-numeric) constants.
func constNum(c *ir.Const) (float64, bool) {
	switch {
	case c.Raw != "":
		return 0, false
	case c.Special == "nan":
		return math.NaN(), true
	case c.Special == "pinf":
		return math.Inf(1), true
	case c.Special == "ninf":
		return math.Inf(-1), true
	case c.Special == "":
		return c.V, true
	}
	return 0, false
}

// constBinWarn returns a diagnostic message when a binary operation on constant
// operands produces NaN from non-NaN inputs, matching IC10's math semantics
// (division/modulo by zero, inf-inf, 0*inf, inf+(-inf)).
func constBinWarn(op token.Kind, a, b *ir.Const) string {
	x, ok1 := constNum(a)
	y, ok2 := constNum(b)
	if !ok1 || !ok2 || math.IsNaN(x) || math.IsNaN(y) {
		return ""
	}
	switch op {
	case token.Slash:
		if y == 0 {
			if x == 0 {
				return "0 / 0 yields NaN"
			}
			return "division by zero yields +Inf or -Inf"
		}
		if math.IsInf(x, 0) && math.IsInf(y, 0) {
			return "inf / inf yields NaN"
		}
	case token.Percent:
		if y == 0 {
			return "modulo by zero yields NaN"
		}
	case token.Minus:
		if math.IsInf(x, 0) && math.IsInf(y, 0) && x == y {
			return "inf - inf yields NaN"
		}
	case token.Plus:
		if math.IsInf(x, 0) && math.IsInf(y, 0) && x != y {
			return "inf + (-inf) yields NaN"
		}
	case token.Star:
		if (x == 0 && math.IsInf(y, 0)) || (y == 0 && math.IsInf(x, 0)) {
			return "0 * inf yields NaN"
		}
	}
	return ""
}

// constBuiltinWarn returns a diagnostic message for a math builtin applied to
// constant arguments outside its domain (all of which yield NaN in IC10).
func constBuiltinWarn(name string, args []*ir.Const) string {
	if len(args) == 0 {
		return ""
	}
	nums := make([]float64, len(args))
	for i, a := range args {
		v, ok := constNum(a)
		if !ok || math.IsNaN(v) {
			return ""
		}
		nums[i] = v
	}
	switch name {
	case "sqrt":
		if nums[0] < 0 {
			return "sqrt of a negative value yields NaN"
		}
	case "log":
		if nums[0] <= 0 {
			return "log of a non-positive value is undefined"
		}
	case "asin", "acos":
		if nums[0] < -1 || nums[0] > 1 {
			return name + " of a value outside [-1, 1] yields NaN"
		}
	case "pow":
		if len(nums) >= 2 && nums[0] < 0 && nums[1] != math.Trunc(nums[1]) {
			return "pow of a negative base with a fractional exponent yields NaN"
		}
	case "atan2":
		if len(nums) >= 2 && nums[0] == 0 && nums[1] == 0 {
			return "atan2(0, 0) is undefined"
		}
	}
	return ""
}

func foldCmp(c ir.Cond, a, b *ir.Const) (*ir.Const, bool) {
	if a.Special != "" || b.Special != "" || a.Raw != "" || b.Raw != "" {
		return nil, false
	}
	x, y := a.V, b.V
	var r bool
	switch c {
	case ir.Eq:
		r = x == y
	case ir.Ne:
		r = x != y
	case ir.Lt:
		r = x < y
	case ir.Le:
		r = x <= y
	case ir.Gt:
		r = x > y
	case ir.Ge:
		r = x >= y
	default:
		return nil, false
	}
	if r {
		return &ir.Const{V: 1}, true
	}
	return &ir.Const{V: 0}, true
}
