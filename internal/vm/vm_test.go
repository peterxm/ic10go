package vm

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func run(t *testing.T, src string, steps int) *Machine {
	t.Helper()
	m := New()
	if err := m.Load(src); err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := m.Run(steps); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	return m
}

func TestArithmetic(t *testing.T) {
	m := run(t, "move r0 2\nadd r1 r0 3\nmul r2 r1 4\ns d0 Setting r2", 10)
	if got := m.Get("d0", "Setting"); got != 20 {
		t.Errorf("Setting = %v, want 20", got)
	}
}

// TestSlotByReferenceId checks ls/ss resolve a device-id register: IC10
// `ls r? rN i slt` / `ss rN i slt r?` address a device by ReferenceId, exactly
// like `l`/`s`. Before this the operand went through devName (which only knows
// drN), so a register resolved to a phantom device named "rN".
func TestSlotByReferenceId(t *testing.T) {
	m := New()
	m.Device("d1").Values["ReferenceId"] = 77
	m.SetSlot("d1", 2, "Occupied", 1)
	if err := m.Load("move r1 77\nls r0 r1 2 Occupied\nmove r2 9\nss r1 2 Quantity r2"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(20); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := m.Regs[0]; got != 1 {
		t.Errorf("ls by ReferenceId read Occupied = %v, want 1", got)
	}
	if got := m.GetSlot("d1", 2, "Quantity"); got != 9 {
		t.Errorf("ss by ReferenceId wrote Quantity = %v, want 9", got)
	}
}

func TestLabelLoop(t *testing.T) {
	src := "move r0 0\nmove r1 0\nL:\nadd r1 r1 r0\nadd r0 r0 1\nblt r0 5 L\ns d0 Setting r1"
	m := run(t, src, 100)
	if got := m.Get("d0", "Setting"); got != 10 {
		t.Errorf("sum = %v, want 10", got)
	}
}

func TestAbsJumpTargets(t *testing.T) {
	// r0 != 0 so beqz does not jump; fall through to line 2.
	src := "move r0 1\nbeqz r0 3\nmove r1 99\ns d0 Setting r1"
	m := run(t, src, 10)
	if got := m.Get("d0", "Setting"); got != 99 {
		t.Errorf("Setting = %v, want 99", got)
	}

	// r0 == 0 so beqz jumps over line 2.
	src = "move r0 0\nbeqz r0 3\nmove r1 99\ns d0 Setting r1"
	m = run(t, src, 10)
	if got := m.Get("d0", "Setting"); got != 0 {
		t.Errorf("Setting = %v, want 0", got)
	}
}

// TestRunTicks checks the chip-tick model: a tick ends at yield/sleep, or after
// the per-tick instruction budget (the game's 128) when the program never
// yields.
func TestRunTicks(t *testing.T) {
	yielding := New()
	if err := yielding.Load("move r0 0\nL:\nadd r0 r0 1\nyield\nblt r0 3 L"); err != nil {
		t.Fatal(err)
	}
	if err := yielding.RunTicks(3); err != nil {
		t.Fatal(err)
	}
	if yielding.Ticks != 3 || yielding.Regs[0] != 3 {
		t.Errorf("yielding loop: Ticks=%d r0=%v, want 3/3", yielding.Ticks, yielding.Regs[0])
	}

	spin := New()
	if err := spin.Load("move r0 0\nL:\nadd r0 r0 1\nj L"); err != nil {
		t.Fatal(err)
	}
	if err := spin.RunTicks(1); err != nil {
		t.Fatal(err)
	}
	if spin.Regs[0] >= DefaultTickLimit || spin.Regs[0] < DefaultTickLimit/4 {
		t.Errorf("non-yielding ran %v instructions in one tick, want about %d", spin.Regs[0], DefaultTickLimit)
	}
	if spin.Ticks != 1 {
		t.Errorf("non-yielding tick count = %d, want 1 (even without a yield)", spin.Ticks)
	}
	if err := spin.RunTicks(2); err != nil {
		t.Fatal(err)
	}
	if spin.Ticks != 3 {
		t.Errorf("after 3 budget-limited ticks Ticks = %d, want 3", spin.Ticks)
	}

	small := New()
	small.TickLimit = 16
	if err := small.Load("move r0 0\nL:\nadd r0 r0 1\nj L"); err != nil {
		t.Fatal(err)
	}
	if err := small.RunTicks(1); err != nil {
		t.Fatal(err)
	}
	if small.Regs[0] >= 16 {
		t.Errorf("TickLimit=16 ran %v instructions", small.Regs[0])
	}
}

// TestOnRead checks the read hook fires for logic and slot reads.
func TestOnRead(t *testing.T) {
	m := New()
	m.Set("d1", "Setting", 5)
	m.SetSlot("d1", 0, "Occupied", 1)
	var reads []string
	m.OnRead = func(dev, logic string) { reads = append(reads, dev+"."+logic) }
	if err := m.Load("l r0 d1 Setting\nls r1 d1 0 Occupied"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(10); err != nil && err != ErrStepLimit {
		t.Fatal(err)
	}
	want := "d1.Setting,d1.Occupied"
	if got := strings.Join(reads, ","); got != want {
		t.Errorf("reads = %q, want %q", got, want)
	}
}

// TestWorldRunTicks checks the lockstep world advances the same number of ticks
// on every chip, including budget-limited chips without a yield.
func TestWorldRunTicks(t *testing.T) {
	w := NewWorld()
	a, b := w.AddChip(), w.AddChip()
	for _, m := range []*Machine{a, b} {
		if err := m.Load("L:\nyield\nj L"); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.RunTicks(4); err != nil {
		t.Fatal(err)
	}
	if a.Ticks != 4 || b.Ticks != 4 {
		t.Errorf("ticks = %d/%d, want 4/4", a.Ticks, b.Ticks)
	}
	// A non-yielding chip also gets one tick per budget-limited pass.
	sp := w.AddChip()
	if err := sp.Load("L:\nadd r0 r0 1\nj L"); err != nil {
		t.Fatal(err)
	}
	if err := w.RunTicks(2); err != nil {
		t.Fatal(err)
	}
	if sp.Ticks != 2 {
		t.Errorf("non-yielding world chip Ticks = %d, want 2", sp.Ticks)
	}
}

// TestWorldRunTicksInterleavesInstructions verifies true tick-level lockstep:
// chips take turns one instruction at a time, not one full tick each.
func TestWorldRunTicksInterleavesInstructions(t *testing.T) {
	w := NewWorld()
	a, b := w.AddChip(), w.AddChip()
	if err := a.Load("s db:0 Channel0 1\ns db:0 Channel0 2\nyield\nj 0"); err != nil {
		t.Fatal(err)
	}
	if err := b.Load("l r0 db:0 Channel0\ns d0 First r0\nl r1 db:0 Channel0\ns d0 Second r1\nyield\nj 0"); err != nil {
		t.Fatal(err)
	}
	if err := w.RunTicks(1); err != nil {
		t.Fatal(err)
	}
	if got := w.Get("d0", "First"); got != 1 {
		t.Errorf("First = %v, want 1 (chip B's first instruction must see chip A's first write)", got)
	}
	if got := w.Get("d0", "Second"); got != 2 {
		t.Errorf("Second = %v, want 2 (chip B's third instruction must see chip A's second write)", got)
	}
	if a.Ticks != 1 || b.Ticks != 1 {
		t.Errorf("ticks = %d/%d, want 1/1", a.Ticks, b.Ticks)
	}
}

func TestStackOps(t *testing.T) {
	m := run(t, "push 3\npush 4\npop r0\npeek r1\ns d0 A r0\ns d1 B r1", 10)
	if m.Get("d0", "A") != 4 || m.Get("d1", "B") != 3 {
		t.Errorf("A=%v B=%v, want 4 and 3", m.Get("d0", "A"), m.Get("d1", "B"))
	}
}

func TestBatchAggregate(t *testing.T) {
	src := "lb r0 7 Charge 1\nlb r1 7 Charge 0\nlb r2 7 Charge 3\ns d0 Sum r0\ns d1 Avg r1\ns d2 Max r2"
	m := New()
	a := m.Device("a")
	a.Hash = 7
	a.Values["Charge"] = 2
	b := m.Device("b")
	b.Hash = 7
	b.Values["Charge"] = 4
	if err := m.Load(src); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(20); err != nil {
		t.Fatal(err)
	}
	if m.Get("d0", "Sum") != 6 || m.Get("d1", "Avg") != 3 || m.Get("d2", "Max") != 4 {
		t.Errorf("sum=%v avg=%v max=%v", m.Get("d0", "Sum"), m.Get("d1", "Avg"), m.Get("d2", "Max"))
	}
}

func TestEmptyBatchAverageIsNaN(t *testing.T) {
	m := run(t, "lb r0 99 Charge 0\ns d0 A r0", 10)
	if !math.IsNaN(m.Get("d0", "A")) {
		t.Errorf("empty average = %v, want NaN", m.Get("d0", "A"))
	}
}

func TestExtIns(t *testing.T) {
	m := run(t, "move r0 4660\next r1 r0 8 8\ns d0 A r1", 10)
	if got := m.Get("d0", "A"); got != 18 {
		t.Errorf("ext = %v, want 18", got)
	}
	m = run(t, "move r0 0\nins r0 171 8 8\ns d0 B r0", 10)
	if got := m.Get("d0", "B"); got != 171*256 {
		t.Errorf("ins = %v, want %v", got, 171*256)
	}
}

func runErr(t *testing.T, m *Machine, src string, steps int) error {
	t.Helper()
	if err := m.Load(src); err != nil {
		t.Fatalf("load: %v", err)
	}
	return m.Run(steps)
}

// TestNaNAndInfArithmetic pins f64 edge behaviour (the game and the emulator use
// f64): 1/0 = +Inf, -1/0 = -Inf, 0/0 = NaN, NaN propagates, and NaN compares
// unequal to everything.
func TestNaNAndInfArithmetic(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want float64
	}{
		{"div-by-zero", "div r0 1 0\ns d1 Setting r0", math.Inf(1)},
		{"neg-div-by-zero", "div r0 -1 0\ns d1 Setting r0", math.Inf(-1)},
		{"zero-over-zero", "div r0 0 0\ns d1 Setting r0", math.NaN()},
		{"mod-by-zero", "mod r0 5 0\ns d1 Setting r0", math.NaN()},
		{"nan-propagates", "div r0 0 0\nadd r0 r0 1\ns d1 Setting r0", math.NaN()},
		{"nan-is-not-zero", "div r0 0 0\nsnez r1 r0\ns d1 Setting r1", 1},
		{"nan-not-less", "div r0 0 0\nslt r1 r0 1\ns d1 Setting r1", 0},
		{"inf-mul", "mul r0 1e308 1e308\ns d1 Setting r0", math.Inf(1)},
		{"inf-minus-inf", "div r0 1 0\nsub r0 r0 r0\ns d1 Setting r0", math.NaN()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, tc.src, 10).Get("d1", "Setting")
			if math.IsNaN(tc.want) {
				if !math.IsNaN(got) {
					t.Errorf("= %v, want NaN", got)
				}
				return
			}
			if got != tc.want {
				t.Errorf("= %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStackBoundsError(t *testing.T) {
	cases := []struct {
		src  string
		want error
	}{
		{"poke 600 1", ErrStackOverflow},
		{"poke -1 1", ErrStackUnderflow},
		{"get r0 d0 600", ErrStackOverflow},
		{"put d0 -1 1", ErrStackUnderflow},
	}
	for _, c := range cases {
		if err := runErr(t, New(), c.src, 10); !errors.Is(err, c.want) {
			t.Errorf("%q: err = %v, want %v", c.src, err, c.want)
		}
	}
}

func TestOperandCountError(t *testing.T) {
	for _, src := range []string{"add r0 1", "move r0", "s d0"} {
		if err := runErr(t, New(), src, 10); !errors.Is(err, ErrOperandCount) {
			t.Errorf("%q: err = %v, want ErrOperandCount", src, err)
		}
	}
}

func TestRawConstants(t *testing.T) {
	m := run(t, "move r0 pi\nmove r1 deg2rad\nmove r2 rad2deg\nmove r3 epsilon\ns d0 A r0\ns d0 B r1\ns d0 C r2\ns d0 D r3", 20)
	if got := m.Get("d0", "A"); got != math.Pi {
		t.Errorf("pi = %v, want %v", got, math.Pi)
	}
	if got := m.Get("d0", "C"); got != 57.2957801818848 {
		t.Errorf("rad2deg = %v", got)
	}
}

func TestRandDeterministic(t *testing.T) {
	src := "rand r0\nrand r1\ns d0 A r0\ns d0 B r1"
	a := run(t, src, 10)
	b := run(t, src, 10)
	if a.Get("d0", "A") != b.Get("d0", "A") || a.Get("d0", "B") != b.Get("d0", "B") {
		t.Errorf("rand not deterministic: %v/%v vs %v/%v",
			a.Get("d0", "A"), a.Get("d0", "B"), b.Get("d0", "A"), b.Get("d0", "B"))
	}
	if v := a.Get("d0", "A"); v < 0 || v >= 1 {
		t.Errorf("rand = %v, want [0,1)", v)
	}
	c := New()
	c.SetSeed(123)
	if err := c.Load("rand r0\ns d0 A r0"); err != nil {
		t.Fatal(err)
	}
	_ = c.Run(10)
	if c.Get("d0", "A") == a.Get("d0", "A") {
		t.Errorf("different seeds produced the same value")
	}
}

func TestRmap(t *testing.T) {
	m := New()
	m.Reagents[111] = 222
	if err := m.Load("rmap r0 d0 111\ns d0 A r0"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(10); err != nil && err != ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "A"); got != 222 {
		t.Errorf("rmap = %v, want 222", got)
	}
}

func TestLineNumber(t *testing.T) {
	m := run(t, "move r0 0\nl r1 db LineNumber\ns d0 A r1", 10)
	if got := m.Get("d0", "A"); got != 1 {
		t.Errorf("LineNumber = %v, want 1 (the l instruction's line)", got)
	}
}

func TestStrictDevice(t *testing.T) {
	m := New()
	m.Strict = true
	if err := runErr(t, m, "l r0 d0 On", 10); !errors.Is(err, ErrDeviceNotFound) {
		t.Errorf("strict unset device err = %v, want ErrDeviceNotFound", err)
	}
	m2 := New()
	m2.Strict = true
	if err := runErr(t, m2, "ld r0 9999 On", 10); !errors.Is(err, ErrUnknownDeviceID) {
		t.Errorf("strict unknown id err = %v, want ErrUnknownDeviceID", err)
	}
	// Default (lenient) still reads 0 from an auto-created device.
	got := run(t, "l r0 d0 On\ns d0 A r0", 10).Get("d0", "A")
	if got != 0 {
		t.Errorf("lenient unset device = %v, want 0", got)
	}
}

func TestWorldChannelSharing(t *testing.T) {
	w := NewWorld()
	a := w.AddChip()
	b := w.AddChip()
	if err := a.Load("s db:0 Channel0 42\nj 0\n"); err != nil {
		t.Fatalf("load a: %v", err)
	}
	if err := b.Load("l r0 db:0 Channel0\ns d0 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load b: %v", err)
	}
	if err := w.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := w.Get("d0", "Setting"); got != 42 {
		t.Errorf("d0.Setting = %v, want 42 (channel not shared)", got)
	}
}

func TestWorldSeparateStacks(t *testing.T) {
	w := NewWorld()
	a := w.AddChip()
	b := w.AddChip()
	// Each chip pokes its own stack; the values must not collide.
	if err := a.Load("poke 0 111\nget r0 db 0\ns d0 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load a: %v", err)
	}
	if err := b.Load("poke 0 222\nget r0 db 0\ns d1 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load b: %v", err)
	}
	if err := w.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := w.Get("d0", "Setting"); got != 111 {
		t.Errorf("chip a stack = %v, want 111", got)
	}
	if got := w.Get("d1", "Setting"); got != 222 {
		t.Errorf("chip b stack = %v, want 222", got)
	}
}

func TestWorldWire(t *testing.T) {
	w := NewWorld()
	a := w.AddChip()
	b := w.AddChip()
	if err := a.Load("s db:0 Channel0 42\nj 0\n"); err != nil {
		t.Fatalf("load a: %v", err)
	}
	if err := b.Load("l r0 d2:1 Channel0\ns d0 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load b: %v", err)
	}
	w.Wire("db:0", "d2:1")
	if err := w.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := w.Get("d0", "Setting"); got != 42 {
		t.Errorf("d0.Setting = %v, want 42 (wired access points not shared)", got)
	}
}

func TestWorldIsolateUnwiredAccessPoints(t *testing.T) {
	isolated := NewWorld()
	isolated.IsolateUnwiredAccessPoints()
	a := isolated.AddChip()
	b := isolated.AddChip()
	if err := a.Load("s db:0 Channel0 42\nj 0\n"); err != nil {
		t.Fatalf("load a: %v", err)
	}
	if err := b.Load("l r0 db:0 Channel0\ns d0 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load b: %v", err)
	}
	if err := isolated.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := isolated.Get("d0", "Setting"); got == 42 {
		t.Errorf("unwired db:0 shared across chips with IsolateUnwiredAccessPoints: got %v", got)
	}

	// Explicitly wiring the access points shares them again.
	wired := NewWorld()
	wired.IsolateUnwiredAccessPoints()
	a = wired.AddChip()
	b = wired.AddChip()
	if err := a.Load("s db:0 Channel0 42\nj 0\n"); err != nil {
		t.Fatalf("load a: %v", err)
	}
	if err := b.Load("l r0 db:0 Channel0\ns d0 Setting r0\nj 0\n"); err != nil {
		t.Fatalf("load b: %v", err)
	}
	wired.Wire("db:0")
	if err := wired.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := wired.Get("d0", "Setting"); got != 42 {
		t.Errorf("explicitly wired db:0 = %v, want 42", got)
	}
}

