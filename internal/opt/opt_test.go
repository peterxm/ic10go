package opt

import (
	"testing"

	"ic10go/internal/ir"
)

func TestGlobalCSEAcrossBlocks(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("b")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Temperature"})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Temperature"})
	t1 := b.NewReg("t1")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t1, A: a, B: c})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{t1}})

	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: endB})

	b.SetBlock(thenB)
	t2 := b.NewReg("t2")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t2, A: a, B: c})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{t2}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !globalCSE(fn) {
		t.Fatal("globalCSE made no change")
	}
	ins := fn.Blocks[1].Instrs[0]
	as, ok := ins.(*ir.Assign)
	if !ok {
		t.Fatalf("then block first instr = %T, want *ir.Assign", ins)
	}
	if as.Dst != t2 || as.Src != ir.Value(t1) {
		t.Errorf("reuse = %v = %v, want t2 = t1", as.Dst, as.Src)
	}
}

func TestCSEInvalidatedOnRedefinition(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("b")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Temperature"})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Temperature"})
	t1 := b.NewReg("t1")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t1, A: a, B: c})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{t1}})
	// Redefine t1, then recompute a+b: it must not reuse the stale t1.
	b.Emit(&ir.Assign{Dst: t1, Src: &ir.Const{V: 5}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{t1}})
	t2 := b.NewReg("t2")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t2, A: a, B: c})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{t2}})
	b.SetTerm(&ir.Ret{})

	globalCSE(b.Fn())
	var found ir.Instr
	for _, ins := range b.Fn().Blocks[0].Instrs {
		if d := ir.DefOf(ins); d == t2 {
			found = ins
		}
	}
	if _, ok := found.(*ir.Bin); !ok {
		t.Errorf("stale CSE: t2 defined by %T, want *ir.Bin", found)
	}
}

// TestGlobalCSESelfLoopRedefinedOperand checks that an expression is not reused
// across a loop back edge when one of its operands is redefined each iteration
// (e.g. a device load feeding an arithmetic expression in a label/goto loop).
func TestGlobalCSESelfLoopRedefinedOperand(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("b")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "PositionX"})
	b.Emit(&ir.Bin{Op: ir.Sub, Dst: c, A: a, B: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d0", Logic: "Horizontal", Src: c})
	b.SetTerm(&ir.Goto{Target: b.Fn().Blocks[0]})

	if globalCSE(b.Fn()) {
		t.Error("globalCSE reused an expression whose operand was redefined in a loop")
	}
}

func TestRedundantGetCSE(t *testing.T) {
	b := ir.NewBuilder("f")
	idx := b.NewReg("idx")
	b.Emit(&ir.Load{Dst: idx, Dev: "d0", Logic: "Setting"})
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	c := b.NewReg("c")
	b.Emit(&ir.Builtin{Name: "get", Dst: c, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a, c}})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if !redundantLoads(fn) {
		t.Fatal("redundantLoads made no change")
	}
	if _, ok := fn.Blocks[0].Instrs[2].(*ir.Assign); !ok {
		t.Fatalf("second get = %T, want *ir.Assign", fn.Blocks[0].Instrs[2])
	}
}

func TestStoreToLoadForwarding(t *testing.T) {
	b := ir.NewBuilder("f")
	idx := b.NewReg("idx")
	b.Emit(&ir.Load{Dst: idx, Dev: "d0", Logic: "Setting"})
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, idx, &ir.Const{V: 99}}})
	c := b.NewReg("c")
	b.Emit(&ir.Builtin{Name: "get", Dst: c, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a, c}})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if !redundantLoads(fn) {
		t.Fatal("expected store-to-load forwarding")
	}
	as, ok := fn.Blocks[0].Instrs[3].(*ir.Assign)
	if !ok {
		t.Fatalf("second get = %T, want *ir.Assign", fn.Blocks[0].Instrs[3])
	}
	if _, isConst := as.Src.(*ir.Const); !isConst {
		t.Fatalf("forwarded value = %T, want *ir.Const (the stored value)", as.Src)
	}
}

func TestRedundantGetInvalidatedByIndexRedef(t *testing.T) {
	b := ir.NewBuilder("f")
	idx := b.NewReg("idx")
	b.Emit(&ir.Load{Dst: idx, Dev: "d0", Logic: "Setting"})
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	b.Emit(&ir.Assign{Dst: idx, Src: &ir.Const{V: 3}})
	c := b.NewReg("c")
	b.Emit(&ir.Builtin{Name: "get", Dst: c, Args: []ir.Value{&ir.Device{Name: "db"}, idx}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a, c}})
	b.SetTerm(&ir.Ret{})
	if redundantLoads(b.Fn()) {
		t.Fatal("redundantLoads merged a get across an index redefinition")
	}
}

