package tick_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ic10go/internal/tick"
	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

// TestJumpTableIdiomAnalyzed pins P1 from docs/fast-statemachine.md: the
// verified codegen jump-table idiom (bounds check + `add/jr` + run of `j`
// entries) is recognised, so the analyzer reports an honest per-tick cost
// instead of the old conservative `EXCEEDS 129` false alarm. The recognized
// bound must not undercut the measured dynamic worst (10 instructions/tick,
// `ic10c tick --run 40` on the same build).
func TestJumpTableIdiomAnalyzed(t *testing.T) {
	src, err := os.ReadFile("../../testdata/bench/fast/var12_1.icg")
	if err != nil {
		t.Skip(err)
	}
	code, diags, err := ic10.CompileWithOptions("jt.icg", src, ic10.Options{JumpTable: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if !strings.Contains(code, "jr ") {
		t.Fatalf("expected a jump table build:\n%s", code)
	}
	rep, err := tick.Analyze(code, tick.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	worst := 0
	for _, seg := range rep.Segments {
		if seg.Cost > worst {
			worst = seg.Cost
		}
		if seg.Exceeds {
			t.Errorf("segment L%d still reported as exceeding:\n%s", seg.Start, rep)
		}
	}
	if rep.Indirect {
		t.Errorf("table build still flagged indirect:\n%s", rep)
	}
	if worst > 14 {
		// dispatch (bounds + integer/NaN guard + add/jr) + entry + body + back jump
		t.Errorf("worst tick %d above the expected honest bound:\n%s", worst, rep)
	}
	if worst < 8 {
		t.Errorf("worst tick %d implausibly low (underestimate?):\n%s", worst, rep)
	}
}

// TestJumpTableUnprovenStaysConservative: a `jr rX` without the provable
// bounds idiom must keep the old widened/indirect treatment — the analyzer
// stays an upper bound, never a quiet underestimate.
func TestJumpTableUnprovenStaysConservative(t *testing.T) {
	const unproven = `
l r2 d0 Setting
add r2 r2 1
jr r2
j 7
s d0 On 1
j 8
s d0 On 2
hcf
`
	rep, err := tick.Analyze(unproven, tick.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Indirect {
		t.Errorf("unproven jr must stay indirect:\n%s", rep)
	}
}

// TestJumpTableHoledNotRecognized: a label line inside the entry run breaks
// the raw-line adjacency the game's relative `jr` depends on; the idiom must
// then not be recognized (conservative path).
func TestJumpTableHoledNotRecognized(t *testing.T) {
	const holed = `
l r2 d0 Setting
sltz r1 r2
sgt r0 r2 2
or r0 r1 r0
bnez r0 10
add r2 r2 1
jr r2
j 11
lbl:
s d0 On 1
s d0 On 2
`
	rep, err := tick.Analyze(holed, tick.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Indirect {
		t.Errorf("table with a label hole must not be recognized:\n%s", rep)
	}
}

// TestAnalyzeIsDeterministic pins a bug where detectTrips scanned a loop body in
// Go's randomised map order and returned the first matching exit branch it
// happened to see, so the same input reported different trip counts -- and
// therefore a different worst-case tick -- on different runs. Under --fast that
// reached the user: the candidate scorer consumes this analysis, so one source
// compiled to two different binaries across runs. The compiled output of
// sugar.icg exposes it (nested counting loops whose exit branch is ambiguous).
func TestAnalyzeIsDeterministic(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "programs", "sugar.icg"))
	if err != nil {
		t.Skipf("corpus file: %v", err)
	}
	code, diags, err := ic10.Compile("sugar.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	var first string
	for i := 0; i < 30; i++ {
		rep, err := tick.Analyze(code, 128)
		if err != nil {
			t.Fatalf("analyze: %v", err)
		}
		b, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if i == 0 {
			first = string(b)
			continue
		}
		if string(b) != first {
			t.Fatalf("run %d differs from run 0:\n%s\n%s", i, first, b)
		}
	}
}

// TestFindInitIsDeterministic pins the other half of the same bug family as
// TestAnalyzeIsDeterministic. preds() returned a slice in map order, and findInit
// returns the first write of the induction register it meets, so a loop header
// reached from two blocks that each write that register with a different
// constant reported a different trip count per run -- and a different worst-case
// tick. Measured before the fix: 12 runs gave trips=7 ten times, trips=5 twice.
// Here A (line 3) and B (line 5) both write r2 and both reach the header, so the
// BFS level that reaches them decides, unless preds() is ordered.
func TestFindInitIsDeterministic(t *testing.T) {
	const src = "yield\n" +
		"l r0 d1 Setting\n" +
		"bgt r0 0 5\n" + // -> B
		"move r2 5\n" + // A: i = 5
		"j 7\n" + // A -> header
		"move r2 7\n" + // B: i = 7
		"j 7\n" + // B -> header
		"bge r2 12 11\n" + // header: exit when i >= 12
		"s d0 Setting r2\n" +
		"add r2 r2 1\n" +
		"j 7\n" + // latch
		"j 0\n"
	var first string
	for i := 0; i < 30; i++ {
		rep, err := tick.Analyze(src, 128)
		if err != nil {
			t.Fatalf("analyze: %v", err)
		}
		b, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if i == 0 {
			first = string(b)
			continue
		}
		if string(b) != first {
			t.Fatalf("run %d differs from run 0:\n%s\n%s", i, first, b)
		}
	}
}

// TestJumpTableAdversarialGateStaysConservative uses a table-shaped sequence
// whose `or` does not combine the sltz/sgt outputs, so bounds are unproven. The
// analyzer must keep it indirect and report an upper bound >= the measured
// worst-case tick cost.
func TestJumpTableAdversarialGateStaysConservative(t *testing.T) {
	const src = `l r2 d0 Setting
sltz r1 r2
sgt r0 r2 2
or r0 r3 r4
bnez r0 11
add r2 r2 1
jr r2
j 10
j 11
j 12
s d1 Setting 1
yield
j 0
`
	rep, err := tick.Analyze(src, tick.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Indirect {
		t.Fatalf("an adversarial gate that does not combine the sltz/sgt outputs must stay indirect:\n%s", rep)
	}
	worst := 0
	for _, seg := range rep.Segments {
		if seg.Cost > worst {
			worst = seg.Cost
		}
	}
	// Measure the actual worst instructions/tick with a preprogrammed input.
	m := vm.New()
	m.Set("d0", "Setting", 0)
	if err := m.Load(src); err != nil {
		t.Fatal(err)
	}
	counter := &lineCounter{}
	m.Trace = counter
	actual := 0
	for i := 0; i < 8; i++ {
		counter.n = 0
		if err := m.RunTicks(1); err != nil {
			t.Fatal(err)
		}
		if counter.n > actual {
			actual = counter.n
		}
	}
	if worst < actual {
		t.Fatalf("static worst-case %d is below measured max %d instructions/tick:\n%s", worst, actual, rep)
	}
}

type lineCounter struct{ n int }

func (c *lineCounter) Write(p []byte) (int, error) {
	c.n += strings.Count(string(p), "\n")
	return len(p), nil
}
