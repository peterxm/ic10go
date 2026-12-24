package ic10_test

import (
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ic10go/internal/diag"
	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

var update = flag.Bool("update", false, "update golden files")

func TestGolden(t *testing.T) {
	programs, err := filepath.Glob("../../testdata/programs/*.icg")
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) == 0 {
		t.Fatal("no test programs found")
	}
	for _, p := range programs {
		name := strings.TrimSuffix(filepath.Base(p), ".icg")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			code, diags, err := ic10.Compile(p, src)
			if diags.HasErrors() {
				t.Fatalf("compile errors: %v", diags.Diags)
			}
			if err != nil {
				t.Fatal(err)
			}
			golden := filepath.Join("../../testdata/golden", name+".ic")
			if *update {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(code), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("missing golden file (run: go test ./pkg/ic10 -update): %v", err)
			}
			if code != string(want) {
				t.Errorf("output mismatch\n--- got ---\n%s\n--- want ---\n%s", code, want)
			}
		})
	}
}

func TestHashIsSignedInt32(t *testing.T) {
	code, diags, err := ic10.Compile("test.icg", []byte(`func main() { d0.Setting = hash("StructureBattery") }`))
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	if !strings.Contains(code, "-400115994") {
		t.Errorf("hash() should emit the signed int32 form, got:\n%s", code)
	}
}

func TestNoMain(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("const A = 1\n"))
	if !diags.HasErrors() {
		t.Fatal("expected an error for a missing main function")
	}
}

func TestRecursionRejected(t *testing.T) {
	src := []byte("func f() num { return f() }\nfunc main() { d0.On = f() }\n")
	_, diags, _ := ic10.Compile("test.icg", src)
	if !diags.HasErrors() {
		t.Fatal("expected recursion to be rejected")
	}
}

func TestModSignFollowsDivisor(t *testing.T) {
	code, diags, err := ic10.Compile("test.icg", []byte("func main() { d0.Setting = -7 % 3 }\n"))
	if diags.HasErrors() || err != nil {
		t.Fatalf("diags=%v err=%v", diags.Diags, err)
	}
	if code != "s d0 Setting 2\n" {
		t.Errorf("got %q, want %q", code, "s d0 Setting 2\n")
	}
}

func TestMainWithParamsRejected(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("func main(x num) { d0.On = x }\n"))
	if !diags.HasErrors() {
		t.Fatal("expected main with parameters to be rejected")
	}
}

func TestUndefinedLabelRejected(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("func main() { goto nope; d0.On = 1 }\n"))
	if !diags.HasErrors() {
		t.Fatal("expected an undefined label error")
	}
}

func TestDuplicateLabelRejected(t *testing.T) {
	src := "func main() { label a:; d0.On = 1; label a:; d0.Open = 1 }\n"
	_, diags, _ := ic10.Compile("test.icg", []byte(src))
	if !diags.HasErrors() {
		t.Fatal("expected a duplicate label error")
	}
}

func TestConstHashAndStr(t *testing.T) {
	code := mustCompile(t, "const H = hash(\"StructureBattery\")\nconst M = str(\"Ready!\")\nfunc main() { d0.Setting = H; d1.Setting = M }\n")
	if !strings.Contains(code, "s d0 Setting ") {
		t.Errorf("const hash not folded:\n%s", code)
	}
	if !strings.Contains(code, `STR("Ready!")`) {
		t.Errorf("const str not emitted:\n%s", code)
	}
}

func TestJumpBuiltin(t *testing.T) {
	code := mustCompile(t, "func main() { x := 3\n jump(x)\n d0.On = 1 }\n")
	if !strings.Contains(code, "j r") {
		t.Errorf("computed jump not emitted:\n%s", code)
	}
}

func TestDynamicLogicType(t *testing.T) {
	code := mustCompile(t, "func main() { lt := 3\n d0.Setting = read(d1, lt)\n write(d1, lt, 1) }\n")
	if !strings.Contains(code, "l r") || !strings.Contains(code, " d1 r") {
		t.Errorf("dynamic read not emitted:\n%s", code)
	}
	if !strings.Contains(code, "s d1 r") {
		t.Errorf("dynamic write not emitted:\n%s", code)
	}
}

// TestLogicOperandBareName checks the emitted IC10 uses the bare member name for
// a logic-type operand: the game rejects `LogicType.X` there (it is valid only
// in a value / pure-data position).
func TestLogicOperandBareName(t *testing.T) {
	src := `func main() {
    r0 := readById(7, LogicType.Activate)
    writeById(7, LogicType.On, r0)
    r1 := readDev(2, LogicType.Open)
    writeDev(2, LogicType.Lock, r1)
}`
	code := mustCompile(t, src)
	if strings.Contains(code, "LogicType.") {
		t.Errorf("logic-type operand must be the bare name, got:\n%s", code)
	}
	for _, name := range []string{"Activate", "On", "Open", "Lock"} {
		if !strings.Contains(code, name) {
			t.Errorf("missing bare logic name %q in:\n%s", name, code)
		}
	}
	// read/write with a constant LogicType.X also emit the bare name without
	// materialising the enum into a register.
	val := mustCompile(t, "func main() { d0.Setting = read(d1, LogicType.Temperature)\n write(d1, LogicType.On, 1) }")
	if strings.Contains(val, "LogicType.") {
		t.Errorf("read/write logic-type operand must be the bare name, got:\n%s", val)
	}
	if !strings.Contains(val, "l r") || !strings.Contains(val, "d1 Temperature") {
		t.Errorf("constant read missing bare Temperature:\n%s", val)
	}
	if !strings.Contains(val, "s d1 On 1") {
		t.Errorf("constant write missing bare On:\n%s", val)
	}
}

func TestStableInsOrder(t *testing.T) {
	src := []byte("func main() { x := ins(1, 8, 8)\n d0.Setting = x }\n")
	code, diags, err := ic10.Compile("t.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(code, "ins r0 1 8 8") {
		t.Errorf("documented ins order not emitted:\n%s", code)
	}
	stable, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{StableInsOrder: true})
	if diags.HasErrors() || err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stable, "ins r0 8 8 1") {
		t.Errorf("stable ins order not emitted:\n%s", stable)
	}
}

func TestDeviceValidityBranch(t *testing.T) {
	code := mustCompile(t, "func main() { if !isLoadValid(d0, \"Temperature\") { d1.On = 0 } else { d1.On = 1 } }\n")
	if !strings.Contains(code, "bdnvl d0 Temperature") {
		t.Errorf("bdnvl not emitted:\n%s", code)
	}
	code = mustCompile(t, "func main() { if isStoreValid(d0, \"On\") { d1.On = 1 } }\n")
	if !strings.Contains(code, "bdnvs d0 On") {
		t.Errorf("bdnvs not emitted:\n%s", code)
	}
}

func TestLoopWithoutYieldWarns(t *testing.T) {
	cases := []struct {
		name string
		src  string
		warn bool
	}{
		{"unbounded", "func main() { for { d0.On = 1 } }", true},
		{"explicit-yield", "func main() { for { yield(); d0.On = 1 } }", false},
		{"sleep", "func main() { for { sleep(1); d0.On = 1 } }", false},
		{"bounded", "func main() { for i := 0; i < 3; i++ { d0.On = 1 } }", false},
		{"helper-yields", "func step() { yield(); d0.On = 1 }\nfunc main() { for { step() } }", false},
		// A break (or return) bounds the loop, so it no longer warns: this is
		// the decompiler's `for { ...; if cond { break } }` shape.
		{"break-bounded", "func main() { for { d0.On = 1\n if d0.Setting > 0 { break } } }", false},
		{"return-bounded", "func main() { for { if d0.Setting > 0 { return }\n d0.On = 1 } }", false},
		// A break in a nested loop does not leave the outer loop.
		{"nested-break", "func main() { for { for { break }\n d0.On = 1 } }", true},
		// A goto to an outer label leaves the loop (the structurer emits this);
		// a goto to an inner label stays inside it.
		{"goto-out", "func main() { for { if d0.Setting > 0 { goto done }\n d0.On = 1 }\n label done:\n d0.On = 0 }", false},
		{"goto-inner", "func main() { for { label again:\n d0.On = 1\n goto again } }", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, diags, err := ic10.Compile("t.icg", []byte(tc.src))
			if err != nil || diags.HasErrors() {
				t.Fatalf("compile: %v %v", diags.Diags, err)
			}
			got := false
			for _, d := range diags.Diags {
				if d.Code == "loop-without-yield" {
					got = true
				}
			}
			if got != tc.warn {
				t.Fatalf("loop-without-yield = %v, want %v (diags=%+v)", got, tc.warn, diags.Diags)
			}
		})
	}
}

// A loop that can run more than the per-tick instruction budget between yields
// gets a tick-budget warning when Options.WarnTickBudget is set (the chip
// resumes mid-loop), but still compiles. It is off by default.
func TestTickBudgetWarning(t *testing.T) {
	cases := []struct {
		name string
		src  string
		warn bool
	}{
		{"over", "func main() {\n    for {\n        yield()\n        c := 0\n        for i := 0; i < 200; i++ {\n            c += d0.Temperature\n        }\n        d1.Setting = c\n    }\n}\n", true},
		{"fits", "func main() {\n    for {\n        yield()\n        d1.Setting = d0.Temperature\n    }\n}\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, diags, err := ic10.CompileWithOptions("t.icg", []byte(tc.src), ic10.Options{WarnTickBudget: true})
			if err != nil || diags.HasErrors() {
				t.Fatalf("compile: %v %v", diags.Diags, err)
			}
			got := false
			for _, d := range diags.Diags {
				if d.Code == "tick-budget" {
					got = true
				}
			}
			if got != tc.warn {
				t.Fatalf("tick-budget = %v, want %v (diags=%+v)", got, tc.warn, diags.Diags)
			}
			// Off by default: a plain Compile must not run the analysis.
			if _, def, _ := ic10.Compile("t.icg", []byte(tc.src)); len(def.Diags) != 0 {
				t.Fatalf("default Compile produced diagnostics: %+v", def.Diags)
			}
		})
	}
}

func TestUnknownLogicTypeWarns(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("func main() { d0.Temperatur = 1 }\n"))
	if diags.HasErrors() {
		t.Fatal("a typo should warn, not error")
	}
	if len(diags.Diags) == 0 {
		t.Fatal("expected a warning for an unknown logic type")
	}
	if !strings.Contains(diags.Diags[0].Msg, "unknown logic type") {
		t.Errorf("unexpected diagnostic: %s", diags.Diags[0].Msg)
	}
	if !strings.Contains(diags.Diags[0].Msg, `did you mean "Temperature"?`) {
		t.Errorf("warning should suggest the right spelling: %s", diags.Diags[0].Msg)
	}
}

// TestUnknownSlotTypeSuggestion checks a typo in a slot property names the
// right spelling.
func TestUnknownSlotTypeSuggestion(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("func main() { x := d0.slot[0].Quantit\n d1.Setting = x }\n"))
	if diags.HasErrors() {
		t.Fatal("a typo should warn, not error")
	}
	if len(diags.Diags) == 0 || !strings.Contains(diags.Diags[0].Msg, `did you mean "Quantity"?`) {
		t.Errorf("slot typo should suggest Quantity, got %+v", diags.Diags)
	}
}

// TestUnknownEnumSuggestion checks a typo in a game enum member names the
// right spelling, staying inside the same group.
func TestUnknownEnumSuggestion(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("func main() { d0.Color = Color.Blck }\n"))
	if diags.HasErrors() {
		t.Fatal("a typo should warn, not error")
	}
	if len(diags.Diags) == 0 || !strings.Contains(diags.Diags[0].Msg, `did you mean "Color.Black"?`) {
		t.Errorf("enum typo should suggest Color.Black, got %+v", diags.Diags)
	}
}