func TestGlobalCSELoadAcrossBlocks(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "Temperature"})
	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: endB})

	b.SetBlock(thenB)
	a2 := b.NewReg("a2")
	b.Emit(&ir.Load{Dst: a2, Dev: "d1", Logic: "Temperature"})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a2}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !globalCSE(fn) {
		t.Fatal("globalCSE did not CSE a load available from a dominating block")
	}
	if _, ok := fn.Blocks[1].Instrs[0].(*ir.Assign); !ok {
		t.Fatalf("load in dominated block = %T, want *ir.Assign", fn.Blocks[1].Instrs[0])
	}
}

func TestGlobalCSELoadInvalidatedByWrite(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "Temperature"})
	b.Emit(&ir.Store{Dev: "d1", Logic: "On", Src: &ir.Const{V: 1}})
	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: endB})

	b.SetBlock(thenB)
	a2 := b.NewReg("a2")
	b.Emit(&ir.Load{Dst: a2, Dev: "d1", Logic: "Temperature"})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a2}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})

	if globalCSE(b.Fn()) {
		t.Fatal("globalCSE reused a load across a write to the same device")
	}
}

func TestGlobalCSELoadInvalidatedByYield(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "Temperature"})
	b.Emit(&ir.Builtin{Name: "yield"})
	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: endB})

	b.SetBlock(thenB)
	a2 := b.NewReg("a2")
	b.Emit(&ir.Load{Dst: a2, Dev: "d1", Logic: "Temperature"})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a2}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})

	if globalCSE(b.Fn()) {
		t.Fatal("globalCSE reused a load across a yield")
	}
}

func TestStackGetSurvivesOtherSlotPut(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 6}, &ir.Const{V: 9}}})
	c := b.NewReg("c")
	b.Emit(&ir.Builtin{Name: "get", Dst: c, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a, c}})
	b.SetTerm(&ir.Ret{})
	if !redundantLoads(b.Fn()) {
		t.Fatal("a write to another slot must not invalidate the get")
	}
	if _, ok := b.Fn().Blocks[0].Instrs[2].(*ir.Assign); !ok {
		t.Fatalf("second get = %T, want *ir.Assign", b.Fn().Blocks[0].Instrs[2])
	}
}

func TestStackGetInvalidatedBySameSlotPut(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 9}}})
	c := b.NewReg("c")
	b.Emit(&ir.Builtin{Name: "get", Dst: c, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a, c}})
	b.SetTerm(&ir.Ret{})
	if !redundantLoads(b.Fn()) {
		t.Fatal("expected store-to-load forwarding of the same slot")
	}
	as, ok := b.Fn().Blocks[0].Instrs[2].(*ir.Assign)
	if !ok {
		t.Fatalf("second get = %T, want *ir.Assign", b.Fn().Blocks[0].Instrs[2])
	}
	if _, isConst := as.Src.(*ir.Const); !isConst {
		t.Fatalf("forwarded value = %T, want the stored constant", as.Src)
	}
}

func TestGlobalCSEStackLoadSurvivesYield(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Builtin{Name: "get", Dst: a, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "yield"})
	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: endB})

	b.SetBlock(thenB)
	a2 := b.NewReg("a2")
	b.Emit(&ir.Builtin{Name: "get", Dst: a2, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{a2}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})

	if !globalCSE(b.Fn()) {
		t.Fatal("a stack load only this program writes survives a yield")
	}
	if _, ok := b.Fn().Blocks[1].Instrs[0].(*ir.Assign); !ok {
		t.Fatalf("load after yield = %T, want *ir.Assign", b.Fn().Blocks[1].Instrs[0])
	}
}

func TestDeadStackStore(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 1}}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 2}}})
	b.SetTerm(&ir.Ret{})
	// A shared chip stack is observable at every tick boundary, so an
	// overwritten store may not be dropped.
	if deadStores(b.Fn()) {
		t.Fatal("a shared stack must keep its stores")
	}
	if n := len(b.Fn().Blocks[0].Instrs); n != 2 {
		t.Fatalf("instrs = %d, want 2", n)
	}
}