func TestForwardAliasIsNotResolved(t *testing.T) {
	// IC10 aliases bind in source order: a use above its `alias` line does not
	// see it. Measured in game (0.2.6428.27798, 2026-10-18): the chip raises
	// IncorrectVariable. The VM is lenient and treats the name as a device, so
	// the write must not land on db.
	src := "s self Mode 1\nalias self db\n"
	m := run(t, src, 10)
	if got := m.Get("db", "Mode"); got == 1 {
		t.Errorf("db.Mode = 1; a forward alias must not resolve")
	}
}

func TestForwardDefineResolution(t *testing.T) {
	// Defines are position independent, unlike aliases: a use above
	// `define LIMIT 42` still substitutes (measured in game 2026-10-18). A
	// duplicate define is an ExtraDefine compile error, so there is no rebinding
	// to worry about.
	src := "move r0 LIMIT\ns d0 Setting r0\ndefine LIMIT 42\n"
	m := run(t, src, 10)
	if got := m.Get("d0", "Setting"); got != 42 {
		t.Errorf("d0.Setting = %v, want 42", got)
	}
}

// An indirect register operand may nest: each extra leading r dereferences
// again (r1 -> r2 -> r3 in the game's documentation).
func TestNestedIndirectRegister(t *testing.T) {
	m := New()
	if err := m.Load("move r1 2\nmove r2 3\nmove rrr1 4\ns db Setting r3\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(20); err != nil {
		t.Fatalf("run: %v", err)
	}
	if m.Regs[3] != 4 {
		t.Fatalf("rrr1 wrote r%v, want r3", m.Regs[3])
	}

	m = New()
	if err := m.Load("move r1 2\nmove r2 3\nmove r3 5\nmove rrrr1 7\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(20); err != nil {
		t.Fatalf("run: %v", err)
	}
	if m.Regs[5] != 7 {
		t.Fatalf("rrrr1 wrote r%v, want r5", m.Regs[5])
	}
}

