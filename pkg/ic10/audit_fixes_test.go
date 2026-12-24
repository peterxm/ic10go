package ic10_test

import (
	"strings"
	"testing"

	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

func TestAuditReagentKeyLoadKept(t *testing.T) {
	src := `func main() {
		key := d1.Setting
		d2.Setting = readReagent(d0, ReagentMode.Contents, key)
	}`
	m := runProgram(t, src, 100, func(m *vm.Machine) {
		m.Set("d1", "Setting", 123)
		m.Device("d0").Reagents[123] = 9
	})
	if got := m.Get("d2", "Setting"); got != 9 {
		t.Fatalf("reagent read = %v, want 9", got)
	}
}

func TestAuditScopesIsolated(t *testing.T) {
	wantsError(t, "func helper() num { return x }\nfunc main() { x := 42; d0.Setting = helper() }\n", "undefined")
	src := `const K = 10
func f() num { return K }
func main() {
	d0.Setting = f()
	K := 5
	d1.Setting = f()
}`
	m := runProgram(t, src, 100, nil)
	if a, b := m.Get("d0", "Setting"), m.Get("d1", "Setting"); a != 10 || b != 10 {
		t.Fatalf("shadowed local leaked into callee: d0=%v d1=%v, want 10/10", a, b)
	}
}

func TestAuditBreakCannotEscapeFunction(t *testing.T) {
	wantsError(t, "func stop() { break }\nfunc main() { stop() }\n", "break outside")
}

func TestAuditShortCircuitNumericTruthiness(t *testing.T) {
	src := `func main() {
		a := 0
		if d1.Setting && d2.Setting { a = 1 } else { a = 2 }
		b := 0
		if d2.Setting || d3.Setting { b = 3 } else { b = 4 }
		d0.Setting = a * 10 + b
	}`
	m := runProgram(t, src, 200, func(m *vm.Machine) {
		m.Set("d1", "Setting", -1)
		m.Set("d2", "Setting", 0)
		m.Set("d3", "Setting", -1)
	})
	if got := m.Get("d0", "Setting"); got != 23 {
		t.Fatalf("short-circuit result = %v, want 23", got)
	}
}

func TestAuditShortCircuitSideEffectPurity(t *testing.T) {
	src := `func touch() num { d0.Setting = 7; return 1 }
func side() num {
	var x = touch()
	return 1
}
func main() {
	a := 0
	c := a && side()
	d1.Setting = c
}`
	m := runProgram(t, src, 200, nil)
	if got := m.Get("d0", "Setting"); got != 0 {
		t.Fatalf("side-effecting function ran on short-circuited branch: d0=%v", got)
	}
}

func TestAuditRandNotPure(t *testing.T) {
	src := `func main() {
		x := rand()
		d0.Setting = rand()
	}`
	code := mustCompile(t, src)
	if n := strings.Count(code, "rand"); n != 2 {
		t.Fatalf("unused rand() was removed (%d rand instructions):\n%s", n, code)
	}
	src2 := `func main() {
		if d1.Setting > 0 && rand() < 2 { d2.Setting = 1 }
		d0.Setting = rand()
	}`
	code2 := mustCompile(t, src2)
	// The first rand must be inside the branch (after the branch on d1), not
	// evaluated before it.
	lines := strings.Split(strings.TrimSpace(code2), "\n")
	branchIdx, randIdx := -1, -1
	for i, ln := range lines {
		if branchIdx < 0 && (strings.HasPrefix(ln, "blez") || strings.HasPrefix(ln, "beqz") || strings.HasPrefix(ln, "bgtz")) && strings.Contains(ln, "r1") {
			branchIdx = i
		}
		if strings.HasPrefix(ln, "rand") {
			randIdx = i
			break
		}
	}
	if branchIdx < 0 || randIdx < branchIdx {
		t.Fatalf("rand evaluated before short-circuit branch:\n%s", code2)
	}
}

func TestAuditStoreForwardInvalidated(t *testing.T) {
	src := `func main() {
		x := d0.Setting
		put(d2, 0, x)
		x = 7
		d1.Setting = get(d2, 0)
	}`
	m := runProgram(t, src, 100, func(m *vm.Machine) { m.Set("d0", "Setting", 42) })
	if got := m.Get("d1", "Setting"); got != 42 {
		t.Fatalf("store-to-load forwarding survived redefinition: got %v, want 42", got)
	}
}

func TestAuditPushPopMutableValue(t *testing.T) {
	src := `func main() {
		x := d1.Setting
		push(x)
		x = d2.Setting
		y := pop()
		d0.Setting = y
	}`
	m := runProgram(t, src, 100, func(m *vm.Machine) {
		m.Set("d1", "Setting", 111)
		m.Set("d2", "Setting", 222)
	})
	if got := m.Get("d0", "Setting"); got != 111 {
		t.Fatalf("push forwarded reassigned value: got %v, want 111", got)
	}
}

func TestAuditDeadStoresDynamicGet(t *testing.T) {
	src := `func main() {
		put(db, 0, 42)
		idx := d1.Setting
		y := get(db, idx)
		d0.Setting = y
	}`
	m := runProgramOpts(t, src, ic10.Options{}, 100, func(m *vm.Machine) { m.Set("d1", "Setting", 0) })
	if got := m.Get("d0", "Setting"); got != 42 {
		t.Fatalf("dynamic stack read lost its store: got %v, want 42", got)
	}
}

func TestAuditTableSwitchTagGuards(t *testing.T) {
	src := `func main() {
		x := d1.Setting
		y := 99
		switch x table {
		case 0: y = 10
		case 1: y = 20
		case 2: y = 30
		}
		d0.Setting = y
	}`
	res, diags, err := ic10.CompileResult("t.icg", []byte(src), ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	m := vm.New()
	for _, chunk := range res.Loaders {
		if err := m.Load(chunk); err != nil {
			t.Fatal(err)
		}
		if err := m.Run(strings.Count(chunk, "\n") + 1); err != nil && err != vm.ErrStepLimit {
			t.Fatal(err)
		}
	}
	m.Set("d1", "Setting", 1.5)
	if err := m.Load(res.Code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(100); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 99 {
		t.Fatalf("fractional table tag wrote %v, want 99", got)
	}
	srcNaN := `func main() {
		x := 0 / 0
		y := 99
		switch x { case 0..2: y = 10 }
		d0.Setting = y
	}`
	m2 := runProgramOpts(t, srcNaN, ic10.Options{NaNSafe: true}, 100, nil)
	if got := m2.Get("d0", "Setting"); got != 99 {
		t.Fatalf("NaN matched a range case: got %v, want 99", got)
	}
	wantsError(t, `func main() {
		x := 2
		y := 0
		switch x table {
		case 0: y = 10
		case 2: y = 20
		case 2: y = 30
		}
		d0.Setting = y
	}`, "duplicate")
}

func TestAuditRangeBoundSnapshot(t *testing.T) {
	src := `func main() {
		n := 3
		c := 0
		for i := range n {
			c++
			n = 0
		}
		d0.Setting = c
	}`
	m := runProgram(t, src, 200, nil)
	if got := m.Get("d0", "Setting"); got != 3 {
		t.Fatalf("range bound re-evaluated: got %v, want 3", got)
	}
}

func TestAuditCompoundLHSOnce(t *testing.T) {
	src := `func idx() num { d0.Setting = d0.Setting + 1; return 0 }
func main() {
	d1.stack[0] = 5
	d1.stack[idx()] += 2
	d3.Setting = d1.stack[0]
}`
	m := runProgram(t, src, 200, nil)
	if got := m.Get("d0", "Setting"); got != 1 {
		t.Fatalf("LHS index evaluated %v times, want once", got)
	}
	if got := m.Get("d3", "Setting"); got != 7 {
		t.Fatalf("stack value = %v, want 7", got)
	}
}

func TestAuditComputedJumpKeepsCode(t *testing.T) {
	src := `func main() {
		x := 3
		jump(x)
		label L:
		d0.Setting = 42
	}`
	code := mustCompile(t, src)
	if !strings.Contains(code, "d0 Setting 42") {
		t.Fatalf("block after computed jump was dropped:\n%s", code)
	}
}

func TestAuditRedundantDeviceWritesIndex(t *testing.T) {
	src := `func main() {
		d0.On = 0
		d0.On = 0
		d1.On = 0
		d0.Setting = 0
		d1.On = 1
	}`
	code, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{RedundantDeviceWrites: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if !strings.Contains(code, "s d0 Setting 0") {
		t.Fatalf("unrelated write was deleted:\n%s", code)
	}
}

func TestAuditEnvFalseDisables(t *testing.T) {
	t.Setenv("IC10C_DYNAMIC_STACK", "0")
	_, diags, err := ic10.Compile("t.icg", []byte("func main() { poke(200, 1) }\n"))
	if err == nil && !diags.HasErrors() {
		t.Fatal("IC10C_DYNAMIC_STACK=0 still enabled dynamic stack")
	}
}

func TestAuditSetupOrderPreserved(t *testing.T) {
	src := `data T = [10]
func main() {
	var x = d0.Setting
	d0.Setting = 1
	for { yield(); d1.Setting = x }
}`
	res, diags, err := ic10.CompileResult("t.ig", []byte(src), ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if strings.Contains(res.Loader, "s d0 Setting 1") {
		t.Fatalf("pre-loop write was hoisted ahead of the earlier runtime read:\nloader:\n%s\nruntime:\n%s", res.Loader, res.Code)
	}
}

func TestAuditPlainAssignTargetOrder(t *testing.T) {
	src := `func lhsidx() num { d0.Setting = d0.Setting * 10 + 1; return 0 }
func rhsval() num { d0.Setting = d0.Setting * 10 + 2; return 7 }
func main() {
	d1.stack[0] = 0
	d1.stack[lhsidx()] = rhsval()
	d2.Setting = d0.Setting
}`
	m := runProgram(t, src, 300, nil)
	if got := m.Get("d2", "Setting"); got != 12 {
		t.Fatalf("target index evaluated after RHS: got %v, want 12", got)
	}
}

func TestAuditPushPopStackAlias(t *testing.T) {
	src := `func main() {
		push(5)
		y := get(db, 0)
		x := pop()
		d0.Setting = y * 100 + x
	}`
	m := runProgram(t, src, 100, nil)
	if got := m.Get("d0", "Setting"); got != 505 {
		t.Fatalf("push/pop elimination ignored absolute stack alias: got %v, want 505", got)
	}
}

func TestAuditMem2RegPopStalePath(t *testing.T) {
	src := `func main() {
		c := d1.Setting
		if c != 0 {
			put(db, 0, 5)
		}
		sp = 1
		x := pop()
		d0.Setting = x
	}`
	m := runProgram(t, src, 100, func(m *vm.Machine) { m.Set("d1", "Setting", 1) })
	if got := m.Get("d0", "Setting"); got != 5 {
		t.Fatalf("mem2reg pop read stale slot: got %v, want 5", got)
	}
}

func TestAuditSetupKeepsInLoopBuiltinRead(t *testing.T) {
	src := `func main() {
		for {
			s := isSet(d0)
			d1.Setting = s
			d0.On = 1
			yield()
		}
	}`
	res, diags, err := ic10.CompileResult("t.icg", []byte(src), ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if strings.Contains(res.Loader, "s d0 On 1") {
		t.Fatalf("write to a device read via isSet in loop was hoisted:\nloader:\n%s", res.Loader)
	}
}

func TestAuditSizeMatchesBuildLines(t *testing.T) {
	src := `// icg: dispatch=tree
func main() {
	x := d0.Setting
	y := 0
	switch x {
	case 0: y = 1
	case 1: y = 2
	case 2: y = 3
	case 3: y = 4
	case 4: y = 5
	case 5: y = 6
	}
	d1.Setting = y
}`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	rep, err := ic10.Size("t.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Count(strings.TrimRight(code, "\n"), "\n") + 1
	if rep.Total != want {
		t.Fatalf("Size reports %d lines, build has %d:\n%s", rep.Total, want, code)
	}
}

// TestAuditMem2RegReadBeforeWriteInit preloads every register with a stale value
// (registers persist in the game) while the chip stack starts zero. A promoted
// stack slot read before its first write must still observe 0.
func TestAuditMem2RegReadBeforeWriteInit(t *testing.T) {
	src := `func main() {
		x := db.stack[0]
		if d1.Setting > 0 {
			db.stack[0] = 5
		}
		d0.Setting = x
		for { yield(); d2.Setting = db.stack[0] }
	}`
	m := runProgramOpts(t, src, ic10.Options{}, 50, func(m *vm.Machine) {
		for i := range m.Regs {
			m.Regs[i] = 77 // stale register contents across programs/ticks
		}
		for i := range m.Stack {
			m.Stack[i] = 0 // the persistent stack starts zero
		}
		m.Set("d1", "Setting", 1)
	})
	if got := m.Get("d0", "Setting"); got != 0 {
		t.Fatalf("read-before-write promoted slot = %v, want 0 (stale register leaked)", got)
	}
	if got := m.Get("d2", "Setting"); got != 5 {
		t.Fatalf("promoted slot after write = %v, want 5", got)
	}
}