func TestDeadStackStoreKeptWhenRead(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 1}}})
	b.Emit(&ir.Builtin{Name: "get", Dst: b.NewReg("x"), Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 2}}})
	b.SetTerm(&ir.Ret{})
	if deadStores(b.Fn()) {
		t.Fatal("a read between the stores keeps both live")
	}
}

func TestDeadStackStoreKeptAcrossYield(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 1}}})
	b.Emit(&ir.Builtin{Name: "yield"})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 2}}})
	b.SetTerm(&ir.Ret{})
	if deadStores(b.Fn()) {
		t.Fatal("a yield between the stores keeps both live")
	}
}

func TestMergeTails(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: elseB})

	b.SetBlock(thenB)
	b.Emit(&ir.Store{Dev: "d2", Logic: "On", Src: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "On", Src: &ir.Const{V: 1}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(elseB)
	b.Emit(&ir.Store{Dev: "d2", Logic: "On", Src: &ir.Const{V: 0}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "On", Src: &ir.Const{V: 1}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})
	if !mergeTails(b.Fn()) {
		t.Fatal("mergeTails did not factor the shared suffix")
	}
}

func TestMergeTailsColored(t *testing.T) {
	// Two branches whose tails differ only in virtual registers that map to
	// the same physical register; the coloured merge should factor them.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: elseB})

	t1 := b.NewReg("t1")
	b.SetBlock(thenB)
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t1, A: a, B: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t1})
	b.SetTerm(&ir.Jmp{Target: endB})

	t2 := b.NewReg("t2")
	b.SetBlock(elseB)
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t2, A: a, B: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t2})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})
	colors := map[*ir.Reg]int{a: 0, t1: 1, t2: 1}
	if !MergeTailsColored(b.Fn(), colors) {
		t.Fatal("coloured tail merge did not factor the shared suffix")
	}
}

// renamedBranches builds a function with two branches whose tails are
// structurally identical but define t1 and t2 (coloured differently). When
// liveOutT1 is set, t1 is read after the branch, making it live-out.
func renamedBranches(liveOutT1 bool) (*ir.Function, map[*ir.Reg]int) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: elseB})

	t1 := b.NewReg("t1")
	b.SetBlock(thenB)
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t1, A: a, B: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t1})
	b.SetTerm(&ir.Jmp{Target: endB})

	t2 := b.NewReg("t2")
	b.SetBlock(elseB)
	b.Emit(&ir.Bin{Op: ir.Add, Dst: t2, A: a, B: &ir.Const{V: 1}})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t2})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	if liveOutT1 {
		b.Emit(&ir.Store{Dev: "d4", Logic: "Setting", Src: t1})
	}
	b.SetTerm(&ir.Ret{})
	return b.Fn(), map[*ir.Reg]int{a: 0, t1: 1, t2: 2}
}

func TestMergeTailsRenamed(t *testing.T) {
	// The tails differ only in t1/t2, which are dead after the branch, so the
	// renaming-aware merge may factor them.
	fn, colors := renamedBranches(false)
	if !MergeTailsRenamed(fn, colors) {
		t.Fatal("renamed tail merge did not factor the shared suffix")
	}
}

func TestMergeTailsRenamedKeepsLiveOut(t *testing.T) {
	// t1 is read after the branch: the shared body (which writes t1) would
	// clobber it on the else path, so the merge must be rejected.
	fn, colors := renamedBranches(true)
	if MergeTailsRenamed(fn, colors) {
		t.Fatal("renamed tail merge clobbered a live-out register")
	}
}

func TestMergeTailsRenamedKeepsLiveThrough(t *testing.T) {
	// a is live-in and live-out on the else path, where the suffix does not
	// write it. The shared body (then) writes a register of the same colour,
	// which would clobber a. A real allocator would not give t1 a's colour here
	// (their ranges overlap), but the guard must reject the renaming anyway.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	b.Emit(&ir.Load{Dst: a, Dev: "d5", Logic: "Setting"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: elseB})

	t1 := b.NewReg("t1")
	b.SetBlock(thenB)
	b.Emit(&ir.Load{Dst: t1, Dev: "d0", Logic: "Setting"})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t1})
	b.SetTerm(&ir.Jmp{Target: endB})

	t2 := b.NewReg("t2")
	b.SetBlock(elseB)
	b.Emit(&ir.Load{Dst: t2, Dev: "d0", Logic: "Setting"})
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: t2})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.Emit(&ir.Store{Dev: "d4", Logic: "Setting", Src: a})
	b.SetTerm(&ir.Ret{})
	if MergeTailsRenamed(b.Fn(), map[*ir.Reg]int{a: 0, t1: 0, t2: 1}) {
		t.Fatal("renamed tail merge clobbered a live-through register")
	}
}