// A pointer outside 0..15 is an error, as the game documents.
func TestIndirectRegisterOutOfRange(t *testing.T) {
	m := New()
	if err := m.Load("move r0 20\nmove rr0 5\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(20); err == nil {
		t.Fatal("expected an out-of-range pointer error")
	}
}

// A label used as a value is its line number, counting every source line
// (comments and blanks included). Verified against the game: with the label on
// the fourth line the chip stores 3.
func TestLabelAsValue(t *testing.T) {
	m := New()
	if err := m.Load("move r1 near\n# comment\n\nnear:\nyield\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(5); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if m.Regs[1] != 3 {
		t.Fatalf("r1 = %v, want 3 (the label's line number)", m.Regs[1])
	}
}

// TestReset pins the semantics the testbench relies on: the program restarts
// from its first line while registers keep their values. A scenario run calls
// this between cases so a phase-sensitive program always starts from the same
// PC; getting this wrong would make the rig's results drift from case to case.
func TestReset(t *testing.T) {
	m := New()
	if err := m.Load("add r0 r0 1\ns d0 Setting r0\nj 0"); err != nil {
		t.Fatalf("load: %v", err)
	}
	// Three instructions per iteration, so 30 steps is 10 iterations.
	if err := m.Run(30); err != nil && err != ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := m.Get("d0", "Setting"); got != 10 {
		t.Fatalf("Setting = %v, want 10", got)
	}
	m.Reset()
	if m.PC != 0 {
		t.Errorf("PC = %d after Reset, want 0", m.PC)
	}
	if m.Halted {
		t.Error("Reset must clear Halted")
	}
	// r0 survived the reset, so one more iteration takes it to 11 rather than
	// starting over from zero.
	if err := m.Run(3); err != nil && err != ErrStepLimit {
		t.Fatalf("rerun: %v", err)
	}
	if got := m.Get("d0", "Setting"); got != 11 {
		t.Errorf("after Reset: Setting = %v, want 11 (register preserved)", got)
	}
}

// TestAliasBindsAtPointOfUse pins the game's alias scoping, measured in game
// (2026-10-18): a use sees the binding in effect on its own line, so the write
// below goes through r0 even though `alias v r1` follows it.
func TestAliasBindsAtPointOfUse(t *testing.T) {
	m := New()
	m.Device("d0")
	if err := m.Load("alias v r0\nmove r0 111\nmove r1 222\ns d0 Setting v\nalias v r1\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(10); err != nil && err != ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Devices["d0"].Values["Setting"]; got != 111 {
		t.Errorf("Setting = %v, want 111 (the r0 binding in effect on that line)", got)
	}
}
