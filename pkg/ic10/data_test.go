package ic10_test

import (
	"fmt"
	"strings"
	"testing"

	"ic10go/internal/codegen"
	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

const dataTableSrc = `data T = [10, 20, 30]

func main() {
    for {
        yield()
        d0.Setting = T[1]
    }
}
`

func TestDataTableIndexInLoopWithContinue(t *testing.T) {
	// A data-table read indexed by a loop variable, with a `continue`, must
	// compile. An unreachable predecessor used to erase the real dominators of
	// the body block; LICM then hoisted the index definition past one of its
	// uses and DCE deleted it, failing with an internal IR error.
	src := `data T = [10, 20, 30, 40]

func main() {
    for {
        i := d0.Setting
        if i < 0 || i >= 4 {
            continue
        }
        d1.Setting = T[i]
    }
}
`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "get ") {
		t.Errorf("runtime does not read the data segment:\n%s", code)
	}
}

// A `continue` inside a `switch` continues the enclosing loop (as in Go); a
// switch frame only supports `break`, so it is skipped when resolving the
// continue. This used to fail at lowering with "continue outside of loop".
func TestContinueInSwitch(t *testing.T) {
	src := `func main() {
    for {
        yield()
        s := 0
        for i := 0; i < 5; i++ {
            switch i {
            case 2:
                continue
            }
            s += i
        }
        d0.Setting = s
    }
}
`
	code, diags, err := ic10.Compile("t.icg", []byte(src))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	m := vm.New()
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(1000); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	// i = 0+1+3+4 = 8 (i == 2 is skipped by the continue).
	if got := m.Get("d0", "Setting"); got != 8 {
		t.Errorf("d0.Setting = %v, want 8", got)
	}
}

func TestDataTableCompile(t *testing.T) {
	code, diags, err := ic10.Compile("t.icg", []byte(dataTableSrc))
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "get ") {
		t.Errorf("runtime does not read the data segment:\n%s", code)
	}
	loader, err := ic10.DataLoader("t.icg", []byte(dataTableSrc))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(loader, "put db") {
		t.Errorf("loader missing writes:\n%s", loader)
	}
	if !ic10.HasData("t.icg", []byte(dataTableSrc)) {
		t.Error("HasData = false, want true")
	}
}

// runDataProgram runs the loader (if any), then the compiled runtime on a
// machine whose stack is preloaded from the loader.
func runDataProgram(t *testing.T, opts ic10.Options, withLoader bool, steps int) *vm.Machine {
	t.Helper()
	src := []byte(dataTableSrc)
	code, diags, err := ic10.CompileWithOptions("t.icg", src, opts)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	m := vm.New()
	m.Set("d0", "Setting", 7) // distinguishable from the value the program writes
	if withLoader {
		loader, err := ic10.DataLoaderWithOptions("t.icg", src, opts)
		if err != nil {
			t.Fatal(err)
		}
		lm := vm.New()
		if err := lm.Load(loader); err != nil {
			t.Fatal(err)
		}
		if err := lm.Run(100); err != nil && err != vm.ErrStepLimit {
			t.Fatal(err)
		}
		copy(m.Stack, lm.Stack)
	}
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < steps; i++ {
		if err := m.Run(1); err != nil && err != vm.ErrStepLimit {
			t.Fatal(err)
		}
	}
	return m
}

func TestDataTableEndToEnd(t *testing.T) {
	m := runDataProgram(t, ic10.Options{}, true, 300)
	if got := m.Get("d0", "Setting"); got != 20 {
		t.Errorf("d0.Setting = %v, want 20 (T[1])", got)
	}
}

func TestDataTableMissingHalts(t *testing.T) {
	m := runDataProgram(t, ic10.Options{}, false, 300)
	if got := m.Get("d0", "Setting"); got != 7 {
		t.Errorf("d0.Setting = %v, want 7 (chip should halt before writing)", got)
	}
}

func TestDataTableNoCheck(t *testing.T) {
	m := runDataProgram(t, ic10.Options{NoDataCheck: true}, false, 300)
	if got := m.Get("d0", "Setting"); got != 0 {
		t.Errorf("d0.Setting = %v, want 0 (T[1] reads an empty slot)", got)
	}
}