// TestConstCallsPureFunctionFolds checks `const` may call a pure user function
// and the call folds away entirely.
func TestConstCallsPureFunctionFolds(t *testing.T) {
	src := "func triple(x num) num { return x * 3 }\n" +
		"const K = triple(3)\n" +
		"func main() { d0.Setting = K }\n"
	code := mustCompile(t, src)
	if !strings.Contains(code, "s d0 Setting 9") {
		t.Errorf("const user-function call not folded:\n%s", code)
	}
}

// TestMultiReturn checks `x, y := f()` with a function returning two values.
func TestMultiReturn(t *testing.T) {
	src := "func divmod(a num, b num) (num, num) { return a - b, a + b }\n" +
		"func main() { q, r := divmod(10, 3)\n d0.Setting = q * 100 + r }\n"
	code := mustCompile(t, src)
	if !strings.Contains(code, "s d0 Setting 713") {
		t.Errorf("multi-return call not folded: q=7 r=13 want 713:\n%s", code)
	}
}

func TestMultiReturnReadsDevices(t *testing.T) {
	src := "func minmax(a num, b num) (num, num) {\n" +
		"  if a < b { return a, b }\n" +
		"  return b, a\n" +
		"}\n" +
		"func main() { lo, hi := minmax(d0.Temperature, d1.Temperature)\n" +
		"  d2.Setting = lo\n d3.Setting = hi }\n"
	code := mustCompile(t, src)
	if !strings.Contains(code, "s d2 Setting") || !strings.Contains(code, "s d3 Setting") {
		t.Errorf("multi-return device read not emitted:\n%s", code)
	}
}

func TestMultiReturnErrors(t *testing.T) {
	cases := []string{
		// Used as a value.
		"func pair() (num, num) { return 1, 2 }\nfunc main() { d0.Setting = pair() }\n",
		// Wrong number of targets.
		"func pair() (num, num) { return 1, 2 }\nfunc main() { x, y, z := pair()\n d0.Setting = x + y + z }\n",
		// Wrong number of results.
		"func pair() (num, num) { return 1 }\nfunc main() { x, y := pair()\n d0.Setting = x + y }\n",
		// Used in a constant.
		"func pair() (num, num) { return 1, 2 }\nconst K = pair()\nfunc main() { d0.Setting = K }\n",
	}
	for _, src := range cases {
		_, diags, err := ic10.Compile("t.icg", []byte(src))
		if err == nil && !diags.HasErrors() {
			t.Errorf("expected a compile error for:\n%s", src)
		}
	}
}

func TestRedundantLoadEliminated(t *testing.T) {
	code := mustCompile(t, "func main() { x := d0.Temperature; y := d0.Temperature; d1.Setting = x + y }\n")
	if n := strings.Count(code, "l r"); n != 1 {
		t.Errorf("expected one load, got %d:\n%s", n, code)
	}
}

func TestAlgebraicSimplification(t *testing.T) {
	code := mustCompile(t, "func main() { x := d0.Temperature; d1.Setting = x * 1; d3.Setting = x / 1 }\n")
	if strings.Contains(code, "mul") || strings.Contains(code, "div") {
		t.Errorf("identities not simplified:\n%s", code)
	}
}

func TestConstantBranchFolding(t *testing.T) {
	code := mustCompile(t, "func main() { if 1 > 0 { d0.On = 1 } else { d0.On = 0 } }\n")
	if code != "s d0 On 1\n" {
		t.Errorf("constant branch not folded:\n%s", code)
	}
}

func TestGlobalConstantPropagation(t *testing.T) {
	src := "func main() { x := 7\n if d0.On > 0 { d1.Setting = x } else { d2.Setting = x } }\n"
	code := mustCompile(t, src)
	if !strings.Contains(code, "s d1 Setting 7") || !strings.Contains(code, "s d2 Setting 7") {
		t.Errorf("constant not propagated across blocks:\n%s", code)
	}
}

func TestSplitSetupLoader(t *testing.T) {
	var b strings.Builder
	b.WriteString("func main() {\n")
	// One-time constant device writes: hoistable setup.
	for i := 0; i < 2; i++ {
		for _, logic := range []string{"On", "Mode", "Setting"} {
			fmt.Fprintf(&b, "    d%d.%s = 1\n", i, logic)
		}
	}
	b.WriteString("    for {\n")
	// Enough loop lines to push the runtime just over the line limit, so the
	// 6 hoisted setup writes bring it back under.
	for i := 0; i < ic10.LimitsOf().Lines-4; i++ {
		b.WriteString("        yield()\n")
	}
	b.WriteString("    }\n}\n")

	res, diags, err := ic10.CompileResult("split.icg", []byte(b.String()), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.Loader == "" {
		t.Fatalf("expected a setup loader (runtime %d lines)", strings.Count(res.Code, "\n"))
	}
	if n := strings.Count(res.Code, "\n"); n > ic10.LimitsOf().Lines {
		t.Errorf("runtime still over the limit: %d lines", n)
	}
	for _, want := range []string{"s d0 Mode 1", "s d0 On 1", "s d1 Setting 1"} {
		if !strings.Contains(res.Loader, want) {
			t.Errorf("loader missing %q:\n%s", want, res.Loader)
		}
		if strings.Contains(res.Code, want) {
			t.Errorf("setup write %q was not removed from the runtime", want)
		}
	}
}

func TestSplitSetupWithDataSegment(t *testing.T) {
	// A program that already needs a loader (data segment) hoists its setup
	// writes into that loader even though the runtime fits.
	src := "data T = [1, 2]\nfunc main() { d0.Mode = 1; d0.On = 1; for { yield(); d1.On = T[0] } }\n"
	res, diags, err := ic10.CompileResult("ds.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.Loader == "" {
		t.Fatal("expected the setup to be hoisted into the loader")
	}
	for _, want := range []string{"s d0 Mode 1", "s d0 On 1"} {
		if !strings.Contains(res.Loader, want) {
			t.Errorf("loader missing %q:\n%s", want, res.Loader)
		}
		if strings.Contains(res.Code, want) {
			t.Errorf("setup write %q was not removed from the runtime:\n%s", want, res.Code)
		}
	}
}

func TestNoLoaderWhenUnderLimit(t *testing.T) {
	res, diags, err := ic10.CompileResult("small.icg",
		[]byte("func main() { d0.Mode = 1; d0.On = 1; for { yield(); d1.Setting = d2.Setting } }\n"), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.Loader != "" {
		t.Errorf("unexpected loader for a small program:\n%s", res.Loader)
	}
	if !strings.Contains(res.Code, "s d0 Mode 1") {
		t.Errorf("setup write should stay in the runtime when it fits:\n%s", res.Code)
	}
}

func TestExtractSetupUnderLimit(t *testing.T) {
	src := []byte("func main() { d0.Mode = 1; d0.On = 1; d0.Lock = 1; for { yield(); d1.On = d2.On } }\n")
	plain, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("plain compile: %v %v", diags.Diags, err)
	}
	if plain.Loader != "" {
		t.Fatalf("default must not create a loader:\n%s", plain.Loader)
	}
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract compile: %v %v", diags.Diags, err)
	}
	if ex.Loader == "" {
		t.Fatal("--extract-setup should produce a loader")
	}
	if strings.Count(ex.Code, "\n") >= strings.Count(plain.Code, "\n") {
		t.Errorf("extraction should shrink the runtime: %d >= %d\n%s",
			strings.Count(ex.Code, "\n"), strings.Count(plain.Code, "\n"), ex.Code)
	}
	for _, want := range []string{"s d0 Mode 1", "s d0 On 1", "s d0 Lock 1"} {
		if !strings.Contains(ex.Loader, want) {
			t.Errorf("loader missing %q:\n%s", want, ex.Loader)
		}
		if strings.Contains(ex.Code, want) {
			t.Errorf("setup write %q was not removed from the runtime:\n%s", want, ex.Code)
		}
	}
}

// TestExtractSetupInLoop: a constant device write that runs on every iteration
// of every enclosing loop is redundant re-assertion and moves to the loader.
func TestExtractSetupInLoop(t *testing.T) {
	src := []byte("func main() {\n" +
		"    for {\n" +
		"        yield()\n" +
		"        d0.Mode = 1\n" +
		"        d1.Setting = 5\n" +
		"    }\n" +
		"}\n")
	plain, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("plain: %v %v", diags.Diags, err)
	}
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract: %v %v", diags.Diags, err)
	}
	for _, want := range []string{"s d0 Mode 1", "s d1 Setting 5"} {
		if !strings.Contains(ex.Loader, want) {
			t.Errorf("loader missing %q:\n%s", want, ex.Loader)
		}
		if strings.Contains(ex.Code, want) {
			t.Errorf("%q must leave the runtime:\n%s", want, ex.Code)
		}
	}
	if strings.Count(ex.Code, "\n") >= strings.Count(plain.Code, "\n") {
		t.Errorf("runtime should shrink: %d >= %d", strings.Count(ex.Code, "\n"), strings.Count(plain.Code, "\n"))
	}
}

// TestExtractSetupKeepsReadDevices: a device the loop reads must keep its
// in-loop write. Hoisting it stops the program re-asserting the value, so the
// read could observe whatever another writer left behind (review §2.6).
func TestExtractSetupKeepsReadDevices(t *testing.T) {
	src := []byte("func main() {\n" +
		"    for {\n" +
		"        yield()\n" +
		"        d1.Setting = 1\n" +
		"        d0.Setting = d1.Setting\n" +
		"    }\n" +
		"}\n")
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract: %v %v", diags.Diags, err)
	}
	if !strings.Contains(ex.Code, "s d1 Setting 1") {
		t.Errorf("the write to a device the loop reads must stay in the runtime:\n%s", ex.Code)
	}
}

// TestExtractSetupStillHoistsPurePoll pins the documented trade-off: with no
// read of the device, a constant in-loop write is still redundant re-assertion.
func TestExtractSetupStillHoistsPurePoll(t *testing.T) {
	src := []byte("func main() {\n" +
		"    for {\n" +
		"        yield()\n" +
		"        d1.Setting = 1\n" +
		"    }\n" +
		"}\n")
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract: %v %v", diags.Diags, err)
	}
	if !strings.Contains(ex.Loader, "s d1 Setting 1") {
		t.Errorf("a pure poll write should still hoist:\nloader:\n%s\nruntime:\n%s", ex.Loader, ex.Code)
	}
}

// TestExtractSetupKeepsConditionalArms: a state machine's per-mode constant
// writes must stay in the loop. Hoisting them would stop re-asserting the value
// when that state is entered again, and the other arm writes the same device.
func TestExtractSetupKeepsConditionalArms(t *testing.T) {
	// The mode must actually change, or the compiler folds the branch away and
	// the writes become unconditional (which is a different, also-correct case).
	src := []byte("func main() {\n" +
		"    m := 0\n" +
		"    for {\n" +
		"        yield()\n" +
		"        if d3.On {\n" +
		"            m = 1\n" +
		"        }\n" +
		"        if m == 0 {\n" +
		"            d0.On = 1\n" +
		"            d1.Mode = 3\n" +
		"        } else {\n" +
		"            d0.On = 0\n" +
		"        }\n" +
		"    }\n" +
		"}\n")
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract: %v %v", diags.Diags, err)
	}
	for _, bad := range []string{"s d0 On 1", "s d0 On 0", "s d1 Mode 3"} {
		if strings.Contains(ex.Loader, bad) {
			t.Errorf("a conditional arm must not be hoisted, found %q in the loader:\n%s", bad, ex.Loader)
		}
		if !strings.Contains(ex.Code, bad) {
			t.Errorf("%q must stay in the runtime:\n%s", bad, ex.Code)
		}
	}
}

