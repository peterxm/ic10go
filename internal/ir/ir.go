// Package ir defines the intermediate representation used by the compiler.
//
// The IR is a non-SSA three-address code organised into basic blocks. Virtual
// registers are unlimited; register allocation maps them onto the sixteen IC10
// CPU registers.
package ir

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"ic10go/internal/source"
)

// ---------------------------------------------------------------------------
// Values
// ---------------------------------------------------------------------------

type Value interface {
	isValue()
	String() string
}

// Const is a compile-time numeric constant.
type Const struct {
	V float64
	// Special is set for nan, pinf or ninf; V is ignored then.
	Special string
	// Raw is emitted verbatim when set (e.g. STR("text")).
	Raw string
}

func (*Const) isValue() {}

func (c *Const) String() string {
	if c.Raw != "" {
		return c.Raw
	}
	if c.Special != "" {
		return c.Special
	}
	return formatFloat(c.V)
}

// labelRefMark delimits a label-address placeholder. A label used as a value
// (IC10 lets a branch operand name a label, which the assembler turns into its
// line number) is lowered to a Const whose Raw text is such a placeholder;
// codegen replaces it with the label block's absolute line once the layout is
// known.
const labelRefMark = "\x01"

// LabelRef returns the placeholder for the absolute address of a label block.
func LabelRef(blockID int) string {
	return labelRefMark + "L" + strconv.Itoa(blockID) + labelRefMark
}

// Reg is a virtual register.
type Reg struct {
	ID   int
	Name string
}

func (*Reg) isValue() {}

func (r *Reg) String() string {
	if r.Name != "" {
		return fmt.Sprintf("v%d(%s)", r.ID, r.Name)
	}
	return fmt.Sprintf("v%d", r.ID)
}

// Device is a device port operand (d0..d5 or db).
type Device struct{ Name string }

func (*Device) isValue() {}

func (d *Device) String() string { return d.Name }

func formatFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "nan"
	case math.IsInf(v, 1):
		return "pinf"
	case math.IsInf(v, -1):
		return "ninf"
	}
	const maxExact = 1 << 53
	if v == math.Trunc(v) && v >= -maxExact && v <= maxExact {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// ---------------------------------------------------------------------------
// Operators
// ---------------------------------------------------------------------------

type BinOp int

const (
	Add BinOp = iota
	Sub
	Mul
	Div
	Mod
	BitAnd
	BitOr
	BitXor
	Shl
	Shr
	Min
	Max
)

var binOpNames = map[BinOp]string{
	Add: "add", Sub: "sub", Mul: "mul", Div: "div", Mod: "mod",
	BitAnd: "and", BitOr: "or", BitXor: "xor", Shl: "sll", Shr: "sra",
	Min: "min", Max: "max",
}

func (o BinOp) String() string { return binOpNames[o] }

// IC10 returns the IC10 mnemonic for the operator.
func (o BinOp) IC10() string { return binOpNames[o] }

type UnOp int

const (
	Neg UnOp = iota
	BitNot
	Seqz
)

var unOpNames = map[UnOp]string{Neg: "neg", BitNot: "not", Seqz: "seqz"}

func (o UnOp) String() string { return unOpNames[o] }

// ---------------------------------------------------------------------------
// Instructions
// ---------------------------------------------------------------------------

type Instr interface{ isInstr() }

type Assign struct {
	Dst *Reg
	Src Value
}

type Bin struct {
	Op   BinOp
	Dst  *Reg
	A, B Value
}

type Un struct {
	Op  UnOp
	Dst *Reg
	A   Value
}

// Cmp materialises a comparison result (0 or 1) into Dst.
type Cmp struct {
	Cond Cond
	Dst  *Reg
	A, B Value // B is nil for unary conditions
}

// Select chooses Then when Cond is non-zero, otherwise Else.
type Select struct {
	Dst              *Reg
	Cond, Then, Else Value
}

// LoadSpecial reads a special register (ra or sp).
type LoadSpecial struct {
	Dst  *Reg
	Name string
}

// StoreSpecial writes a special register (ra or sp).
type StoreSpecial struct {
	Name string
	Src  Value
}

// LoadIndirect reads the register pointed to by Ptr (IC10 rrN).
type LoadIndirect struct {
	Dst *Reg
	Ptr Value
}

// StoreIndirect writes the register pointed to by Ptr (IC10 rrN).
type StoreIndirect struct {
	Ptr Value
	Src Value
}

// LoadSpill loads a spilled value from a fixed stack slot.
type LoadSpill struct {
	Dst  *Reg
	Slot int
}

// StoreSpill stores a value to a fixed stack slot.
type StoreSpill struct {
	Slot int
	Src  Value
}

type Load struct {
	Dst   *Reg
	Dev   string
	Logic string
}

type Store struct {
	Dev   string
	Logic string
	Src   Value
}

// LoadSlot reads a device slot property. When DevPtr is set the device port is
// chosen at runtime from the register it names (IC10 "ls r? drN index slt").
type LoadSlot struct {
	Dst    *Reg
	Dev    string
	DevPtr Value
	Index  Value
	Logic  string
}

// StoreSlot writes a device slot property. When DevPtr is set the device port
// is chosen at runtime (IC10 "ss drN index slt r?").
type StoreSlot struct {
	Dev    string
	DevPtr Value
	Index  Value
	Logic  string
	Src    Value
}

// LoadDyn reads a device logic value whose logic type is chosen at runtime
// (IC10 "l r? d? rN"). When DevPtr is set the device port is also chosen at
// runtime from the register it names (IC10 "l r? drN rM"). When DevID is set
// the device is addressed by its ReferenceId (IC10 "ld r? id rN").
//
// When Reagent is set the node is instead an indirect reagent read
// (IC10 "lr r? drN mode key"): Logic holds the reagent mode and Reagent the
// reagent hash.
type LoadDyn struct {
	Dst     *Reg
	Dev     string
	DevPtr  Value
	DevID   Value
	Logic   Value
	Reagent Value
}

// StoreDyn writes a device logic value whose logic type is chosen at runtime.
// DevID selects a device by ReferenceId (IC10 "sd id rN r?").
type StoreDyn struct {
	Dev    string
	DevPtr Value
	DevID  Value
	Logic  Value
	Src    Value
}

// Builtin is a call to a built-in function, e.g. yield, sleep or sqrt.
type Builtin struct {
	Dst  *Reg // may be nil
	Name string
	Args []Value
}

// BatchKind identifies a batched device instruction.
type BatchKind int

const (
	BatchLoad         BatchKind = iota // lb
	BatchLoadName                      // lbn
	BatchLoadSlot                      // lbs
	BatchLoadNameSlot                  // lbns
	BatchStore                         // sb
	BatchStoreName                     // sbn
	BatchStoreSlot                     // sbs
)

// Batch is a batched device read or write.
type Batch struct {
	Kind   BatchKind
	Dst    *Reg   // loads only
	Device Value  // deviceHash
	Name   Value  // nameHash (named variants)
	Slot   Value  // slot index (slot variants)
	Logic  string // logicType or slotType
	Mode   Value  // batch mode (loads)
	Src    Value  // value to store (stores)
}

func (*Assign) isInstr()        {}
func (*Bin) isInstr()           {}
func (*Un) isInstr()            {}
func (*Cmp) isInstr()           {}
func (*Select) isInstr()        {}
func (*Load) isInstr()          {}
func (*Store) isInstr()         {}
func (*LoadSlot) isInstr()      {}
func (*StoreSlot) isInstr()     {}
func (*LoadDyn) isInstr()       {}
func (*StoreDyn) isInstr()      {}
func (*Builtin) isInstr()       {}
func (*Batch) isInstr()         {}
func (*LoadSpecial) isInstr()   {}
func (*StoreSpecial) isInstr()  {}
func (*LoadIndirect) isInstr()  {}
func (*StoreIndirect) isInstr() {}
func (*LoadSpill) isInstr()     {}
func (*StoreSpill) isInstr()    {}

// ---------------------------------------------------------------------------
// Terminators
// ---------------------------------------------------------------------------

type Cond int

const (
	Eq Cond = iota
	Ne
	Lt
	Le
	Gt
	Ge
	NonZero // a != 0
	Zero    // a == 0
	NaN     // a is NaN (IC10 bnan); there is no "branch if not NaN"
)

func (c Cond) String() string {
	switch c {
	case Eq:
		return "eq"
	case Ne:
		return "ne"
	case Lt:
		return "lt"
	case Le:
		return "le"
	case Gt:
		return "gt"
	case Ge:
		return "ge"
	case NonZero:
		return "nz"
	case Zero:
		return "z"
	case NaN:
		return "nan"
	}
	return "?"
}

// Invert returns the logical negation of the condition. IC10 has no "branch if
// not NaN", so Invert(NaN) returns NaN: callers that can invert must guard it.
func (c Cond) Invert() Cond {
	switch c {
	case Eq:
		return Ne
	case Ne:
		return Eq
	case Lt:
		return Ge
	case Ge:
		return Lt
	case Le:
		return Gt
	case Gt:
		return Le
	case NonZero:
		return Zero
	case Zero:
		return NonZero
	}
	return c
}

// Invertible reports whether Invert(c) is a true logical negation. It fails for
// NaN (no inverse instruction) and for the ordering conditions under NaN:
// `!(a < b)` is true when a is NaN but `a >= b` is false. The equality and zero
// conditions are exact.
func (c Cond) Invertible() bool {
	switch c {
	case Lt, Le, Gt, Ge, NaN:
		return false
	}
	return true
}

// Term is defined in term.go (with Successors/Uses/Redirect/Key).

type Jmp struct{ Target *Block }

type Br struct {
	Cond       Cond
	A, B       Value // B is nil for unary conditions
	Then, Else *Block
}

type Ret struct{ Value Value }

// Goto is an unconditional low-level jump to a label block.
type Goto struct{ Target *Block }

// Call sets the return address register and jumps to a label block. Return is
// the block execution continues at after the callee returns; it is laid out
// immediately after the call so that the IC10 return address (pc+1) is correct.
type Call struct {
	Target *Block
	Return *Block
	// Nested marks a call made from inside an outlined function body: the inner
	// jal overwrites ra, so the code generator saves it (push ra) before the
	// call and restores it (pop ra) at the continuation.
	Nested bool
	// Result is the callee's result register (outlined calls only). The call
	// defines it, so liveness must include it: otherwise a value copied out of
	// it before the next call looks dead and coalesces into the shared register,
	// which the next call then clobbers.
	Result *Reg
}

// JmpRA jumps to the return address register (IC10 "j ra").
type JmpRA struct{}

// JmpDyn jumps to a computed line number (IC10 "j r0"). When Table is set it
// is a jump table: the codegen emits one `j <target>` per entry right after the
// dispatch and jumps into it with `Target` holding the case index.
type JmpDyn struct {
	Target   Value
	Table    []*Block
	Relative bool
	// All lists every block for an unresolved computed jump: the target line is
	// not known at compile time, so control may reach any block and layout/DCE
	// must keep all of them.
	All []*Block
}

// BrValid branches when a device load/store is invalid (IC10 bdnvl/bdnvs). Dev
// names a compile-time port (d0..d5 / db / const); DevPtr holds a runtime
// device operand instead (a register with a ReferenceId, or an id).
type BrValid struct {
	Dev     string
	DevPtr  Value
	Logic   string
	Store   bool // true = store validity (bdnvs), false = load (bdnvl)
	Valid   *Block
	Invalid *Block
}

// BrSet branches on a device's "set" state (IC10 bdse/bdns). Set selects which
// branch is taken when the device is set: Then when Set, Else otherwise. Dev
// names a compile-time port; DevPtr holds a runtime device operand instead.
type BrSet struct {
	Dev    string
	DevPtr Value
	Set    bool
	Then   *Block
	Else   *Block
}

// BrApprox branches when a ≈ b within tol (IC10 bap) or, when Negate is set,
// when a is not ≈ b (IC10 bna). It takes three operands, so it cannot use Br.
type BrApprox struct {
	A, B, Tol  Value
	Negate     bool
	Then, Else *Block
}

// BrApproxZero branches when a ≈ 0 within tol (IC10 bapz) or, when Negate is
// set, when a is not ≈ 0 (IC10 bnaz).
type BrApproxZero struct {
	A, Tol     Value
	Negate     bool
	Then, Else *Block
}

// BrCall conditionally calls a label: when Cond holds it jumps to Target with
// the return address set (IC10 b<cond>al), otherwise it falls through to
// Return. Return must be laid out immediately after the branch so that the
// callee's `j ra` resumes at the continuation.
type BrCall struct {
	Cond   Cond
	A, B   Value
	Target *Block // callee entry
	Return *Block // continuation / fall-through
	Nested bool   // see Call.Nested
	Result *Reg   // see Call.Result
}

func (*Jmp) isTerm()          {}
func (*Br) isTerm()           {}
func (*Ret) isTerm()          {}
func (*Goto) isTerm()         {}
func (*Call) isTerm()         {}
func (*JmpRA) isTerm()        {}
func (*JmpDyn) isTerm()       {}
func (*BrValid) isTerm()      {}
func (*BrSet) isTerm()        {}
func (*BrApprox) isTerm()     {}
func (*BrApproxZero) isTerm() {}
func (*BrCall) isTerm()       {}

// ---------------------------------------------------------------------------
// Blocks and functions
// ---------------------------------------------------------------------------

type Block struct {
	ID     int
	Func   string // source function this block was emitted for ("" = main)
	Instrs []Instr
	Term   Term
	Preds  []*Block
	Succs  []*Block
	// SrcLine is the 1-based .icg source line the block was lowered from, or 0
	// when unknown (e.g. a block synthesized after lowering). It is carried
	// through optimisation and used to map generated IC10 lines back to source.
	SrcLine int
}

type Function struct {
	Name    string
	Blocks  []*Block
	Entry   *Block
	NumRegs int
	// numBlocks hands out unique block IDs. It is not len(Blocks): blocks can
	// be removed and created again (LICM preheaders), and terminator Key() uses
	// the ID, so reusing one would make two distinct blocks look identical.
	numBlocks int
	// SrcLines / SrcTerms record the 1-based .icg source line each instruction
	// and terminator was lowered from. They are best effort: instructions a
	// later optimisation pass creates are absent (treated as unknown). Used to
	// map generated IC10 lines back to source.
	SrcLines map[Instr]int
	SrcTerms map[Term]int
	// Params are registers that are defined before the function runs: function
	// parameters written at the call site, and values a pass models as
	// pre-initialised (e.g. mem2reg's promoted-slot initial value).
	Params []*Reg
	// ReservedRegs marks physical registers the function accesses indirectly
	// (IC10 rrN via ireg/setIreg, declared with reserveRegs). The allocator
	// never colours a virtual register there, so indirect access is safe.
	ReservedRegs [16]bool
	// PopBankApplied is set when lowering folded a run of consecutive pop() into
	// one `pop rrN` bank loop. The compiler uses it to decide whether trying the
	// pop-bank-disabled variant is worth an extra compile.
	PopBankApplied bool
	// DispatchTreed counts the switches lowering turned into a compare tree
	// (docs/fast-statemachine.md P3b). The size model probes it to decide
	// whether the tree-dispatch candidate pool could differ from the chain
	// one at all, so programs without eligible switches skip the extra
	// compile.
	DispatchTreed int
	// DispatchSorted counts the switches whose constant cases were actually
	// reordered by estimated body cost (docs/fast-statemachine.md P3a). When
	// a --fast program has a reordered switch, compileInfo also runs an
	// unsorted conservative pool so the tick-scored winner can never be
	// worse per tick than the default (shortest-first) build.
	DispatchSorted int
	// UserStackManual is the highest user stack slot touched by an explicit
	// absolute access (db.stack[addr], poke, get/put db), stored as slot+1.
	// UserStackDynamic is set when such an address is not a compile-time
	// constant. push/pop depth is computed separately from the CFG.
	UserStackManual  int
	UserStackDynamic bool
	// UserStackUses records every explicit user access to the persistent stack
	// so a later pass can check it against the compiler's region.
	UserStackUses []UserStackUse
	// UserLimit is the size of the user stack region: a constant stack address
	// below it is user code's, at or above DataBase it is the compiler's (data
	// segment). Set by the compiler before optimisation.
	UserLimit int
	// DataBase is the first stack slot of the compiler's data segment (512 when
	// the program has none).
	DataBase int
	// NoMem2Reg disables user-stack promotion even when PrivateStack is set.
	// The compiler tries both and keeps the shorter runtime.
	NoMem2Reg bool
	// NoGlobalProp disables the cross-block copy propagation pass. The compiler
	// tries both and keeps the shorter runtime, so the pass cannot make a
	// program longer.
	NoGlobalProp bool
	// NoLICM disables loop-invariant code motion. Hoisting can lengthen a
	// program (a new preheader block), so the compiler tries both and keeps the
	// shorter runtime.
	NoLICM bool
	// RedundantDeviceWrites enables removing a constant device write that
	// repeats the previous write to the same device+logic. It changes the
	// observable write sequence, so it is off by default.
	RedundantDeviceWrites bool
	// PrivateStack means the program's user stack slots are not read by any
	// other program, so the optimizer may keep them in registers (registers
	// persist across ticks just like the stack). Single-chip programs default
	// to it; the `// icg: private-stack` / `// icg: shared-stack` pragma
	// overrides.
	PrivateStack bool
}

// UserStackUse is one explicit user access to the persistent stack
// (db.stack[addr], poke, get/put db). Slot is the constant address; Dynamic is
// set when the address is not a compile-time constant.
type UserStackUse struct {
	Slot    int
	Dynamic bool
	Pos     source.Pos
}

// BuildCFG recomputes predecessor and successor lists from terminators.
func (f *Function) BuildCFG() {
	for _, b := range f.Blocks {
		b.Preds = nil
		b.Succs = nil
	}
	byID := map[int]*Block{}
	for _, b := range f.Blocks {
		byID[b.ID] = b
	}
	// A ret (JmpRA) can return to any call site, so it may transfer control to
	// any call's return block. It can also jump to a block whose address was
	// stored into ra for a hand-rolled call (`ra = <label>; goto sub`).
	// Modelling both keeps values written by a callee live after the call.
	var returns []*Block
	for _, b := range f.Blocks {
		if b.Term != nil {
			b.Succs = append(b.Succs, b.Term.Successors()...)
		}
		if hr, ok := b.Term.(interface{ returnBlock() *Block }); ok {
			if r := hr.returnBlock(); r != nil {
				returns = append(returns, r)
			}
		}
		for _, ins := range b.Instrs {
			ss, ok := ins.(*StoreSpecial)
			if !ok || ss.Name != "ra" {
				continue
			}
			if c, ok := ss.Src.(*Const); ok {
				if id, ok := labelRefID(c.Raw); ok {
					if t := byID[id]; t != nil {
						returns = append(returns, t)
					}
				}
			}
		}
	}
	if len(returns) > 0 {
		for _, b := range f.Blocks {
			if _, ok := b.Term.(*JmpRA); ok {
				b.Succs = append(b.Succs, returns...)
			}
		}
	}
	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			s.Preds = append(s.Preds, b)
		}
	}
}