func TestMergeTailsRenamedKeepsLiveIn(t *testing.T) {
	// The two tails read different registers (a vs c) before defining
	// anything, so the shared body would read the wrong value.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("c")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Setting"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: a, Then: thenB, Else: elseB})

	b.SetBlock(thenB)
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: a})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(elseB)
	b.Emit(&ir.Store{Dev: "d3", Logic: "Setting", Src: c})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})
	if MergeTailsRenamed(b.Fn(), map[*ir.Reg]int{a: 0, c: 1}) {
		t.Fatal("renamed tail merge merged different live-in registers")
	}
}

func TestCommutativeCSE(t *testing.T) {
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("b")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Setting"})
	x := b.NewReg("x")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: x, A: a, B: c})
	y := b.NewReg("y")
	b.Emit(&ir.Bin{Op: ir.Add, Dst: y, A: c, B: a})
	b.Emit(&ir.Builtin{Name: "sleep", Args: []ir.Value{x, y}})
	b.SetTerm(&ir.Ret{})
	if !globalCSE(b.Fn()) {
		t.Fatal("globalCSE did not merge a+b and b+a")
	}
}

func TestDeadStackStoreCrossBlock(t *testing.T) {
	b := ir.NewBuilder("f")
	c := b.NewReg("c")
	b.Emit(&ir.Load{Dst: c, Dev: "d0", Logic: "On"})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	joinB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: c, Then: thenB, Else: elseB})
	b.SetBlock(thenB)
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 1}}})
	b.SetTerm(&ir.Jmp{Target: joinB})
	b.SetBlock(elseB)
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 2}}})
	b.SetTerm(&ir.Jmp{Target: joinB})
	b.SetBlock(joinB)
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 3}}})
	b.SetTerm(&ir.Ret{})
	// A shared chip stack is observable at every tick boundary, so none of
	// these stores may be dropped even though the join overwrites the slot.
	if deadStores(b.Fn()) {
		t.Fatal("a shared stack must keep its stores")
	}
	if n := len(b.Fn().Blocks[1].Instrs); n != 1 {
		t.Fatalf("then block instrs = %d, want 1", n)
	}
	if n := len(b.Fn().Blocks[3].Instrs); n != 1 {
		t.Fatalf("join block instrs = %d, want 1", n)
	}
}

func TestFuseBranches(t *testing.T) {
	b := ir.NewBuilder("f")
	cmp := b.NewReg("c")
	b.Emit(&ir.Cmp{Cond: ir.Eq, Dst: cmp, A: &ir.Const{V: 1}, B: &ir.Const{V: 1}})
	thenB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: cmp, Then: thenB, Else: endB})
	b.SetBlock(thenB)
	b.SetTerm(&ir.Jmp{Target: endB})
	b.SetBlock(endB)
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if !fuseBranches(fn) {
		t.Fatal("fuseBranches made no change")
	}
	br := fn.Blocks[0].Term.(*ir.Br)
	if br.Cond != ir.Eq {
		t.Errorf("branch cond = %v, want Eq", br.Cond)
	}
	if n := len(fn.Blocks[0].Instrs); n != 0 {
		t.Errorf("cmp not removed: %d instrs left", n)
	}
}

func TestEliminatePushPop(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "push", Args: []ir.Value{&ir.Const{V: 5}}})
	x := b.NewReg("x")
	b.Emit(&ir.Builtin{Name: "pop", Dst: x})
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: x})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	fn.PrivateStack = true
	if !eliminatePushPop(fn) {
		t.Fatal("eliminatePushPop made no change")
	}
	// The push is gone and the pop became an assignment of the pushed value.
	for _, ins := range fn.Blocks[0].Instrs {
		if bi, ok := ins.(*ir.Builtin); ok && (bi.Name == "push" || bi.Name == "pop") {
			t.Fatalf("%s survived", bi.Name)
		}
	}
	if as, ok := fn.Blocks[0].Instrs[0].(*ir.Assign); !ok {
		t.Fatalf("first = %T, want *ir.Assign", fn.Blocks[0].Instrs[0])
	} else if c, ok := as.Src.(*ir.Const); !ok || c.V != 5 {
		t.Fatalf("forwarded value = %v, want 5", as.Src)
	}
}