// TestExtractSetupKeepsDeviceWithOtherWriter: an unconditional in-loop write
// stays when the same device has another writer left behind, because the loader
// runs before the runtime and would reorder them.
func TestExtractSetupKeepsDeviceWithOtherWriter(t *testing.T) {
	src := []byte("func main() {\n" +
		"    for {\n" +
		"        yield()\n" +
		"        d0.On = 1\n" +
		"        if d1.On {\n" +
		"            d0.On = 0\n" +
		"        }\n" +
		"    }\n" +
		"}\n")
	ex, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("extract: %v %v", diags.Diags, err)
	}
	if strings.Contains(ex.Loader, "d0 On") {
		t.Errorf("device d0 has a second writer, so nothing of it may be hoisted:\n%s", ex.Loader)
	}
	if !strings.Contains(ex.Code, "s d0 On 1") || !strings.Contains(ex.Code, "s d0 On 0") {
		t.Errorf("both writes must stay:\n%s", ex.Code)
	}
}

func TestExtractSetupEnv(t *testing.T) {
	src := []byte("func main() { d0.Mode = 1; for { yield() } }\n")
	t.Setenv("IC10C_EXTRACT_SETUP", "1")
	env, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("env compile: %v %v", diags.Diags, err)
	}
	explicit, diags, err := ic10.CompileResult("e.icg", src, ic10.Options{ExtractSetup: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("explicit compile: %v %v", diags.Diags, err)
	}
	if env.Code != explicit.Code || env.Loader != explicit.Loader {
		t.Fatalf("IC10C_EXTRACT_SETUP did not match the explicit option")
	}
}