// LabelRefID exports labelRefID for the lowering pass.
func LabelRefID(raw string) (int, bool) { return labelRefID(raw) }

// labelRefID extracts the block id from a label-reference placeholder produced
// by LabelRef, reporting false for anything else.
func labelRefID(raw string) (int, bool) {
	if !strings.HasPrefix(raw, labelRefMark+"L") || !strings.HasSuffix(raw, labelRefMark) {
		return 0, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(raw, labelRefMark+"L"), labelRefMark)
	id, err := strconv.Atoi(body)
	if err != nil {
		return 0, false
	}
	return id, true
}

// ---------------------------------------------------------------------------
// Builder
// ---------------------------------------------------------------------------

type Builder struct {
	fn  *Function
	cur *Block
	// OnEmit / OnTerm, when set, are called for each appended instruction and
	// terminator. The lowerer uses them to record source positions.
	OnEmit func(Instr)
	OnTerm func(Term)
}

func NewBuilder(name string) *Builder {
	b := &Builder{fn: &Function{Name: name}}
	b.cur = b.fn.NewBlock()
	return b
}

func (b *Builder) Fn() *Function { return b.fn }

func (b *Builder) Cur() *Block { return b.cur }

func (b *Builder) SetBlock(blk *Block) { b.cur = blk }