func TestPromoteUserStack(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}, &ir.Const{V: 5}}})
	x := b.NewReg("x")
	b.Emit(&ir.Builtin{Name: "get", Dst: x, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}}})
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: x})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	fn.PrivateStack = true
	fn.UserLimit = 128
	if !promoteUserStack(fn) {
		t.Fatal("promoteUserStack made no change")
	}
	for _, ins := range fn.Blocks[0].Instrs {
		if bi, ok := ins.(*ir.Builtin); ok && (bi.Name == "get" || bi.Name == "put") {
			t.Fatalf("stack access survived: %v", bi.Name)
		}
	}
}

func TestPromoteUserStackShared(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}, &ir.Const{V: 5}}})
	b.Emit(&ir.Builtin{Name: "get", Dst: b.NewReg("x"), Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}}})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	fn.UserLimit = 128 // PrivateStack false
	if promoteUserStack(fn) {
		t.Fatal("shared stack must not be promoted")
	}
}

func TestDeadStoreRelaxedOnPrivateStack(t *testing.T) {
	b := ir.NewBuilder("f")
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 1}}})
	b.Emit(&ir.Builtin{Name: "yield"})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 5}, &ir.Const{V: 2}}})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	fn.PrivateStack = true
	if !deadStores(fn) {
		t.Fatal("a private stack store overwritten after a yield is dead")
	}
}

func TestRedundantDeviceStores(t *testing.T) {
	build := func() *ir.Function {
		b := ir.NewBuilder("f")
		b.Emit(&ir.Store{Dev: "d0", Logic: "On", Src: &ir.Const{V: 0}})
		b.Emit(&ir.Store{Dev: "d1", Logic: "On", Src: &ir.Const{V: 0}})
		b.Emit(&ir.Store{Dev: "d0", Logic: "On", Src: &ir.Const{V: 0}})
		b.SetTerm(&ir.Ret{})
		return b.Fn()
	}
	// Off by default.
	fn := build()
	if redundantDeviceStores(fn) {
		t.Fatal("redundant device stores must be opt-in")
	}
	fn = build()
	fn.RedundantDeviceWrites = true
	if !redundantDeviceStores(fn) {
		t.Fatal("expected the repeated write to be removed")
	}
	if n := len(fn.Blocks[0].Instrs); n != 2 {
		t.Fatalf("instrs = %d, want 2", n)
	}
}

// findSelect returns the single select in fn, failing the test otherwise.
func findSelect(t *testing.T, fn *ir.Function) *ir.Select {
	t.Helper()
	var found *ir.Select
	for _, b := range fn.Blocks {
		for _, in := range b.Instrs {
			if s, ok := in.(*ir.Select); ok {
				if found != nil {
					t.Fatal("more than one select")
				}
				found = s
			}
		}
	}
	if found == nil {
		t.Fatal("no select produced")
	}
	return found
}

func TestSelectConvertCopyChain(t *testing.T) {
	// then: t = a; dst = t   else: dst = 20  ->  select dst a 20. The copy
	// chain must be resolved so the select reads a directly.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("c")
	dst := b.NewReg("dst")
	tmp := b.NewReg("tmp")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "Setting"})
	b.Emit(&ir.Assign{Dst: c, Src: &ir.Const{V: 1}})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: c, Then: thenB, Else: elseB})

	b.SetBlock(thenB)
	b.Emit(&ir.Assign{Dst: tmp, Src: a})
	b.Emit(&ir.Assign{Dst: dst, Src: tmp})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(elseB)
	b.Emit(&ir.Assign{Dst: dst, Src: &ir.Const{V: 20}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: dst})
	b.SetTerm(&ir.Ret{})

	if !selectConvert(b.Fn()) {
		t.Fatal("selectConvert did not fold the copy chain")
	}
	sel := findSelect(t, b.Fn())
	if sel.Dst != dst || !sameValue(sel.Then, a) || !sameValue(sel.Else, &ir.Const{V: 20}) {
		t.Fatalf("select = %+v, want dst = a ? a : 20", sel)
	}
}