func mustCompile(t *testing.T, src string) string {
	t.Helper()
	code, diags, err := ic10.Compile("test.icg", []byte(src))
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestTernaryBecomesSelect(t *testing.T) {
	code := mustCompile(t, "func main() { d0.Setting = d1.On > 0 ? 1 : 2 }\n")
	if !strings.Contains(code, "select ") {
		t.Errorf("expected a select instruction, got:\n%s", code)
	}
}

func TestPureAndBecomesMin(t *testing.T) {
	code := mustCompile(t, "func main() { d0.On = d1.On > 0 && d2.On > 0 }\n")
	if !strings.Contains(code, "min ") {
		t.Errorf("expected min for pure &&, got:\n%s", code)
	}
}

func TestCompareBranchFusion(t *testing.T) {
	code := mustCompile(t, "func main() { for { if d0.Temperature < 100 { d1.On = 1 } } }\n")
	if !strings.Contains(code, "bge ") {
		t.Errorf("expected a fused branch, got:\n%s", code)
	}
	if strings.Contains(code, "slt ") {
		t.Errorf("comparison should have been fused, got:\n%s", code)
	}
}

func TestDeadStoreEliminated(t *testing.T) {
	code := mustCompile(t, "func main() { x := 0; if d0.On > 0 { x = 1 } else { x = 2 }; d1.Setting = x }\n")
	if strings.HasPrefix(code, "move ") {
		t.Errorf("dead store was not eliminated:\n%s", code)
	}
}

func TestBatchIO(t *testing.T) {
	code := mustCompile(t, "func main() { x := batch.read(-400115994, \"Charge\", \"Sum\"); batch.writeName(1, hash(\"N\"), \"On\", x) }\n")
	if !strings.Contains(code, "lb r") || !strings.Contains(code, "Charge 1") {
		t.Errorf("expected lb with Sum mode:\n%s", code)
	}
	if !strings.Contains(code, "sbn 1 ") {
		t.Errorf("expected sbn:\n%s", code)
	}
}

func TestChannel(t *testing.T) {
	code := mustCompile(t, "func main() { d0.channel[1][3] = 1 }\n")
	if code != "s d0:1 Channel3 1\n" {
		t.Errorf("got %q", code)
	}
}

func TestStrLiteral(t *testing.T) {
	code := mustCompile(t, "func main() { d0.Setting = str(\"Ready!\") }\n")
	if !strings.Contains(code, `STR("Ready!")`) {
		t.Errorf("got:\n%s", code)
	}
}

func TestDeviceHelpers(t *testing.T) {
	code := mustCompile(t, "func main() { d0.On = isSet(d1); d0.Mode = rmap(d1, hash(\"Iron\")) }\n")
	if !strings.Contains(code, "sdse ") {
		t.Errorf("expected sdse:\n%s", code)
	}
	if !strings.Contains(code, "rmap ") {
		t.Errorf("expected rmap:\n%s", code)
	}
}

func TestStackOps(t *testing.T) {
	code := mustCompile(t, "func main() { push(1); x := pop(); y := peek(); poke(0, y); d0.Setting = x }\n")
	for _, want := range []string{"push ", "pop ", "peek ", "poke "} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
}

func TestEnumConstants(t *testing.T) {
	src := []byte("func main() {\n    d0.Mode = ReagentMode.Recipe\n    put(d0, 0, PrinterInstruction.ExecuteRecipe)\n}\n")
	code, diags, err := ic10.Compile("test.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	if !strings.Contains(code, "s d0 Mode 2") || !strings.Contains(code, "put d0 0 2") {
		t.Errorf("enum constants not resolved:\n%s", code)
	}
}

func TestModeEnumConstants(t *testing.T) {
	src := []byte("func main() {\n    d0.Mode = DisplayMode.Percent\n    d1.Mode = PowerMode.Charging\n    d2.SoundAlert = Sound.Alarm1\n    d3.Color = Color.Red\n}\n")
	code, diags, err := ic10.Compile("test.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	for _, want := range []string{"s d0 Mode 1", "s d1 Mode 3", "s d2 SoundAlert 45", "s d3 Color 4"} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
}

func TestDeviceAndTableParams(t *testing.T) {
	src := []byte("// icg: shared-stack\n" +
		"const sensor = d0\n" +
		"data T = [ 10, 20, 30 ]\n\n" +
		"func sumSlots(dev, first, last) num {\n" +
		"    n := 0\n" +
		"    for i := first; i < last; i++ {\n" +
		"        n += dev.slot[i].Occupied\n" +
		"    }\n" +
		"    return n\n" +
		"}\n\n" +
		"func load(tbl, at) {\n" +
		"    put(db, 0, tbl[at])\n" +
		"}\n\n" +
		"func main() {\n" +
		"    if sumSlots(sensor, 2, 4) > 0 {\n" +
		"        load(T, d0.Setting)\n" +
		"    }\n" +
		"}\n")
	code, diags, err := ic10.Compile("test.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	// The table index is runtime-variant, so the read stays a get at the table
	// base (509); a constant index would be folded to its literal.
	for _, want := range []string{"ls r0 d0 r1 Occupied", "put db 0 r0", "add r0 509 r0", "get r0 db r0"} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
}

func TestDeviceAlias(t *testing.T) {
	src := []byte("// icg: shared-stack\nconst sensor = d0\nconst pump = sensor\nconst host = db\nfunc main() {\n    d1.Setting = sensor.Temperature\n    pump.On = 1\n    d2.Setting = sensor.slot[0].Occupied\n    put(host, 0, 1)\n    d0.On = isSet(sensor)\n}\n")
	code, diags, err := ic10.Compile("test.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	for _, want := range []string{"l r0 d0 Temperature", "s d0 On 1", "ls r0 d0 0 Occupied", "put db 0 1", "sdse r0 d0"} {
		if !strings.Contains(code, want) {
			t.Errorf("device alias not resolved (%q missing):\n%s", want, code)
		}
	}
}

func TestDeviceAliasRedeclared(t *testing.T) {
	_, diags, _ := ic10.Compile("test.icg", []byte("const a = d0\nconst a = d1\nfunc main() {}\n"))
	if !diags.HasErrors() {
		t.Fatal("expected a redeclaration error")
	}
}

// TestDynamicDeviceOperand verifies that a device parameter bound to a runtime
// value is lowered to IC10's register-selected device operand (drN) instead of
// emitting the selector verbatim.
func TestDynamicDeviceOperand(t *testing.T) {
	src := []byte("const mem = d4\nconst led = d0\n" +
		"func mirror(dev, dst) {\n" +
		"    dst.Setting = dev.Setting\n" +
		"    dst.slot[0].Occupied = dev.slot[1].Quantity\n" +
		"}\n" +
		"func main() {\n" +
		"    for {\n" +
		"        yield()\n" +
		"        p := mem.Setting\n" +
		"        mirror(p, led)\n" +
		"    }\n" +
		"}\n")
	code, diags, err := ic10.Compile("test.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	// The dynamic device must surface as drN for both logic and slot access.
	if !strings.Contains(code, "dr") {
		t.Errorf("no drN operand in:\n%s", code)
	}
	if !strings.Contains(code, "ls r") {
		t.Errorf("no dynamic slot load in:\n%s", code)
	}
	// The selector must never leak verbatim into the output.
	for _, bad := range []string{".Setting", ".Quantity", ".Occupied", "p."} {
		if strings.Contains(code, bad) {
			t.Errorf("verbatim selector %q leaked:\n%s", bad, code)
		}
	}
}

// TestDynamicDeviceNumericConst confirms a numeric constant used as a port
// index folds to the fixed port.
func TestDynamicDeviceNumericConst(t *testing.T) {
	code := mustCompile(t, "const p = 2\nfunc main() { d0.Setting = p.Temperature }\n")
	if !strings.Contains(code, "l r0 d2 Temperature") {
		t.Errorf("numeric const port not folded to d2:\n%s", code)
	}
}

// TestDynamicDeviceReadEliminated checks that two reads of the same dynamic
// port/logic collapse to one (loadKey covers LoadDyn), and that a device write
// in between forces a re-read.
func TestDynamicDeviceReadEliminated(t *testing.T) {
	code := mustCompile(t, "func main() { p := d4.Setting; x := p.Temperature; y := p.Temperature; d0.Setting = x + y }\n")
	if n := strings.Count(code, "Temperature"); n != 1 {
		t.Errorf("expected one dynamic load, got %d:\n%s", n, code)
	}
	code = mustCompile(t, "func main() { p := d4.Setting; x := p.Temperature; d0.Setting = 1; y := p.Temperature; d1.Setting = x + y }\n")
	if n := strings.Count(code, "Temperature"); n != 2 {
		t.Errorf("expected the device write to invalidate the dynamic load, got %d loads:\n%s", n, code)
	}
}

func TestSizeReport(t *testing.T) {
	src := []byte(`func helper(a num, b num) num {
    x := a + b
    y := x * 2
    z := y - a
    w := z + b
    return w
}

func main() {
    p := d0.Setting
    q := d1.Setting
    d2.Setting = helper(p, q)
    d3.Setting = helper(q, p)
    d4.Setting = helper(p, p)
}`)
	rep, err := ic10.Size("t.icg", src, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total <= 0 {
		t.Fatalf("total = %d, want > 0", rep.Total)
	}
	sum := 0
	for _, n := range rep.ByFunc {
		sum += n
	}
	if sum != rep.Total {
		t.Errorf("ByFunc sums to %d, want %d", sum, rep.Total)
	}
	// The report must agree with what Compile produces.
	code := mustCompile(t, string(src))
	if got := strings.Count(code, "\n"); got != rep.Total {
		t.Errorf("report total = %d, compiled lines = %d", rep.Total, got)
	}
}

func TestSizeStackReport(t *testing.T) {
	// A data segment pushes the compiler region down; the user may address
	// slots below it, including a manual db.stack[] slot.
	src := []byte(`data T = [1, 2, 3, 4, 5]
func main() {
    db.stack[9] = 7
    d0.Setting = T[0] + db.stack[9]
}`)
	// Default is a fixed 30-slot user region.
	rep, err := ic10.Size("t.icg", src, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	st := rep.Stack
	if st.DataSlots != 6 {
		t.Errorf("data slots = %d, want 6 (sentinel + 5)", st.DataSlots)
	}
	if st.CompilerBase != 512-6 {
		t.Errorf("compiler base = %d, want %d", st.CompilerBase, 512-6)
	}
	if st.Dynamic || st.UserLimit != 128 {
		t.Errorf("default limit = %d (dynamic=%v), want 128/false", st.UserLimit, st.Dynamic)
	}
	if st.UserManual != 10 || st.UserMax != 10 {
		t.Errorf("user max = %d (manual %d), want 10", st.UserMax, st.UserManual)
	}
	if st.UserUsed != 1 {
		t.Errorf("user slot count = %d, want 1 (only db.stack[9])", st.UserUsed)
	}
}

func TestSizeStackDynamic(t *testing.T) {
	src := []byte(`data T = [1, 2, 3, 4, 5]
func main() {
    db.stack[9] = 7
    d0.Setting = T[0] + db.stack[9]
}`)
	rep, err := ic10.Size("t.icg", src, ic10.Options{DynamicStack: true})
	if err != nil {
		t.Fatal(err)
	}
	st := rep.Stack
	if !st.Dynamic || st.UserLimit != st.CompilerBase {
		t.Errorf("dynamic limit = %d, compiler base = %d, dynamic=%v", st.UserLimit, st.CompilerBase, st.Dynamic)
	}
}

func TestStackWarning(t *testing.T) {
	// A runtime stack index plus a data segment cannot be checked, so it warns.
	dyn := []byte(`data T = [1, 2, 3, 4, 5]
func main() {
    i := d1.Setting
    db.stack[i] = 7
    d0.Setting = T[0] + db.stack[i]
}`)
	rep, err := ic10.Size("t.icg", dyn, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if w := ic10.StackWarning(rep.Stack); w == "" {
		t.Fatal("expected a warning for a runtime stack index with a data segment")
	}

	// A compile-time constant index is checked by the compiler: no warning.
	konst := []byte(`data T = [1, 2, 3, 4, 5]
func main() {
    db.stack[9] = 7
    d0.Setting = T[0] + db.stack[9]
}`)
	rep, err = ic10.Size("t.icg", konst, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if w := ic10.StackWarning(rep.Stack); w != "" {
		t.Fatalf("constant index should not warn: %s", w)
	}

	// A runtime index without a compiler region cannot clobber anything.
	plain := []byte(`func main() {
    i := d1.Setting
    db.stack[i] = 7
    d0.Setting = db.stack[i]
}`)
	rep, err = ic10.Size("t.icg", plain, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if w := ic10.StackWarning(rep.Stack); w != "" {
		t.Fatalf("no compiler region means nothing to clobber: %s", w)
	}
}

func TestLenDataTable(t *testing.T) {
	src := []byte("data T = [1, 2, 3, 4]\nconst N = len(T)\nfunc main() { d0.Setting = N }")
	code, diags, err := ic10.Compile("t.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: err=%v diags=%v", err, diags.Diags)
	}
	if !strings.Contains(code, "Setting 4") {
		t.Fatalf("len(T) should be 4:\n%s", code)
	}
}

func TestSizeStackCustomLimit(t *testing.T) {
	src := []byte(`func main() { d0.Setting = 1 }`)
	rep, err := ic10.Size("t.icg", src, ic10.Options{UserStackLimit: 64})
	if err != nil {
		t.Fatal(err)
	}
	if st := rep.Stack; st.Dynamic || st.UserLimit != 64 {
		t.Errorf("fixed limit = %d (dynamic=%v), want 64/false", st.UserLimit, st.Dynamic)
	}
}

func TestStackOverlapRejected(t *testing.T) {
	// Slot 510 is inside the compiler region once the data segment is laid out.
	src := []byte(`data T = [1, 2, 3, 4, 5]
func main() {
    db.stack[510] = 7
    d0.Setting = T[0]
}`)
	_, diags, err := ic10.Compile("t.icg", src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !diags.HasErrors() {
		t.Fatal("expected a stack-overlap error")
	}
	if !strings.Contains(diags.Diags[0].Msg, "user stack") {
		t.Errorf("unexpected diagnostic: %v", diags.Diags)
	}
}

func TestStackFixedLimitRejected(t *testing.T) {
	src := []byte("func main() { db.stack[99] = 1\n d0.Setting = db.stack[99] }")
	// A fixed 30-slot user region rejects slot 99.
	_, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{UserStackLimit: 30})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !diags.HasErrors() {
		t.Fatal("expected a fixed-limit stack error")
	}
	if !strings.Contains(diags.Diags[0].Msg, "30-slot") {
		t.Errorf("unexpected diagnostic: %v", diags.Diags)
	}
	// Dynamic allows any slot the compiler is not using.
	if _, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{DynamicStack: true}); err != nil || diags.HasErrors() {
		t.Fatalf("dynamic stack should accept slot 99: err=%v diags=%v", err, diags.Diags)
	}
}

func TestDynamicStackPragma(t *testing.T) {
	src := "// icg: dynamic-stack\nfunc main() { db.stack[400] = 1\n d0.Setting = db.stack[400] }"
	if _, diags, err := ic10.Compile("t.icg", []byte(src)); diags.HasErrors() || err != nil {
		t.Fatalf("pragma should allow slot 400: err=%v diags=%v", err, diags.Diags)
	}
	// Without the pragma the default fixed [0..127] region rejects it.
	plain := strings.TrimPrefix(src, "// icg: dynamic-stack\n")
	if _, diags, _ := ic10.Compile("t.icg", []byte(plain)); !diags.HasErrors() {
		t.Fatal("expected the default fixed bound to reject slot 400")
	}
	// An explicit option still wins over the pragma (a non-default user size).
	if _, diags, _ := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{UserStackLimit: 30}); !diags.HasErrors() {
		t.Fatal("explicit --user-stack should override the pragma")
	}
	// The default user size does not, so an editor forwarding it cannot mask
	// the pragma.
	if _, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{UserStackLimit: ic10.DefaultUserStack}); diags.HasErrors() || err != nil {
		t.Fatalf("the default user size should not mask the pragma: err=%v diags=%v", err, diags.Diags)
	}
	// The stack report follows the pragma too.
	rep, err := ic10.Size("t.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Stack.Dynamic {
		t.Errorf("size report should be dynamic, got %+v", rep.Stack)
	}
}

func TestPureFuncShortCircuitUsesMax(t *testing.T) {
	src := `func open(d num) num { return batch.read(d, "Open", "Maximum") }
func main() {
    a := d0.Setting
    b := d1.Setting
    d2.On = open(a) || open(b)
}`
	code := mustCompile(t, src)
	if !strings.Contains(code, "max") {
		t.Errorf("expected `||` over pure calls to lower to max, got:\n%s", code)
	}
}

func TestFunctionSpecialization(t *testing.T) {
	src := `func helper(a num, b num) num {
    x := a + b
    y := x * 2
    z := y - a
    w := z + b
    v := w * w
    return v
}

func main() {
    d0.Setting = helper(1, 2)
    p := d1.Setting
    q := d2.Setting
    r := d3.Setting
    d4.Setting = helper(p, q)
    d5.Setting = helper(q, r)
    db.Setting = helper(r, p)
}`
	code := mustCompile(t, src)
	if !strings.Contains(code, "s d0 Setting 49") {
		t.Errorf("expected the constant call to fold, got:\n%s", code)
	}
	// Whether the variable-argument calls are outlined or inlined is a size
	// decision; global copy propagation can make inlining shorter. Assert only
	// that the variable results are not folded away (no second constant).
	if strings.Contains(code, "s d4 Setting 49") || strings.Contains(code, "s d5 Setting 49") {
		t.Errorf("constant folding leaked into the variable calls, got:\n%s", code)
	}
}

func TestLoopUnrollTable(t *testing.T) {
	src := []byte("data T = [10, 20, 30]\nfunc main() {\n    for i := 0; i < 3; i++ {\n        d0.Setting = T[i]\n    }\n}")
	code, diags, err := ic10.Compile("t.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatal(err, diags.Diags)
	}
	// The loop is unrolled and each read uses a constant stack address.
	if strings.Contains(code, "add r0 ") && strings.Contains(code, "get r0 db r0") {
		t.Errorf("loop not unrolled / index not folded:\n%s", code)
	}
	loader, err := ic10.DataLoader("t.icg", src)
	if err != nil || loader == "" {
		t.Fatalf("loader: %v", err)
	}
	m := vm.New()
	if err := m.Load(loader); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(1000); err != nil {
		t.Fatal(err)
	}
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(1000); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 30 {
		t.Errorf("d0.Setting = %v, want 30 (T[2])", got)
	}
}

func TestJumpTableEquivalence(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("func main() {\n    switch d0.Setting {\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&sb, "    case %d: d1.On = %d\n", i, i+1)
	}
	sb.WriteString("    }\n}\n")
	src := []byte(sb.String())

	plain, _, err := ic10.Compile("t.icg", src)
	if err != nil {
		t.Fatal(err)
	}
	jt, _, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{JumpTable: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jt, "jr ") {
		t.Fatalf("jump table not emitted:\n%s", jt)
	}
	for tag := -1; tag <= 10; tag++ {
		init := map[[2]string]float64{{"d0", "Setting"}: float64(tag)}
		wa, _ := runWrites(plain, init)
		wb, _ := runWrites(jt, init)
		if strings.Join(wa, "|") != strings.Join(wb, "|") {
			t.Errorf("tag %d: plain %v, jump-table %v", tag, wa, wb)
		}
	}
}

// TestFastBudgetFallback pins the P0 contract from docs/fast-statemachine.md:
// when --fast's aggressive lowering overflows the budget, Compile retries with
// the default unroll policy, succeeds, and says so (code fast-fallback) instead
// of failing the build or falling back silently.
func TestFastBudgetFallback(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("func main() {\n    s := 0\n    for {\n        yield()\n        for i := 0; i < 8; i++ {\n")
	const term = "            d0.On = i + d0.Temperature + d1.Temperature + d2.Temperature + d3.Temperature + d4.Temperature + d5.Temperature\n" +
		"            d1.On = i + d0.Temperature + d1.Temperature + d2.Temperature + d3.Temperature + d4.Temperature + d5.Temperature\n" +
		"            d2.On = i + d0.Temperature + d1.Temperature + d2.Temperature + d3.Temperature + d4.Temperature + d5.Temperature\n"
	sb.WriteString(term)
	sb.WriteString("        }\n        d3.On = s\n    }\n}\n")
	src := []byte(sb.String())

	_, ddef, err := ic10.CompileResult("t.icg", src, ic10.Options{})
	if err != nil || ddef.HasErrors() {
		t.Fatalf("default compile failed: %v %v", err, ddef.Diags)
	}
	res, diags, err := ic10.CompileResult("t.icg", src, ic10.Options{Fast: true})
	if err != nil {
		t.Fatalf("--fast build should fall back instead of failing: %v", err)
	}
	var sawFallback bool
	for _, d := range diags.Diags {
		if d.Code == "fast-fallback" && d.Severity == diag.Warning {
			sawFallback = true
		}
	}
	if !sawFallback {
		t.Fatalf("missing fast-fallback warning: %v", diags.Diags)
	}
	// The fallback candidate is chosen by the tick scorer, so it may differ
	// from the default (shortest-first) pick and use more lines — allowed as
	// long as it stays inside the budget. It must fit: generate() drops
	// over-budget candidates, so a compiled result is proof enough.
	_ = res.Code
	for _, d := range ddef.Diags {
		if d.Code == "fast-fallback" {
			t.Errorf("default build unexpectedly warns fast-fallback: %v", d)
		}
	}
}

// TestFastTreeDispatchEquivalence pins the P3b contract: under --fast an
// eligible constant-case switch lowers to a compare tree, and the tree build
// performs exactly the same per-tick device writes as the default chain for
// every tag value - including fractional, negative and NaN tags, which must
// all fall to the default arm just as the linear chain does.
func TestFastTreeDispatchEquivalence(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("func main() {\n    for {\n        yield()\n        switch d0.Setting {\n")
	const n = 8
	for k := 0; k < n; k++ {
		fmt.Fprintf(&sb, "    case %d:\n        d1.On = %d\n        d0.Setting = %d\n", k, k+100, (k+1)%n)
	}
	sb.WriteString("    default:\n        d1.On = -1\n        d0.Setting = 0\n    }\n    }\n}\n")
	src := []byte(sb.String())

	chain, _, err := ic10.Compile("t.icg", src)
	if err != nil {
		t.Fatal(err)
	}
	fast, _, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{Fast: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fast, "bge ") || strings.Contains(fast, "jr ") {
		t.Fatalf("expected compare-tree dispatch (bge nodes, no jump table):\n%s", fast)
	}
	tags := []float64{0, 1, 2, 3, 4, 5, 6, 7, -1, 8, 1.5, -0.5, math.NaN()}
	for _, tag := range tags {
		init := map[[2]string]float64{{"d0", "Setting"}: tag}
		wa, _ := runWrites(chain, init)
		wb, _ := runWrites(fast, init)
		// Both runs stop on the shared step limit; a cheaper dispatch
		// simply completes more cycles, so compare the common prefix and
		// require it to be long enough to cover several state cycles.
		n := len(wa)
		if len(wb) < n {
			n = len(wb)
		}
		if n < 40 {
			t.Fatalf("tag %v: only %d common writes, too short to compare", tag, n)
		}
		if strings.Join(wa[:n], "|") != strings.Join(wb[:n], "|") {
			t.Errorf("tag %v: prefix mismatch\nchain %v\nfast  %v", tag, wa[:n], wb[:n])
		}
	}
}

// TestDefaultUnchangedWithDispatch asserts the tick-dispatch pools only exist
// under --fast: a default build of an eligible switch is the plain chain.
func TestDefaultUnchangedWithDispatch(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("func main() {\n    for {\n        yield()\n        switch d0.Setting {\n")
	for k := 0; k < 8; k++ {
		fmt.Fprintf(&sb, "    case %d: d1.On = %d\n", k, k)
	}
	sb.WriteString("    default: d1.On = 9\n    }\n    }\n}\n")
	code, _, err := ic10.Compile("t.icg", []byte(sb.String()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(code, "bge ") {
		t.Errorf("default build must keep the plain chain:\n%s", code)
	}
}

// TestRangeCaseDispatchFallback: overlapping/range cases are order-sensitive,
// so --fast must keep the plain chain for them (no sort, no tree).
func TestRangeCaseDispatchFallback(t *testing.T) {
	src := "func main() {\n    for {\n        yield()\n        switch d0.Setting {\n" +
		"    case 0..1: d1.On = 1\n" +
		"    case 2: d1.On = 2\n    case 3: d1.On = 3\n    case 4: d1.On = 4\n" +
		"    case 5: d1.On = 5\n    case 6: d1.On = 6\n    case 7: d1.On = 7\n" +
		"    default: d1.On = 0\n    }\n    }\n}\n"
	_, _, err := ic10.Compile("t.icg", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	fast, _, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{Fast: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fast, "bge ") {
		t.Errorf("range case must block dispatch transforms:\n%s", fast)
	}
}

// TestFastDenseSwitchesDifferential sweeps generated machines with distinct
// constant cases (the tree-eligible shape the seeded fuzz usually dilutes
// with overlapping range cases) and compares per-tick device writes against
// the default build.
func TestFastDenseSwitchesDifferential(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		n := 5 + rng.Intn(8) // 5..12 states
		var sb strings.Builder
		sb.WriteString("func main() {\n    for {\n        yield()\n        switch d0.Setting {\n")
		for k := 0; k < n; k++ {
			sb.WriteString("    case " + strconv.Itoa(k) + ":\n")
			nstmt := 1 + rng.Intn(3)
			for s := 0; s < nstmt; s++ {
				fmt.Fprintf(&sb, "        d%d.On = %d\n", rng.Intn(4), rng.Intn(50))
			}
			fmt.Fprintf(&sb, "        d0.Setting = %d\n", rng.Intn(n))
		}
		sb.WriteString("    default:\n        d2.On = 99\n        d0.Setting = 0\n    }\n    }\n}\n")
		src := []byte(sb.String())
		chain, diags, err := ic10.Compile("t.icg", src)
		if err != nil || diags.HasErrors() {
			t.Fatalf("seed %d default: %v %v", seed, err, diags.Diags)
		}
		fast, diags2, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{Fast: true})
		if err != nil || diags2.HasErrors() {
			t.Fatalf("seed %d fast: %v %v", seed, err, diags2.Diags)
		}
		tags := []float64{0, 1, -2, float64(n), float64(n) + 0.5, math.NaN()}
		for _, tag := range tags {
			init := map[[2]string]float64{{"d0", "Setting"}: tag}
			wa, _ := runWrites(chain, init)
			wb, _ := runWrites(fast, init)
			// a cheaper dispatch finishes more cycles under the step cap;
			// the semantics contract is the common prefix
			nw := len(wa)
			if len(wb) < nw {
				nw = len(wb)
			}
			if nw < 20 {
				t.Fatalf("seed %d tag %v: only %d common writes", seed, tag, nw)
			}
			if strings.Join(wa[:nw], "|") != strings.Join(wb[:nw], "|") {
				t.Fatalf("seed %d tag %v: prefix mismatch\nchain %v\nfast %v",
					seed, tag, wa[:min(nw, 40)], wb[:min(nw, 40)])
			}
		}
	}
}

func TestMultiChipCompile(t *testing.T) {
	src := "const Shared = 10\n" +
		"func helper(x) num { return x + Shared }\n" +
		"chip control {\n    func main() { for { yield(); d0.Setting = helper(1) } }\n}\n" +
		"chip display {\n    func main() { for { yield(); d1.On = Shared } }\n}\n"
	res, diags, err := ic10.CompileResult("multi.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Chips) != 2 {
		t.Fatalf("chips = %d, want 2", len(res.Chips))
	}
	if res.Chips[0].Name != "control" || res.Chips[1].Name != "display" {
		t.Fatalf("chip names = %q, %q", res.Chips[0].Name, res.Chips[1].Name)
	}
	if !strings.Contains(res.Chips[0].Code, "s d0 Setting 11") {
		t.Errorf("control chip should fold helper(1) to 11:\n%s", res.Chips[0].Code)
	}
	if !strings.Contains(res.Chips[1].Code, "s d1 On 10") {
		t.Errorf("display chip should use the shared const:\n%s", res.Chips[1].Code)
	}
	if res.Code != res.Chips[0].Code {
		t.Errorf("Result.Code should mirror the first chip")
	}
}

func TestMultiChipShadowing(t *testing.T) {
	src := "const X = 1\n" +
		"chip a {\n    const X = 2\n    func main() { d0.Setting = X }\n}\n" +
		"chip b {\n    func main() { d0.Setting = X }\n}\n"
	res, diags, err := ic10.CompileResult("shadow.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Chips[0].Code, "s d0 Setting 2") {
		t.Errorf("chip-local const should shadow the top-level one:\n%s", res.Chips[0].Code)
	}
	if !strings.Contains(res.Chips[1].Code, "s d0 Setting 1") {
		t.Errorf("chip without a local const should see the top-level one:\n%s", res.Chips[1].Code)
	}
}

func TestMultiChipNoMain(t *testing.T) {
	_, diags, _ := ic10.CompileResult("nomain.icg", []byte("chip a { func helper() {} }\n"), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error for a chip without main")
	}
	found := false
	for _, d := range diags.Diags {
		if strings.Contains(d.Msg, `chip "a" has no main`) {
			found = true
		}
	}
	if !found {
		t.Errorf("missing chip-no-main diagnostic: %v", diags.Diags)
	}
}

func TestMultiChipTopMainRejected(t *testing.T) {
	_, diags, _ := ic10.CompileResult("mixed.icg",
		[]byte("func main() {}\nchip a { func main() {} }\n"), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error when a top-level main is mixed with chip blocks")
	}
}

func TestBusChannelMapping(t *testing.T) {
	src := "bus B {\n    a num\n    b num\n}\n" +
		"chip c {\n    use B on db:0\n    func main() { B.a = d1.Pressure; B.b = 1 }\n}\n" +
		"chip d {\n    use B on d2:1\n    func main() { d0.Setting = B.a; d1.On = B.b }\n}\n"
	res, diags, err := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Chips[0].Code, "s db:0 Channel0") || !strings.Contains(res.Chips[0].Code, "s db:0 Channel1") {
		t.Errorf("producer should write its own access point:\n%s", res.Chips[0].Code)
	}
	if !strings.Contains(res.Chips[1].Code, "l r0 d2:1 Channel0") || !strings.Contains(res.Chips[1].Code, "l r0 d2:1 Channel1") {
		t.Errorf("consumer should read its own access point:\n%s", res.Chips[1].Code)
	}
	if got := res.Chips[0].BusAccess["B.a"]; len(got) != 1 || got[0] != "db:0" {
		t.Errorf("chip c B.a access = %v, want [db:0]", got)
	}
	if got := res.Chips[1].BusAccess["B.a"]; len(got) != 1 || got[0] != "d2:1" {
		t.Errorf("chip d B.a access = %v, want [d2:1]", got)
	}
}

func TestBusInlineAccess(t *testing.T) {
	// Inline [dev][conn] overrides the default; the channel is the slot index.
	src := "bus B {\n    a num\n    b num\n}\n" +
		"chip c {\n    use B on db:0\n    func main() { B.a[d5][1] = d1.Pressure; B.b[d4][2] = 1 }\n}\n" +
		"chip d {\n    func main() { d0.Setting = B.a[d3][0]; d1.On = B.b[d2][3] }\n}\n"
	res, diags, err := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"s d5:1 Channel0", "s d4:2 Channel1"} {
		if !strings.Contains(res.Chips[0].Code, want) {
			t.Errorf("producer missing %q:\n%s", want, res.Chips[0].Code)
		}
	}
	for _, want := range []string{"l r0 d3:0 Channel0", "l r0 d2:3 Channel1"} {
		if !strings.Contains(res.Chips[1].Code, want) {
			t.Errorf("consumer missing %q:\n%s", want, res.Chips[1].Code)
		}
	}
	if got := res.Chips[1].BusAccess["B.a"]; len(got) != 1 || got[0] != "d3:0" {
		t.Errorf("chip d B.a access = %v, want [d3:0]", got)
	}
}

func TestBusTooManySlots(t *testing.T) {
	src := "bus B {\n    s0 num\n    s1 num\n    s2 num\n    s3 num\n" +
		"    s4 num\n    s5 num\n    s6 num\n    s7 num\n    s8 num\n}\n" +
		"chip a {\n    use B on db:0\n    func main() { B.s0 = 1 }\n}\n"
	_, diags, _ := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error for 9 slots bound to a single connection")
	}
}

func TestBusNoWriter(t *testing.T) {
	src := "bus B {\n    x num\n}\n" +
		"chip a {\n    use B on db:0\n    func main() { d0.On = B.x }\n}\n"
	_, diags, _ := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error for a bus slot with no writer")
	}
}

func TestBusMultiWriter(t *testing.T) {
	src := "bus B {\n    x num\n}\n" +
		"chip a {\n    use B on db:0\n    func main() { B.x = 1 }\n}\n" +
		"chip b {\n    use B on db:0\n    func main() { B.x = 2 }\n}\n"
	_, diags, _ := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error for a bus slot written by two chips")
	}
}

func TestBusNotBound(t *testing.T) {
	src := "bus B {\n    x num\n}\n" +
		"chip a {\n    func main() { B.x = 1 }\n}\n"
	_, diags, _ := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if !diags.HasErrors() {
		t.Fatal("expected an error for using a bus without `use`")
	}
}

func TestBusDeviceAlias(t *testing.T) {
	src := "const Mem = d3\n" +
		"bus B {\n    x num\n}\n" +
		"chip a {\n    use B on Mem:1\n    func main() { B.x = 1 }\n}\n"
	res, diags, err := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Chips[0].Code, "s d3:1 Channel0") {
		t.Errorf("device alias should resolve to d3:\n%s", res.Chips[0].Code)
	}
}