const tableSwitchSrc = `func main() {
    var i = 0
    for {
        yield()
        switch i table {
        case 0: db.Setting = 100; d0.Setting = 10
        case 1: db.Setting = 200; d0.Setting = 20
        case 2: db.Setting = 300; d0.Setting = 30
        }
        i = (i + 1) % 3
    }
}
`

func TestTableSwitch(t *testing.T) {
	src := []byte(tableSwitchSrc)
	code, diags, err := ic10.Compile("sw.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	loader, err := ic10.DataLoader("sw.icg", src)
	if err != nil {
		t.Fatal(err)
	}
	if loader == "" {
		t.Fatal("table switch produced no loader")
	}
	lm := vm.New()
	if err := lm.Load(loader); err != nil {
		t.Fatal(err)
	}
	if err := lm.Run(100); err != nil && err != vm.ErrStepLimit {
		t.Fatal(err)
	}
	m := vm.New()
	m.Device("db").Stack = lm.Device("db").Stack
	if err := m.Load(code); err != nil {
		t.Fatal(err)
	}
	seen := map[float64]bool{}
	for i := 0; i < 400; i++ {
		if err := m.Run(1); err != nil && err != vm.ErrStepLimit {
			t.Fatal(err)
		}
		seen[m.Get("d0", "Setting")] = true
	}
	for _, want := range []float64{10, 20, 30} {
		if !seen[want] {
			t.Errorf("table switch value %v never produced", want)
		}
	}
}

func TestTableSwitchRejectsNonDense(t *testing.T) {
	src := []byte(`func main() {
    switch d0.Setting table {
    case 1: d1.Setting = 10
    case 3: d1.Setting = 30
    }
}
`)
	_, diags, _ := ic10.Compile("bad.icg", src)
	if !diags.HasErrors() {
		t.Error("expected an error for non-dense table switch cases")
	}
}

func TestDataTableStackAccess(t *testing.T) {
	m := runDataProgram(t, ic10.Options{DataAccessStack: true}, true, 300)
	if got := m.Get("d0", "Setting"); got != 20 {
		t.Errorf("stack access: d0.Setting = %v, want 20", got)
	}
}

func TestDataTableStackAccessMissingHalts(t *testing.T) {
	m := runDataProgram(t, ic10.Options{DataAccessStack: true}, false, 300)
	if got := m.Get("d0", "Setting"); got != 7 {
		t.Errorf("stack access without data: d0.Setting = %v, want 7", got)
	}
}

func TestDataStatsWarning(t *testing.T) {
	base, size, _, warn := ic10.DataStats("t.icg", []byte(dataTableSrc), ic10.Options{})
	if base < 0 || size == 0 {
		t.Fatalf("DataStats = (%d,%d), want a data segment", base, size)
	}
	if warn != "" {
		t.Errorf("unexpected warning for a program without push/poke: %q", warn)
	}
	_, _, _, warn = ic10.DataStats("t.icg", []byte("data T = [1]\nfunc main() { poke(10, 5)\n for { yield()\n d0.Setting = T[0] } }\n"), ic10.Options{})
	if warn == "" {
		t.Error("expected a data-segment conflict warning")
	}
}

func TestMaxStackDepth(t *testing.T) {
	// A shared stack keeps the explicit push/pop for the depth analysis.
	src := []byte("// icg: shared-stack\nfunc main() { for { yield()\n push(1); push(2); pop(); pop() } }\n")
	d, unbounded, err := ic10.MaxStackDepth("x.icg", src, ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if unbounded || d != 2 {
		t.Errorf("bounded push: depth=%d unbounded=%v, want 2/false", d, unbounded)
	}

	src = []byte("// icg: shared-stack\nfunc main() { for { yield()\n push(1) } }\n")
	if _, unbounded, _ := ic10.MaxStackDepth("x.icg", src, ic10.Options{}); !unbounded {
		t.Error("push inside a loop should be unbounded")
	}
}

func TestDataTableMiddleLayout(t *testing.T) {
	m := runDataProgram(t, ic10.Options{DataLayout: "middle"}, true, 300)
	if got := m.Get("d0", "Setting"); got != 20 {
		t.Errorf("middle layout: d0.Setting = %v, want 20", got)
	}
	base, size, _, _ := ic10.DataStats("t.icg", []byte(dataTableSrc), ic10.Options{DataLayout: "middle"})
	if base != 256 || size != 4 {
		t.Errorf("middle layout: base=%d size=%d, want 256/4", base, size)
	}
}

func TestDataUnsafeSkipsCheck(t *testing.T) {
	src := []byte(dataTableSrc)
	code, diags, err := ic10.CompileWithOptions("t.icg", src, ic10.Options{Unsafe: true})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if strings.Contains(code, "9999") {
		t.Errorf("unsafe runtime still emits the halt check:\n%s", code)
	}
	// Without the loader it reads an empty slot (0) instead of halting.
	m := runDataProgram(t, ic10.Options{Unsafe: true}, false, 300)
	if got := m.Get("d0", "Setting"); got != 0 {
		t.Errorf("unsafe without data: d0.Setting = %v, want 0", got)
	}
}

const autoTableSrc = `func main() {
    var i = 0
    for {
        yield()
        switch i {
        case 0: d0.Setting = 10; d1.Setting = 100
        case 1: d0.Setting = 20; d1.Setting = 200
        case 2: d0.Setting = 30; d1.Setting = 300
        case 3: d0.Setting = 40; d1.Setting = 400
        case 4: d0.Setting = 50; d1.Setting = 500
        }
        i = (i + 1) % 5
    }
}
`

func TestAutoTable(t *testing.T) {
	// Off by default: a plain switch stays a comparison chain.
	plain, _, err := ic10.Compile("a.icg", []byte(autoTableSrc))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "get ") {
		t.Errorf("plain switch was tabled without --auto-table:\n%s", plain)
	}

	// On: it becomes a data-segment lookup with a loader.
	opts := ic10.Options{AutoTable: true}
	code, diags, err := ic10.CompileWithOptions("a.icg", []byte(autoTableSrc), opts)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "get ") {
		t.Errorf("--auto-table did not produce a lookup:\n%s", code)
	}
	loader, err := ic10.DataLoaderWithOptions("a.icg", []byte(autoTableSrc), opts)
	if err != nil || loader == "" {
		t.Fatalf("loader = %q, err=%v", loader, err)
	}
	m := runDataProgram(t, opts, true, 0)
	_ = m
}