func TestSelectConvertPassthroughBranch(t *testing.T) {
	// then: (empty)   else: dst = 20  ->  select dst dst 20. An empty branch
	// passes the merge destination through unchanged.
	b := ir.NewBuilder("f")
	c := b.NewReg("c")
	dst := b.NewReg("dst")
	b.Emit(&ir.Assign{Dst: c, Src: &ir.Const{V: 1}})
	b.Emit(&ir.Assign{Dst: dst, Src: &ir.Const{V: 0}})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: c, Then: thenB, Else: elseB})

	b.SetBlock(thenB)
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(elseB)
	b.Emit(&ir.Assign{Dst: dst, Src: &ir.Const{V: 20}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: dst})
	b.SetTerm(&ir.Ret{})

	if !selectConvert(b.Fn()) {
		t.Fatal("selectConvert did not fold the passthrough branch")
	}
	sel := findSelect(t, b.Fn())
	if !sameValue(sel.Then, dst) || !sameValue(sel.Else, &ir.Const{V: 20}) {
		t.Fatalf("select = %+v, want dst = dst ? dst : 20", sel)
	}
}

func TestSelectConvertKeepsLiveIntermediate(t *testing.T) {
	// The intermediate t is read after the branch, so dropping the copy chain
	// would leave that read undefined: the diamond must stay.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("c")
	dst := b.NewReg("dst")
	tmp := b.NewReg("tmp")
	b.Emit(&ir.Load{Dst: a, Dev: "d1", Logic: "Setting"})
	b.Emit(&ir.Assign{Dst: c, Src: &ir.Const{V: 1}})
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	endB := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: c, Then: thenB, Else: elseB})

	b.SetBlock(thenB)
	b.Emit(&ir.Assign{Dst: tmp, Src: a})
	b.Emit(&ir.Assign{Dst: dst, Src: tmp})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(elseB)
	b.Emit(&ir.Assign{Dst: dst, Src: &ir.Const{V: 20}})
	b.SetTerm(&ir.Jmp{Target: endB})

	b.SetBlock(endB)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: dst})
	b.Emit(&ir.Store{Dev: "d2", Logic: "Setting", Src: tmp}) // keeps tmp live
	b.SetTerm(&ir.Ret{})

	if selectConvert(b.Fn()) {
		t.Fatal("selectConvert must keep a chain whose intermediate is still live")
	}
}

func TestConstBranchOnVariable(t *testing.T) {
	// `a := 1; if a < 5 { ... }` must fold: constant propagation has to reach
	// the branch terminator, not just instruction operands.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	b.Emit(&ir.Assign{Dst: a, Src: &ir.Const{V: 1}})
	b.SetTerm(&ir.Br{Cond: ir.Lt, A: a, B: &ir.Const{V: 5}, Then: thenB, Else: elseB})
	b.SetBlock(thenB)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: &ir.Const{V: 1}})
	b.SetTerm(&ir.Ret{})
	b.SetBlock(elseB)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: &ir.Const{V: 2}})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if err := Optimize(fn); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	for _, blk := range fn.Blocks {
		if br, ok := blk.Term.(*ir.Br); ok {
			t.Fatalf("constant branch not folded: %+v", br)
		}
	}
}

func TestConstBranchKeepsNonConstant(t *testing.T) {
	// The condition reads a device, so it is not constant and the branch stays.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "On"})
	b.SetTerm(&ir.Br{Cond: ir.Lt, A: a, B: &ir.Const{V: 5}, Then: thenB, Else: elseB})
	b.SetBlock(thenB)
	b.SetTerm(&ir.Ret{})
	b.SetBlock(elseB)
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if err := Optimize(fn); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	found := false
	for _, blk := range fn.Blocks {
		if _, ok := blk.Term.(*ir.Br); ok {
			found = true
		}
	}
	if !found {
		t.Fatal("non-constant branch was folded away")
	}
}

func TestConstPropAcrossLoop(t *testing.T) {
	// A constant defined before a loop must fold into a use inside the loop: the
	// must-analysis has to start from TOP so a not-yet-computed back edge does
	// not erase the fact.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	body := b.NewBlock()
	b.Emit(&ir.Assign{Dst: a, Src: &ir.Const{V: 5}})
	b.SetTerm(&ir.Jmp{Target: body})
	b.SetBlock(body)
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: a})
	b.SetTerm(&ir.Jmp{Target: body})
	fn := b.Fn()
	if err := Optimize(fn); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if st, ok := ins.(*ir.Store); ok {
				if _, isConst := st.Src.(*ir.Const); isConst {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("constant not propagated into the loop body's store")
	}
}