func TestBusInlineDeviceAlias(t *testing.T) {
	src := "const Mem = d3\n" +
		"bus B {\n    x num\n}\n" +
		"chip a {\n    func main() { B.x[Mem][1] = 1 }\n}\n"
	res, diags, err := ic10.CompileResult("bus.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Chips[0].Code, "s d3:1 Channel0") {
		t.Errorf("inline device alias should resolve to d3:\n%s", res.Chips[0].Code)
	}
}

// TestLabelAddressValue checks that a label used as a value (the IC10 idiom of
// comparing a stored return address against a code label) compiles to that
// label's absolute line number and behaves correctly in the VM.
func TestLabelAddressValue(t *testing.T) {
	src := `func main() {
    r15 := 0
    goto work
    label home:
    d0.Setting = 1
    jump(9999)
    label work:
    call travel
    d0.Setting = 2
    jump(9999)
    label travel:
    r15 = ra
    if r15 < work { goto home }
    jump(r15)
}`
	code := mustCompile(t, src)
	if strings.Contains(code, "\x01") {
		t.Fatalf("label placeholder leaked into output:\n%s", code)
	}
	m := vm.New()
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(200); err != nil && err != vm.ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := m.Get("d0", "Setting"); got != 2 {
		t.Errorf("d0.Setting = %v, want 2\n%s", got, code)
	}
}