func TestAutoTableCount(t *testing.T) {
	opts := ic10.Options{AutoTable: true}
	base, _, auto, _ := ic10.DataStats("a.icg", []byte(autoTableSrc), opts)
	if base < 0 || auto != 1 {
		t.Errorf("DataStats = base %d auto %d, want a data segment and 1 auto-tabled switch", base, auto)
	}
	// Without AutoTable nothing is tabled.
	if base, _, auto, _ := ic10.DataStats("a.icg", []byte(autoTableSrc), ic10.Options{}); base >= 0 || auto != 0 {
		t.Errorf("without AutoTable: base %d auto %d, want -1/0", base, auto)
	}
}

func TestDataTableEnumLiteral(t *testing.T) {
	src := []byte("data L = [LogicType.Open, 0, LogicType.Setting]\nfunc main() { d0.Setting = L[0] }\n")
	loader, err := ic10.DataLoader("e.icg", src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(loader, "LogicType.Open") || !strings.Contains(loader, "LogicType.Setting") {
		t.Errorf("loader should emit the enum names verbatim:\n%s", loader)
	}
	code, diags, err := ic10.Compile("e.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "get ") {
		t.Errorf("runtime should read the data table:\n%s", code)
	}
}

func TestSplitLoader(t *testing.T) {
	if got := ic10.SplitLoader(""); got != nil {
		t.Errorf("empty loader = %v, want nil", got)
	}
	one := "put db 0 1\nput db 1 2\n"
	if got := ic10.SplitLoader(one); len(got) != 1 || got[0] != one {
		t.Errorf("small loader = %q, want one chunk", got)
	}
	var b strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "put db %d %d\n", i, i)
	}
	chunks := ic10.SplitLoaderLines(b.String(), 128)
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3", len(chunks))
	}
	var joined strings.Builder
	for i, c := range chunks {
		if n := strings.Count(c, "\n"); n > 128 {
			t.Errorf("chunk %d has %d lines, want <= 128", i, n)
		}
		joined.WriteString(c)
	}
	if joined.String() != b.String() {
		t.Errorf("chunks do not rejoin to the original loader")
	}

	// A custom line limit changes the chunk size.
	custom := ic10.SplitLoaderLines(b.String(), 256)
	if len(custom) != 2 {
		t.Fatalf("custom chunks = %d, want 2", len(custom))
	}
	for i, c := range custom {
		if n := strings.Count(c, "\n"); n > 256 {
			t.Errorf("custom chunk %d has %d lines, want <= 256", i, n)
		}
	}

	// SplitLoader uses the configured default line limit.
	if got := ic10.SplitLoader(b.String()); len(got) != len(ic10.SplitLoaderLines(b.String(), ic10.LimitsOf().Lines)) {
		t.Errorf("SplitLoader default = %d chunks, want the LimitsOf().Lines chunking", len(got))
	}
}