func TestFuseBranchThroughCopy(t *testing.T) {
	// The lowerer materialises a comparison then copies it to the variable
	// (`t = a < b; x = t; if x`); the branch fuses through that copy.
	b := ir.NewBuilder("f")
	a := b.NewReg("a")
	c := b.NewReg("cmp")
	x := b.NewReg("x")
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "On"})
	b.Emit(&ir.Cmp{Cond: ir.Lt, Dst: c, A: a, B: &ir.Const{V: 5}})
	b.Emit(&ir.Assign{Dst: x, Src: c})
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: x, Then: thenB, Else: elseB})
	b.SetBlock(thenB)
	b.SetTerm(&ir.Ret{})
	b.SetBlock(elseB)
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if err := Optimize(fn); err != nil {
		t.Fatal(err)
	}
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if _, isCmp := ins.(*ir.Cmp); isCmp {
				t.Fatalf("comparison not folded into the branch through the copy")
			}
		}
	}
}

func TestFuseIsSetValueBranch(t *testing.T) {
	// `t = isSet(d0); x = t; if x` becomes a BrSet (bdse/bdns).
	b := ir.NewBuilder("f")
	c := b.NewReg("t")
	x := b.NewReg("x")
	thenB := b.NewBlock()
	elseB := b.NewBlock()
	b.Emit(&ir.Builtin{Name: "isSet", Dst: c, Args: []ir.Value{&ir.Device{Name: "d0"}}})
	b.Emit(&ir.Assign{Dst: x, Src: c})
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: x, Then: thenB, Else: elseB})
	b.SetBlock(thenB)
	b.SetTerm(&ir.Ret{})
	b.SetBlock(elseB)
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	if err := Optimize(fn); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, blk := range fn.Blocks {
		if _, ok := blk.Term.(*ir.BrSet); ok {
			found = true
		}
	}
	if !found {
		t.Fatalf("isSet value branch not fused to BrSet")
	}
}

func TestThreadBranchesBackEdge(t *testing.T) {
	b := ir.NewBuilder("f")
	cond := b.NewReg("c")
	b.Emit(&ir.Load{Dst: cond, Dev: "d0", Logic: "Setting"})
	head := b.NewBlock()
	skip := b.NewBlock()
	empty := b.NewBlock()
	// if cond { goto <empty> } else { skip }
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: cond, Then: empty, Else: skip})
	// The empty block is exactly what `if cond { goto L }` lowers to.
	b.SetBlock(empty)
	b.SetTerm(&ir.Jmp{Target: head})
	b.SetBlock(head)
	b.Emit(&ir.Builtin{Name: "yield"})
	b.SetTerm(&ir.Jmp{Target: skip})
	b.SetBlock(skip)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !threadBranches(fn) {
		t.Fatal("threadBranches made no change")
	}
	br, ok := fn.Blocks[0].Term.(*ir.Br)
	if !ok {
		t.Fatalf("entry term = %T, want *ir.Br", fn.Blocks[0].Term)
	}
	if br.Then != head {
		t.Errorf("br.Then = %v, want the loop head %v", br.Then, head)
	}
}

func TestThreadBranchesKeepsNonEmptyTarget(t *testing.T) {
	b := ir.NewBuilder("f")
	cond := b.NewReg("c")
	b.Emit(&ir.Load{Dst: cond, Dev: "d0", Logic: "Setting"})
	target := b.NewBlock()
	skip := b.NewBlock()
	b.SetTerm(&ir.Br{Cond: ir.NonZero, A: cond, Then: target, Else: skip})
	b.SetBlock(target)
	b.Emit(&ir.Builtin{Name: "yield"})
	b.SetTerm(&ir.Jmp{Target: skip})
	b.SetBlock(skip)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if threadBranches(fn) {
		t.Error("threadBranches changed a branch whose target has instructions")
	}
}

func TestFoldBranchesFoldsDeviceSet(t *testing.T) {
	b := ir.NewBuilder("f")
	target := b.NewBlock()
	b.SetTerm(&ir.BrSet{Dev: "d0", Set: true, Then: target, Else: target})
	b.SetBlock(target)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !foldBranches(fn) {
		t.Fatal("foldBranches made no change")
	}
	if _, ok := fn.Blocks[0].Term.(*ir.Jmp); !ok {
		t.Fatalf("entry term = %T, want *ir.Jmp (both paths go to the same block)", fn.Blocks[0].Term)
	}
}

func TestFoldBranchesFoldsDeviceValidity(t *testing.T) {
	b := ir.NewBuilder("f")
	target := b.NewBlock()
	b.SetTerm(&ir.BrValid{Dev: "d0", Logic: "On", Valid: target, Invalid: target})
	b.SetBlock(target)
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !foldBranches(fn) {
		t.Fatal("foldBranches made no change")
	}
	if _, ok := fn.Blocks[0].Term.(*ir.Jmp); !ok {
		t.Fatalf("entry term = %T, want *ir.Jmp", fn.Blocks[0].Term)
	}
}