func (b *Builder) NewBlock() *Block {
	return b.fn.NewBlock()
}

func (b *Builder) NewReg(name string) *Reg {
	return b.fn.NewReg(name)
}

// NewReg allocates a fresh virtual register in the function.
func (f *Function) NewReg(name string) *Reg {
	r := &Reg{ID: f.NumRegs, Name: name}
	f.NumRegs++
	return r
}

func (b *Builder) Const(v float64) *Const { return &Const{V: v} }

func (b *Builder) Emit(i Instr) {
	if b.OnEmit != nil {
		b.OnEmit(i)
	}
	b.cur.Instrs = append(b.cur.Instrs, i)
}

func (b *Builder) SetTerm(t Term) {
	if b.cur.Term != nil {
		return
	}
	if b.OnTerm != nil {
		b.OnTerm(t)
	}
	b.cur.Term = t
}

// NewFunctionBlock appends a block to the function.
func (f *Function) NewBlock() *Block {
	b := &Block{ID: f.numBlocks}
	f.numBlocks++
	f.Blocks = append(f.Blocks, b)
	if f.Entry == nil {
		f.Entry = b
	}
	return b
}

// RemoveBlock removes b from the function's block list. It does not update any
// terminator that references b; callers must redirect those first.
func (f *Function) RemoveBlock(b *Block) {
	for i, x := range f.Blocks {
		if x == b {
			f.Blocks = append(f.Blocks[:i], f.Blocks[i+1:]...)
			return
		}
	}
}