// TestSpillModes checks that the default db spill mode is shorter than the
// stack fallback and leaves the devices in the same state.
func TestSpillModes(t *testing.T) {
	// 17 distinct live values force spilling.
	src := "func main() {"
	for i := 0; i < 17; i++ {
		src += fmt.Sprintf(" x%d := d0.Temperature + %d", i, i)
	}
	src += " d0.Setting ="
	for i := 0; i < 17; i++ {
		if i > 0 {
			src += " +"
		}
		src += fmt.Sprintf(" x%d", i)
	}
	src += " }\n"

	dbCode, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() || err != nil {
		t.Fatalf("db compile: %v %v", diags.Diags, err)
	}
	stackCode, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{SpillStack: true})
	if diags.HasErrors() || err != nil {
		t.Fatalf("stack compile: %v %v", diags.Diags, err)
	}

	if n, m := countLines(dbCode), countLines(stackCode); n >= m {
		t.Errorf("db spills should be shorter: db=%d stack=%d", n, m)
	}
	if !strings.Contains(dbCode, " db ") {
		t.Errorf("db spill mode did not emit get/put db:\n%s", dbCode)
	}
	if strings.Contains(dbCode, "peek") || strings.Contains(dbCode, "poke") {
		t.Errorf("db spill mode still uses peek/poke:\n%s", dbCode)
	}

	runBoth := func(code string) *vm.Machine {
		m := vm.New()
		for i := 0; i < 6; i++ {
			m.Set(fmt.Sprintf("d%d", i), "Temperature", float64(i+1))
		}
		if err := m.Load(code); err != nil {
			t.Fatal(err)
		}
		if err := m.Run(500); err != nil && err != vm.ErrStepLimit {
			t.Fatalf("run: %v", err)
		}
		return m
	}
	a, b := runBoth(dbCode), runBoth(stackCode)
	if a.Get("d0", "Setting") != b.Get("d0", "Setting") {
		t.Errorf("db=%v stack=%v", a.Get("d0", "Setting"), b.Get("d0", "Setting"))
	}
	// x_i = 1 + i, sum(1..17) = 153.
	if got := a.Get("d0", "Setting"); got != 153 {
		t.Errorf("spilled sum = %v, want 153", got)
	}
}

// TestReservedIndirectRegs checks that reserveRegs keeps the allocator away
// from the reserved physical registers and that constant ireg/setIreg address
// them directly.
func TestReservedIndirectRegs(t *testing.T) {
	src := `func main() {
    reserveRegs(2, 4)
    ptr := 2
    setIreg(ptr, 10)
    ptr = ptr + 1
    setIreg(ptr, 20)
    ptr = ptr + 1
    setIreg(ptr, 30)
    d0.Setting = ireg(2) + ireg(3) + ireg(4)
}`
	code := mustCompile(t, src)
	if !strings.Contains(code, "move r2 10") || !strings.Contains(code, "move r3 20") ||
		!strings.Contains(code, "move r4 30") {
		t.Errorf("reserved registers not addressed directly:\n%s", code)
	}
	m := vm.New()
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 60 {
		t.Errorf("d0.Setting = %v, want 60\n%s", got, code)
	}
}

// TestIndirectRegsRuntimePointer checks that a runtime pointer emits rrN and
// that the pointed-to register is only touched indirectly.
func TestIndirectRegsRuntimePointer(t *testing.T) {
	src := `func main() {
    reserveRegs(2, 3)
    ptr := d0.Setting
    ptr = ptr + 2
    setIreg(ptr, 42)
    d0.Setting = ireg(ptr)
}`
	code := mustCompile(t, src)
	if !strings.Contains(code, "rr") {
		t.Errorf("runtime pointer should emit rrN:\n%s", code)
	}
	m := vm.New()
	m.Set("d0", "Setting", 0) // ptr = 2
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 42 {
		t.Errorf("d0.Setting = %v, want 42\n%s", got, code)
	}
}

// TestIndirectRegNoPropagation checks that a constant ireg read is not
// propagated across a setIreg that changes the register (it must be copied at
// the read point).
func TestIndirectRegNoPropagation(t *testing.T) {
	src := `func main() {
    reserveRegs(2, 2)
    setIreg(2, 1)
    a := ireg(2)
    setIreg(2, 5)
    b := ireg(2)
    d0.Setting = a*10 + b
}`
	code := mustCompile(t, src)
	m := vm.New()
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 15 {
		t.Errorf("d0.Setting = %v, want 15 (read propagated across setIreg?)\n%s", got, code)
	}
}

// TestSpillConvergence checks that the allocator converges on optimised code
// with high register pressure and shared subexpressions. It used to fail with
// "register allocation did not converge" because the spiller kept re-spilling
// the short-lived spill glue instead of the original long-lived values.
func TestSpillConvergence(t *testing.T) {
	src := `func main() {
    var a = 0
    var bb = 0
    var c = 0
    var d = 0
    var tx = 0
    var ty = 0
    var tz = 0
    a = get(db, 105)*get(db, 110) - get(db, 106)*get(db, 109)
    bb = get(db, 104)*get(db, 110) - get(db, 106)*get(db, 108)
    c = get(db, 104)*get(db, 109) - get(db, 105)*get(db, 108)
    d = get(db, 100)*a - get(db, 101)*bb + get(db, 102)*c
    tx = (a*get(db, 103) - (get(db, 101)*get(db, 110)-get(db, 102)*get(db, 109))*get(db, 107) + (get(db, 101)*get(db, 106)-get(db, 102)*get(db, 105))*get(db, 111)) / d
    ty = ((get(db, 100)*get(db, 110)-get(db, 102)*get(db, 108))*get(db, 107) - bb*get(db, 103) - (get(db, 100)*get(db, 106)-get(db, 102)*get(db, 104))*get(db, 111)) / d
    tz = (c*get(db, 103) - (get(db, 100)*get(db, 109)-get(db, 101)*get(db, 108))*get(db, 107) + (get(db, 100)*get(db, 105)-get(db, 101)*get(db, 104))*get(db, 111)) / d
    d0.Setting = tx + ty + tz
}`
	// The reads use high stack slots, so use the dynamic boundary.
	if _, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{DynamicStack: true}); diags.HasErrors() || err != nil {
		t.Fatalf("compile failed (allocator did not converge?): %v %v", diags.Diags, err)
	}
}

// TestLicmDoesNotHoistIndirectRegs checks that a computation reading a physical
// register indirectly is not hoisted out of a loop by licm (it is volatile).
func TestLicmDoesNotHoistIndirectRegs(t *testing.T) {
	src := `func main() {
    reserveRegs(2, 2)
    sp = 0
    push(3)
    push(7)
    x := 0
    label loop:
    v := pop()
    setIreg(2, v)
    x = ireg(2) * 2
    if sp != 0 { goto loop }
    d0.Setting = x
}`
	code := mustCompile(t, src)
	m := vm.New()
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(200); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	// Iterations: r2=7 -> x=14, r2=3 -> x=6.
	if got := m.Get("d0", "Setting"); got != 6 {
		t.Errorf("d0.Setting = %v, want 6 (licm hoisted an indirect read?)\n%s", got, code)
	}
}

// TestRedundantLoadAcrossDynamicWrite checks that a device read is not reused
// across a dynamic write that may target the same device.
func TestRedundantLoadAcrossDynamicWrite(t *testing.T) {
	src := `func main() {
    a := d0.Setting
    write(d0, LogicType.Setting, 99)
    b := d0.Setting
    d0.Setting = a + b
}`
	code := mustCompile(t, src)
	m := vm.New()
	m.Set("d0", "Setting", 1)
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	if got := m.Get("d0", "Setting"); got != 100 {
		t.Errorf("d0.Setting = %v, want 100 (stale load reused across dynamic write?)\n%s", got, code)
	}
}

// TestSizeReportsPressure checks that Size reports the peak register pressure.
func TestSizeReportsPressure(t *testing.T) {
	src := `func main() {
    a := d0.Temperature
    b := d1.Temperature
    c := d2.Temperature
    d0.Setting = a + b + c
}`
	rep, err := ic10.Size("t.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.PeakLive < 3 {
		t.Errorf("PeakLive = %d, want >= 3", rep.PeakLive)
	}
}