func TestSelectMinMaxFoldsDeviceOperands(t *testing.T) {
	b := ir.NewBuilder("f")
	a, c := b.NewReg("a"), b.NewReg("b")
	cond, dst := b.NewReg("t"), b.NewReg("x")
	b.Emit(&ir.Load{Dst: a, Dev: "d0", Logic: "Setting"})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Setting"})
	b.Emit(&ir.Cmp{Cond: ir.Lt, Dst: cond, A: a, B: c})
	b.Emit(&ir.Select{Dst: dst, Cond: cond, Then: a, Else: c})
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if !selectMinMax(fn) {
		t.Fatal("selectMinMax made no change")
	}
	bin, ok := fn.Blocks[0].Instrs[3].(*ir.Bin)
	if !ok {
		t.Fatalf("instr = %T, want *ir.Bin", fn.Blocks[0].Instrs[3])
	}
	if bin.Op != ir.Min || bin.A != ir.Value(a) || bin.B != ir.Value(c) {
		t.Errorf("folded to %v %v %v, want min a b", bin.Op, bin.A, bin.B)
	}
}

func TestSelectMinMaxKeepsNaNOperands(t *testing.T) {
	b := ir.NewBuilder("f")
	a, c := b.NewReg("a"), b.NewReg("b")
	cond, dst := b.NewReg("t"), b.NewReg("x")
	// min/max propagate NaN; `slt` is false for NaN and the select picks Else.
	b.Emit(&ir.Assign{Dst: a, Src: &ir.Const{Special: "nan"}})
	b.Emit(&ir.Load{Dst: c, Dev: "d1", Logic: "Setting"})
	b.Emit(&ir.Cmp{Cond: ir.Lt, Dst: cond, A: a, B: c})
	b.Emit(&ir.Select{Dst: dst, Cond: cond, Then: a, Else: c})
	b.SetTerm(&ir.Ret{})

	fn := b.Fn()
	if selectMinMax(fn) {
		t.Error("a NaN operand must keep the comparison+select form")
	}
	if _, ok := fn.Blocks[0].Instrs[3].(*ir.Select); !ok {
		t.Errorf("instr = %T, want the select kept", fn.Blocks[0].Instrs[3])
	}
}

// A promoted slot read before any write must get an explicit zero definition on
// entry instead of relying on registers starting at zero (registers persist).
func TestPromoteUserStackReadBeforeWriteInitializes(t *testing.T) {
	b := ir.NewBuilder("f")
	x := b.NewReg("x")
	b.Emit(&ir.Builtin{Name: "get", Dst: x, Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}}})
	b.Emit(&ir.Builtin{Name: "put", Args: []ir.Value{&ir.Device{Name: "db"}, &ir.Const{V: 0}, &ir.Const{V: 5}}})
	b.Emit(&ir.Store{Dev: "d0", Logic: "Setting", Src: x})
	b.SetTerm(&ir.Ret{})
	fn := b.Fn()
	fn.PrivateStack = true
	fn.UserLimit = 128
	origEntry := fn.Entry
	if !promoteUserStack(fn) {
		t.Fatal("promoteUserStack made no change")
	}
	if len(fn.Params) != 0 {
		t.Fatalf("params = %v, want no synthetic slotinit param", fn.Params)
	}
	if fn.Entry == origEntry || len(fn.Entry.Instrs) != 1 {
		t.Fatalf("want a fresh prologue with one zero definition, got entry=%v instrs=%v", fn.Entry == origEntry, fn.Entry.Instrs)
	}
	as, ok := fn.Entry.Instrs[0].(*ir.Assign)
	if !ok {
		t.Fatalf("prologue instr = %T, want *ir.Assign", fn.Entry.Instrs[0])
	}
	if c, ok := as.Src.(*ir.Const); !ok || c.V != 0 {
		t.Fatalf("prologue init = %v, want 0", as.Src)
	}
	if j, ok := fn.Entry.Term.(*ir.Jmp); !ok || j.Target != origEntry {
		t.Fatalf("prologue term = %v, want jump to original entry", fn.Entry.Term)
	}
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if bi, ok := ins.(*ir.Builtin); ok && (bi.Name == "get" || bi.Name == "put") {
				t.Fatalf("stack access survived: %v", bi.Name)
			}
		}
	}
	if err := ir.Verify(fn); err != nil {
		t.Fatalf("verify: %v", err)
	}
}