func TestConstantDataReadFolds(t *testing.T) {
	src := []byte("data T = [11, 22, 33]\nfunc main() {\n  for { yield()\n    d0.Setting = T[0]\n  }\n}\n")
	code, diags, err := ic10.Compile("t.icg", src)
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if !strings.Contains(code, "s d0 Setting 11") {
		t.Errorf("constant data read should fold to the literal:\n%s", code)
	}
	if strings.Contains(code, "509") {
		t.Errorf("folded read should not address the table:\n%s", code)
	}
}

// dataSrcWithValues builds a program with a data table of n values, whose
// loader needs roughly n+1 lines.
func dataSrcWithValues(n int) []byte {
	var b strings.Builder
	b.WriteString("data T = [")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%d", i)
	}
	b.WriteString("]\nfunc main() { d0.Setting = T[d1.Setting] }\n")
	return []byte(b.String())
}

func TestLargeDataLoaderSplits(t *testing.T) {
	// More table values than the line limit, so the loader must be split.
	res, diags, err := ic10.CompileResult("t.icg", dataSrcWithValues(ic10.LimitsOf().Lines+44), ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if len(res.Loaders) < 2 {
		t.Fatalf("loaders = %d, want >= 2", len(res.Loaders))
	}
	maxLines := ic10.LimitsOf().Lines
	for i, c := range res.Loaders {
		if n := strings.Count(c, "\n"); n > maxLines {
			t.Errorf("loader chunk %d has %d lines, want <= %d", i, n, maxLines)
		}
	}
}

func TestLargeDataLoaderCustomLimit(t *testing.T) {
	res, diags, err := ic10.CompileResult("t.icg", dataSrcWithValues(200), ic10.Options{MaxLines: 64})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", diags.Diags, err)
	}
	if len(res.Loaders) < 4 {
		t.Fatalf("loaders = %d, want >= 4 with MaxLines=64", len(res.Loaders))
	}
	for i, c := range res.Loaders {
		if n := strings.Count(c, "\n"); n > 64 {
			t.Errorf("loader chunk %d has %d lines, want <= 64", i, n)
		}
	}
}

// Stats counts per-line length in characters (runes), while Bytes remains the
// UTF-8 byte size.
func TestStatsLineLengthCountsRunes(t *testing.T) {
	line := "s d0 Setting " + strings.Repeat("中", 5)
	st := ic10.StatsOf(line + "\n")
	if st.MaxLineLen != len("s d0 Setting ")+5 {
		t.Errorf("MaxLineLen = %d, want %d characters", st.MaxLineLen, len("s d0 Setting ")+5)
	}
	if st.Bytes != len(line) {
		t.Errorf("Bytes = %d, want %d", st.Bytes, len(line))
	}
}

// SplitLoaderWithLimits must make every chunk satisfy lines, bytes AND per-line
// character limits, and reject a single line that cannot fit.
func TestSplitLoaderWithLimitsAllBudgets(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&b, "put db %d 1234567890\n", i)
	}
	loader := b.String()
	limits := codegen.Limits{Lines: 4, Bytes: 80, LineLen: 25}
	chunks, err := ic10.SplitLoaderWithLimits(loader, limits)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want multiple chunks", len(chunks))
	}
	var joined strings.Builder
	for i, c := range chunks {
		if err := codegen.ValidateWith(c, limits); err != nil {
			t.Errorf("chunk %d violates limits: %v\n%s", i, err, c)
		}
		joined.WriteString(c)
	}
	if joined.String() != loader {
		t.Errorf("chunks do not rejoin to the original loader")
	}
	if _, err := ic10.SplitLoaderWithLimits("put db 1 "+strings.Repeat("9", 100)+"\n", codegen.Limits{Lines: 10, LineLen: 30}); err == nil {
		t.Error("expected an error for a single line exceeding the per-line limit")
	}
}