func TestPrivateStackDefaultAndPragma(t *testing.T) {
	src := "func main() { push(5)\n x := pop()\n d0.Setting = x }\n"
	// Single chip defaults to a private stack, so push/pop are eliminated.
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if strings.Contains(code, "push") || strings.Contains(code, "pop") {
		t.Errorf("private stack should eliminate push/pop:\n%s", code)
	}
	// The pragma keeps the stack shared.
	code, diags, err = ic10.Compile("t.icg", []byte("// icg: shared-stack\n"+src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "push") {
		t.Errorf("shared stack should keep push/pop:\n%s", code)
	}
}

func TestPrivateStackPromotesLoopState(t *testing.T) {
	src := []byte("func main() {\n  db.stack[0] = 0\n  for {\n    yield()\n    db.stack[0] = db.stack[0] + 1\n    d0.Setting = db.stack[0]\n  }\n}\n")
	priv, diags, err := ic10.Compile("t.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	shared, diags, err := ic10.Compile("t.icg", append([]byte("// icg: shared-stack\n"), src...))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if strings.Contains(priv, "db 0") {
		t.Errorf("private stack should promote slot 0 to a register:\n%s", priv)
	}
	if !strings.Contains(shared, "db 0") {
		t.Errorf("shared stack should keep slot 0 on the stack:\n%s", shared)
	}
	if n, m := strings.Count(priv, "\n"), strings.Count(shared, "\n"); n >= m {
		t.Errorf("promotion should not add lines: private=%d shared=%d", n, m)
	}
}

func TestRedundantDeviceWritesOption(t *testing.T) {
	src := []byte("func main() {\n  d0.On = 0\n  d1.On = 0\n  d0.On = 0\n}\n")
	off, diags, err := ic10.Compile("t.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if n := strings.Count(off, "s d0 On 0"); n != 2 {
		t.Errorf("default should keep both writes, got %d:\n%s", n, off)
	}
	on, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{RedundantDeviceWrites: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if n := strings.Count(on, "s d0 On 0"); n != 1 {
		t.Errorf("option should drop the repeat, got %d:\n%s", n, on)
	}
	if strings.Count(on, "\n") >= strings.Count(off, "\n") {
		t.Errorf("option should not add lines:\n%s", on)
	}

	// Cross-call: an inlined helper leaves one block per call, so the repeat is
	// not in a single basic block; the scan must follow the straight-line chain.
	helper := []byte("func Idle() {\n  d0.On = 0\n  d1.On = 0\n}\nfunc main() {\n  Idle()\n  Idle()\n}\n")
	hOff := mustCompile(t, string(helper))
	if n := strings.Count(hOff, "s d0 On 0"); n != 2 {
		t.Fatalf("helper default should keep both writes, got %d:\n%s", n, hOff)
	}
	hOn, diags, err := ic10.CompileWithOptions("t.icg", helper, ic10.Options{RedundantDeviceWrites: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if n := strings.Count(hOn, "s d0 On 0"); n != 1 {
		t.Errorf("option should dedupe across inlined calls, got %d:\n%s", n, hOn)
	}
	if n := strings.Count(hOn, "s d1 On 0"); n != 1 {
		t.Errorf("option should dedupe across inlined calls, got %d:\n%s", n, hOn)
	}
}

func TestRelJumpPicksShorterForm(t *testing.T) {
	var b strings.Builder
	b.WriteString("func main() {\n")
	for i := 0; i < 55; i++ {
		fmt.Fprintf(&b, "  d0.Setting = %d\n  d1.Setting = %d\n", i, i)
	}
	b.WriteString("  if d0.On { d1.On = 1 }\n  d2.On = 1\n}\n")
	src := []byte(b.String())
	abs, _, err := ic10.Compile("t.icg", src)
	if err != nil {
		t.Fatal(err)
	}
	rel, _, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{RelJump: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel) > len(abs) {
		t.Errorf("rel-jump grew the program: abs=%d rel=%d", len(abs), len(rel))
	}
	if !strings.Contains(rel, "breqz") && !strings.Contains(rel, "brne") {
		t.Errorf("expected a relative jump to be chosen when it is shorter:\n%s", rel)
	}

	// A small program: every relative jump is longer, so it must stay absolute.
	small := []byte("func main() { for { yield()\n if d0.On { d1.On = 1 } } }\n")
	sa, _, _ := ic10.Compile("t.icg", small)
	sr, _, _ := ic10.CompileWithOptions("t.icg", small, ic10.Options{RelJump: true})
	if len(sr) > len(sa) {
		t.Errorf("rel-jump grew the small program: abs=%d rel=%d", len(sa), len(sr))
	}
}

// A reserveRegs range that leaves no usable register cannot converge: each
// spill round doubles the work, so the allocator must fail fast with a clear
// message instead of running the round cap on an exponentially growing IR.
func TestAllReservedFailsFast(t *testing.T) {
	var b strings.Builder
	b.WriteString("func main() {\n    reserveRegs(0, 15)\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "    var x%d = get(d1, %d)\n", i, i)
	}
	var terms []string
	for i := 0; i < 30; i++ {
		terms = append(terms, fmt.Sprintf("x%d", i))
	}
	fmt.Fprintf(&b, "    d0.Setting = %s\n}\n", strings.Join(terms, " + "))
	start := time.Now()
	_, _, err := ic10.CompileResult("t.icg", []byte(b.String()), ic10.Options{DynamicStack: true})
	if err == nil || !strings.Contains(err.Error(), "did not converge") {
		t.Fatalf("expected a convergence error, got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("allocation took %v; it should fail fast", d)
	}
}

// A store to a shared housing stack must survive optimisation even when this
// program never reads it back: the chip is interrupted after its instruction
// budget, so another program can observe any intermediate value.
func TestSharedStackStoreNotDead(t *testing.T) {
	src := `// icg: shared-stack
func main() {
    var r0 = d0.Setting
    var r1 = 1
    label L:
    if r0 < r1 { goto M }
    put(db, 0, 2)
    goto L
    label M:
    put(db, 0, 3)
}
`
	res, diags, err := ic10.CompileResult("t.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(res.Code, "put db 0 2") {
		t.Fatalf("the reachable shared-stack store was dropped:\n%s", res.Code)
	}
}

// TestConstDeviceOperand checks that a constant device operand is a port only in
// the d0..d5 range. A larger constant is a device ReferenceId, which IC10 writes
// as a bare number (what readById/writeById emit too) — emitting `d<id>` would
// address a port that does not exist and fail at runtime.
func TestConstDeviceOperand(t *testing.T) {
	src := []byte("const p = 3\nconst id = 1550107\nfunc main() {\n\tp.On = 1\n\tid.Open = 1\n\tx := readById(id, LogicType.Open)\n\td0.Setting = x\n}\n")
	code, diags, err := ic10.Compile("t.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	for _, want := range []string{"s d3 On 1", "s 1550107 Open 1", "l r0 1550107 Open"} {
		if !strings.Contains(code, want) {
			t.Errorf("output missing %q:\n%s", want, code)
		}
	}
	if strings.Contains(code, "d1550107") {
		t.Errorf("a ReferenceId must not be emitted as a port:\n%s", code)
	}
}

// TestStringLogicType checks that a string literal names a logic type the same
// way `LogicType.On` does, matching the `batch.*` form. The name is validated at
// compile time (a typo warns with a suggestion) and emitted verbatim.
func TestStringLogicType(t *testing.T) {
	src := []byte("func main() {\n\tv := readById(1550107, \"Open\")\n\twriteById(1550107, \"Setting\", v)\n\td0.Setting = v\n}\n")
	code, diags, err := ic10.Compile("t.icg", src)
	if diags.HasErrors() || err != nil {
		t.Fatalf("compile: diags=%v err=%v", diags.Diags, err)
	}
	for _, want := range []string{"l r0 1550107 Open", "s 1550107 Setting r0"} {
		if !strings.Contains(code, want) {
			t.Errorf("output missing %q:\n%s", want, code)
		}
	}
	_, diags, _ = ic10.Compile("t.icg", []byte("func main() {\n\tv := readById(1550107, \"Seting\")\n\td0.Setting = v\n}\n"))
	found := false
	for _, d := range diags.Diags {
		if strings.Contains(d.Msg, "did you mean") {
			found = true
		}
	}
	if !found {
		t.Errorf("a misspelled string logic type should suggest the fix: %v", diags.Diags)
	}
}

// hasSetupHint reports whether the diagnostic bag carries the "consider
// --extract-setup" warning.
func hasSetupHint(diags *diag.Bag) bool {
	for _, d := range diags.Diags {
		if d.Code == "setup-extract" {
			return true
		}
	}
	return false
}

// TestSetupExtractHint: a program that is tight against a line limit but still
// fits gets pointed at --extract-setup (with the measured saving), while a
// program with room to spare, or one already compiled with the flag, stays quiet.
func TestSetupExtractHint(t *testing.T) {
	src := []byte("func main() {\n\td0.Mode = 1\n\td0.On = 1\n\td1.Mode = 2\n\td1.Lock = 1\n\tfor {\n\t\tyield()\n\t\td0.Setting = d1.Setting\n\t}\n}\n")

	// 8 lines normally, 4 with the extraction: tight at a 10-line limit, but it
	// still fits, so the compiler will not extract on its own.
	_, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{MaxLines: 10})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !hasSetupHint(diags) {
		t.Errorf("want a setup-extract hint, got %v", diags.Diags)
	}
	// The hint must carry the numbers, not just the flag name.
	found := false
	for _, d := range diags.Diags {
		if d.Code == "setup-extract" && strings.Contains(d.Msg, "cut the runtime to 4") {
			found = true
		}
	}
	if !found {
		t.Errorf("hint should name the saving, got %v", diags.Diags)
	}

	// Already extracted: nothing left to suggest.
	_, diags2, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{MaxLines: 10, ExtractSetup: true})
	if err != nil {
		t.Fatalf("compile --extract-setup: %v", err)
	}
	if hasSetupHint(diags2) {
		t.Errorf("hint must not repeat when --extract-setup is on: %v", diags2.Diags)
	}

	// Room to spare: stay quiet.
	_, diags3, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{MaxLines: 128})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if hasSetupHint(diags3) {
		t.Errorf("hint must not fire with room to spare: %v", diags3.Diags)
	}
}

// TestScoreGradesBothLimits: the grade comes from the worse of the two hard
// limits, D means one is exceeded, and a small program is an A.
func TestScoreGradesBothLimits(t *testing.T) {
	small, diags, err := ic10.CompileResult("t.icg", []byte("func main() {\n for {\n  yield()\n  d0.On = 1\n }\n}\n"), ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if sc := ic10.ScoreFor(small.Code, 128); sc.Grade != "A" {
		t.Errorf("small program graded %s, want A: %s", sc.Grade, sc.String())
	}
	// A small program whose inner loop makes the tick cost exceed the budget: a
	// 100-iteration loop is ~300 instructions per tick in a handful of lines.
	big := "func main() {\n for {\n  yield()\n  i := 0\n  for i < 100 {\n   d0.Setting = i\n   i = i + 1\n  }\n }\n}\n"
	over, diags, err := ic10.CompileResult("t.icg", []byte(big), ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile big: %v %v", diags.Diags, err)
	}
	sc := ic10.ScoreFor(over.Code, 128)
	if sc.Grade != "D" {
		t.Errorf("over-budget program graded %s, want D: %s", sc.Grade, sc.String())
	}
	// The same program with a roomy line limit is still D: the tick axis is the
	// worse one, so the line limit cannot buy a better grade.
	if sc2 := ic10.ScoreFor(over.Code, 100000); sc2.Grade != "D" {
		t.Errorf("grade should not improve by relaxing the line limit: %s", sc2.String())
	}
}

// TestJumpTableConditions pins the trigger: a tagged switch with >=8 *dense*
// integer cases whose bodies are a single assignment or call. Below the
// threshold, gapped values or a multi-statement body keep the comparison chain.
func TestJumpTableConditions(t *testing.T) {
	build := func(body string) string {
		code, diags, err := ic10.CompileWithOptions("t.icg", []byte("func main() {\n"+body+"}\n"), ic10.Options{JumpTable: true})
		if err != nil || diags.HasErrors() {
			t.Fatalf("compile: %v %v", diags.Diags, err)
		}
		return code
	}
	sw := func(cases string) string { return "    switch d0.Setting {\n" + cases + "    }\n" }

	seven := ""
	for i := 0; i < 7; i++ {
		seven += fmt.Sprintf("    case %d: d1.On = %d\n", i, i)
	}
	if c := build(sw(seven)); strings.Contains(c, "jr ") {
		t.Errorf("7 cases must stay a comparison chain:\n%s", c)
	}
	gapped := ""
	for i := 0; i < 8; i++ {
		gapped += fmt.Sprintf("    case %d: d1.On = %d\n", i*2, i)
	}
	if c := build(sw(gapped)); strings.Contains(c, "jr ") {
		t.Errorf("non-dense cases must stay a comparison chain:\n%s", c)
	}
	multi := ""
	for i := 0; i < 8; i++ {
		multi += fmt.Sprintf("    case %d:\n        d1.On = %d\n        d1.Mode = %d\n", i, i, i)
	}
	if c := build(sw(multi)); strings.Contains(c, "jr ") {
		t.Errorf("multi-statement bodies must stay a comparison chain:\n%s", c)
	}
	ok := ""
	for i := 0; i < 8; i++ {
		ok += fmt.Sprintf("    case %d: d1.On = %d\n", i, i)
	}
	if c := build(sw(ok)); !strings.Contains(c, "jr ") {
		t.Errorf("8 dense single-statement cases should become a jump table:\n%s", c)
	}
}

// TestRelJumpUsesRelativeFormWhenShorter pins what --rel-jump actually does: a
// branch whose target is far enough that the absolute line number is longer than
// the offset switches to br*; the target of br* is this line plus the offset
// (verified in game 2026-10-14: brgt on 0-based line 3 with offset 2 lands on
// line 5). Line count is unchanged either way.
func TestRelJumpUsesRelativeFormWhenShorter(t *testing.T) {
	src := "func main() {\n    n := 0\n    for {\n        yield()\n"
	for i := 0; i < 100; i++ {
		src += "        n = n + 1\n"
	}
	src += "        d4.Setting = n\n        if d3.Setting > 5 {\n            d0.Setting = 111\n        } else {\n            d0.Setting = 222\n        }\n    }\n}\n"

	abs, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	rel, diags, err := ic10.CompileWithOptions("t.icg", []byte(src), ic10.Options{RelJump: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile rel: %v %v", diags.Diags, err)
	}
	if !strings.Contains(abs, "ble ") {
		t.Errorf("the absolute build should branch with ble:\n%s", abs)
	}
	if !strings.Contains(rel, "brle ") {
		t.Errorf("--rel-jump should switch that far branch to brle:\n%s", rel)
	}
	if strings.Contains(abs, "brle ") {
		t.Errorf("the absolute build must not use br*:\n%s", abs)
	}
	if a, b := strings.Count(abs, "\n"), strings.Count(rel, "\n"); a != b {
		t.Errorf("--rel-jump should not change the line count: %d vs %d", a, b)
	}
}

// TestFastDispatchMatchesChainOnIngameProgram is the offline half of the
// testdata/bench/ingame/s30_dispatch_* rig scenarios: the same source compiled by
// the default chain and by --fast (case sorting + compare tree) must produce the
// same device writes for every tag those scenarios use, including the fractional,
// out-of-range and negative ones that have to fall to the default arm exactly
// like the chain. The rig half needs the game; this half runs everywhere.
func TestFastDispatchMatchesChainOnIngameProgram(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "bench", "ingame", "s30_dispatch.icg"))
	if err != nil {
		t.Skipf("corpus file: %v", err)
	}
	chain, diags, err := ic10.Compile("s30.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("chain: %v %v", diags.Diags, err)
	}
	fast, diags, err := ic10.CompileWithOptions("s30.icg", src, ic10.Options{Fast: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("fast: %v %v", diags.Diags, err)
	}
	if fast == chain {
		t.Fatal("--fast produced the same code; this test would prove nothing")
	}
	for _, tag := range []float64{0, 1, 5, 6, 7, 3.5, -1, 99} {
		init := map[[2]string]float64{{"d4", "Setting"}: tag}
		wa, ea := runWrites(chain, init)
		wb, eb := runWrites(fast, init)
		if ea || eb {
			t.Fatalf("tag %v: the program faulted (chain %v, fast %v)", tag, ea, eb)
		}
		// A cheaper dispatch simply completes more cycles within the shared step
		// limit, so compare the common prefix and require it to cover several
		// state transitions.
		n := len(wa)
		if len(wb) < n {
			n = len(wb)
		}
		if n < 40 {
			t.Fatalf("tag %v: only %d common writes, too short to compare", tag, n)
		}
		if strings.Join(wa[:n], "|") != strings.Join(wb[:n], "|") {
			t.Errorf("tag %v: writes differ\nchain %v\nfast  %v", tag, wa[:n], wb[:n])
		}
	}
}

// TestFastNeverWorseThanDefaultOnTheTickAxis pins the property the fast candidate
// pool is built around: the conservative (non-Fast lowering) pool is always run,
// so a --fast build cannot have a worse worst-case tick than the default build of
// the same source. That is what makes "score by tick under --fast" safe to adopt
// rather than a new way to lose to the default policy, and it is checked here on
// each switch shape (plain chain, sorted chain, compare tree) instead of being
// argued in a comment.
func TestFastNeverWorseThanDefaultOnTheTickAxis(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "testdata", "bench", "fast", "*.icg"))
	if err != nil || len(files) == 0 {
		t.Skip("no fast corpus")
	}
	worst := func(code string) int { return ic10.ScoreFor(code, 128).TickWorst }
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		plain, diags, err := ic10.Compile("t.icg", src)
		if err != nil || diags.HasErrors() {
			t.Fatalf("%s: %v %v", f, diags.Diags, err)
		}
		fast, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{Fast: true})
		if err != nil || diags.HasErrors() {
			t.Fatalf("%s (--fast): %v %v", f, diags.Diags, err)
		}
		if fw, dw := worst(fast), worst(plain); fw > dw {
			t.Errorf("%s: --fast worst tick %d > default %d", filepath.Base(f), fw, dw)
		}
	}
}

// TestDispatchTreePragma: `// icg: dispatch=tree` opts into the compare-tree
// switch dispatch in the default mode, so a file can take the tick win without
// --fast's other effects (unrolling, budget fallback). The size model still picks
// among the tree builds, the result must stay equivalent for fractional and
// out-of-range tags, and a switch that is not eligible gets a warning instead of
// a silent no-op.
func TestDispatchTreePragma(t *testing.T) {
	const body = "func main() {\n    for {\n        yield()\n        switch d0.Setting {\n" +
		"        case 0:\n            d1.On = 100\n" +
		"        case 1:\n            d1.On = 101\n" +
		"        case 2:\n            d1.On = 102\n" +
		"        case 3:\n            d1.On = 103\n" +
		"        case 4:\n            d1.On = 104\n" +
		"        case 5:\n            d1.On = 105\n" +
		"        default:\n            d1.On = -1\n        }\n    }\n}\n"
	plain, diags, err := ic10.Compile("t.icg", []byte(body))
	if err != nil || diags.HasErrors() {
		t.Fatalf("plain: %v %v", diags.Diags, err)
	}
	tree, diags, err := ic10.Compile("t.icg", []byte("// icg: dispatch=tree\n"+body))
	if err != nil || diags.HasErrors() {
		t.Fatalf("pragma: %v %v", diags.Diags, err)
	}
	if tree == plain {
		t.Fatal("the pragma had no effect")
	}
	if !strings.Contains(tree, "bge ") {
		t.Errorf("expected compare-tree nodes:\n%s", tree)
	}
	for _, tag := range []float64{0, 3, 5, -1, 6, 3.5, math.NaN()} {
		init := map[[2]string]float64{{"d0", "Setting"}: tag}
		wa, _ := runWrites(plain, init)
		wb, _ := runWrites(tree, init)
		n := len(wa)
		if len(wb) < n {
			n = len(wb)
		}
		if n < 20 {
			t.Fatalf("tag %v: only %d common writes", tag, n)
		}
		if strings.Join(wa[:n], "|") != strings.Join(wb[:n], "|") {
			t.Errorf("tag %v: pragma build differs\nplain %v\ntree  %v", tag, wa[:n], wb[:n])
		}
	}

	// Not eligible: warn, keep compiling.
	_, diags, err = ic10.Compile("t.icg", []byte("// icg: dispatch=tree\nfunc main() { d0.Setting = 1 }\n"))
	if err != nil || diags.HasErrors() {
		t.Fatalf("ineligible: %v %v", diags.Diags, err)
	}
	warned := false
	for _, d := range diags.Diags {
		if d.Code == "dispatch-tree-not-applied" {
			warned = true
		}
	}
	if !warned {
		t.Errorf("an ineligible switch must warn: %v", diags.Diags)
	}
}

// TestFoldBranchesRemovesConvergedDeviceTest: a device-set test whose two paths
// land on the same block cannot branch. Decompiled alias-switch blocks used to
// leave a `bdns` that jumped to the next line because foldBranches only looked
// at plain Br.
func TestFoldBranchesRemovesConvergedDeviceTest(t *testing.T) {
	src := `func main() {
    label L:
    r0 := d0.On
    if isUnset(d1) { goto A }
    if r0 > 2 { goto B }
    label A:
    goto B
    label B:
    d1.On = 1
    yield()
    goto L
}`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if strings.Contains(code, "bdns") || strings.Contains(code, "bdse") {
		t.Errorf("the converged device test should be gone:\n%s", code)
	}
}

// TestLICMKeepsDeviceReadsInTheLoop: a device read is how a program observes the
// outside world (another chip, a player, the device itself), so it is not
// loop-invariant. LICM used to hoist it when the loop had no yield or write,
// turning `l r0 d1 On; blez r0 wait` into a one-time read plus a spin on the
// stale value.
func TestLICMKeepsDeviceReadsInTheLoop(t *testing.T) {
	src := `func main() {
    d0.On = 1
    d0.Mode = 2
    label wait:
    r0 := d1.On
    if r0 <= 0 { goto wait }
    d1.Setting = 5
}`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	lines := strings.Split(strings.TrimRight(code, "\n"), "\n")
	readLine := -1
	for i, ln := range lines {
		if strings.HasPrefix(ln, "l ") && strings.HasSuffix(ln, "d1 On") {
			readLine = i
		}
	}
	if readLine < 0 {
		t.Fatalf("no device read in the output:\n%s", code)
	}
	loopsBack := false
	for _, ln := range lines {
		f := strings.Fields(ln)
		if len(f) < 2 || !strings.HasPrefix(f[0], "b") {
			continue
		}
		if f[len(f)-1] == strconv.Itoa(readLine) {
			loopsBack = true
		}
	}
	if !loopsBack {
		t.Errorf("the wait loop must branch back to the read (line %d), not spin on a hoisted value:\n%s", readLine, code)
	}
}

// TestSelectMinMaxUsesTheNativeInstruction: `if a < b { x = a } else { x = b }`
// lowers to a comparison plus a select. Both are one instruction, but the
// comparison has to be materialised first; IC10's min/max is a single
// instruction. Operands that may be NaN keep the long form (min/max propagate
// NaN while the comparison form picks Else).
func TestSelectMinMaxUsesTheNativeInstruction(t *testing.T) {
	build := func(setup string) string {
		src := `func main() {
    label loop:
    a := d0.Setting
    b := d1.Setting
    x := 0
    ` + setup + `
    d2.Setting = x
    yield()
    goto loop
}`
		code, diags, err := ic10.Compile("t.icg", []byte(src))
		if err != nil || diags.HasErrors() {
			t.Fatalf("compile: %v %v", err, diags.Diags)
		}
		return code
	}
	if code := build("if a < b { x = a } else { x = b }"); !strings.Contains(code, "min ") {
		t.Errorf("the min idiom should use `min`:\n%s", code)
	}
	if code := build("if a > b { x = a } else { x = b }"); !strings.Contains(code, "max ") {
		t.Errorf("the max idiom should use `max`:\n%s", code)
	}

	// A NaN operand keeps the comparison + select.
	src := `func main() {
    label loop:
    a := nan
    b := d1.Setting
    x := 0
    if a < b { x = a } else { x = b }
    d0.Setting = x
    yield()
    goto loop
}`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if strings.Contains(code, "min ") {
		t.Errorf("a NaN operand must not fold to min:\n%s", code)
	}
}

// Size must report every chip in a multi-chip program, matching each chip's
// compiled line count rather than only chips[0].
func TestSizeMultiChipReportsEachChip(t *testing.T) {
	src := []byte(`chip a {
    func main() { d0.On = 1 }
}
chip b {
    func helper(x num) num {
        y := x + 1
        z := y * 2
        return z
    }
    func main() {
        d1.Setting = helper(d2.Setting)
        d3.Setting = helper(d4.Setting)
    }
}
`)
	rep, err := ic10.Size("m.icg", src, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Chips) != 2 {
		t.Fatalf("chips = %d, want 2: %+v", len(rep.Chips), rep)
	}
	if rep.Chips[0].Name != "a" || rep.Chips[1].Name != "b" {
		t.Fatalf("chip names = %q, %q", rep.Chips[0].Name, rep.Chips[1].Name)
	}
	res, diags, err := ic10.CompileResult("m.icg", src, ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	for i, ch := range rep.Chips {
		want := strings.Count(res.Chips[i].Code, "\n")
		if ch.Total != want {
			t.Errorf("chip %s size total = %d, compiled lines = %d", ch.Name, ch.Total, want)
		}
	}
	if rep.Chips[0].Total >= rep.Chips[1].Total {
		t.Errorf("expected chip b (%d lines) to be larger than chip a (%d)", rep.Chips[1].Total, rep.Chips[0].Total)
	}
}
