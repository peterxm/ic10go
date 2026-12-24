package ic10_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ic10go/pkg/ic10"
)

const jsonDataSrc = `
const N = 2
data T = [10, 20]
func main() {
    for {
        yield()
        d0.On = T[0]
    }
}
`

const jsonPlainSrc = `
func main() {
    for {
        yield()
        d0.On = 1
    }
}
`

func TestBuildJSONSuccessWithData(t *testing.T) {
	res, err := ic10.BuildJSON("t.icg", []byte(jsonDataSrc), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.APIVersion != ic10.APIVersion {
		t.Errorf("apiVersion = %d, want %d", res.APIVersion, ic10.APIVersion)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if res.Code == "" {
		t.Fatal("code is empty")
	}
	if len(res.Lines) != res.Stats.Lines {
		t.Errorf("lines=%d, stats.lines=%d", len(res.Lines), res.Stats.Lines)
	}
	if !res.Data.Needed {
		t.Fatal("data.needed = false, want true")
	}
	if res.Data.Loader == "" {
		t.Error("data.loader is empty")
	}
	if res.Data.Start <= 0 || res.Data.End < res.Data.Start {
		t.Errorf("bad data range [%d..%d]", res.Data.Start, res.Data.End)
	}
	if res.Data.Sentinel != res.Data.Start {
		t.Errorf("sentinel=%d, start=%d", res.Data.Sentinel, res.Data.Start)
	}
	if res.Data.Access != "get" || res.Data.Layout != "top" {
		t.Errorf("access=%q layout=%q", res.Data.Access, res.Data.Layout)
	}
	if res.Limits != ic10.LimitsOf() {
		t.Errorf("limits = %+v", res.Limits)
	}
	if len(res.Diagnostics) != 0 {
		t.Errorf("unexpected diagnostics: %+v", res.Diagnostics)
	}
	assertJSONFields(t, res, "apiVersion", "ok", "code", "lines", "data", "chips", "stats", "limits", "tick", "score", "lineMap", "diagnostics")
	if res.Tick == nil || res.Tick.Limit != 128 || res.Tick.Cost <= 0 {
		t.Errorf("tick = %+v, want a positive per-tick cost at limit 128", res.Tick)
	}
	if len(res.LineMap) != res.Stats.Lines+1 {
		t.Errorf("lineMap length = %d, want %d", len(res.LineMap), res.Stats.Lines+1)
	}
	// The map follows instructions: `yield()` maps to line 6, the store to line
	// 7 (source string coordinates); the data-check prologue is attributed to
	// main's declaration (line 4).
	if got := res.LineMap[3]; got != 6 {
		t.Errorf("lineMap[3] (yield) = %d, want 6", got)
	}
	if got := res.LineMap[4]; got != 7 {
		t.Errorf("lineMap[4] (s d0 On 10) = %d, want 7", got)
	}
}

func TestLimitsForOverrides(t *testing.T) {
	got := ic10.LimitsFor(ic10.Options{MaxLines: 200, MaxBytes: 9000, MaxLineLen: 120})
	want := ic10.Limits{Lines: 200, Bytes: 9000, MaxLine: 120, Regs: 16}
	if got != want {
		t.Fatalf("LimitsFor = %+v, want %+v", got, want)
	}
	t.Setenv("IC10C_MAX_LINES", "256")
	if got := ic10.LimitsFor(ic10.Options{}); got.Lines != 256 {
		t.Fatalf("env override: got %d lines, want 256", got.Lines)
	}
	if got := ic10.LimitsFor(ic10.Options{MaxLines: 10}); got.Lines != 10 {
		t.Fatalf("explicit option should win over env: got %d, want 10", got.Lines)
	}
}

func TestBuildJSONCustomLimits(t *testing.T) {
	res, err := ic10.BuildJSON("t.icg", []byte(jsonPlainSrc), ic10.Options{MaxLines: 512, MaxBytes: 1 << 20, MaxLineLen: 200})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if res.Limits.Lines != 512 || res.Limits.Bytes != 1<<20 || res.Limits.MaxLine != 200 {
		t.Fatalf("limits = %+v, want 512 / %d / 200", res.Limits, 1<<20)
	}
}

func TestBuildJSONSetupLoader(t *testing.T) {
	var b strings.Builder
	b.WriteString("func main() {\n")
	for i := 0; i < 2; i++ {
		for _, logic := range []string{"On", "Mode", "Setting"} {
			fmt.Fprintf(&b, "    d%d.%s = 1\n", i, logic)
		}
	}
	b.WriteString("    for {\n")
	// Just over the line limit, so the setup writes are hoisted into a loader.
	for i := 0; i < ic10.LimitsOf().Lines-4; i++ {
		b.WriteString("        yield()\n")
	}
	b.WriteString("    }\n}\n")

	res, err := ic10.BuildJSON("s.icg", []byte(b.String()), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if !res.Data.Needed || !res.Data.Setup {
		t.Fatalf("data.needed=%v setup=%v, want both true", res.Data.Needed, res.Data.Setup)
	}
	if !strings.Contains(res.Data.Loader, "s d0 Mode 1") {
		t.Errorf("loader missing the hoisted setup write:\n%s", res.Data.Loader)
	}
	if strings.Contains(res.Code, "s d0 Mode 1") {
		t.Errorf("setup write was not removed from the runtime:\n%s", res.Code)
	}
}

func TestBuildJSONDataWithSetup(t *testing.T) {
	src := "data T = [1, 2]\nfunc main() { d0.Mode = 1; d0.On = 1; for { yield(); d1.On = T[0] } }\n"
	res, err := ic10.BuildJSON("ds.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if !res.Data.Needed || !res.Data.Setup {
		t.Fatalf("data.needed=%v setup=%v, want both true", res.Data.Needed, res.Data.Setup)
	}
	if !strings.Contains(res.Data.Loader, "s d0 Mode 1") {
		t.Errorf("loader missing the hoisted setup write:\n%s", res.Data.Loader)
	}
	if strings.Contains(res.Code, "s d0 Mode 1") {
		t.Errorf("setup write was not hoisted out of the runtime:\n%s", res.Code)
	}
}

func TestBuildJSONNoData(t *testing.T) {
	res, err := ic10.BuildJSON("t.icg", []byte(jsonPlainSrc), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if res.Data.Needed {
		t.Errorf("data.needed = true, want false")
	}
	if res.Data.Loader != "" {
		t.Errorf("data.loader = %q, want empty", res.Data.Loader)
	}
	if res.Lines == nil {
		t.Error("lines is nil, want empty array")
	}
}

func TestBuildJSONSyntaxError(t *testing.T) {
	res, err := ic10.BuildJSON("bad.icg", []byte("func main() {\n    x :=\n}\n"), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK {
		t.Fatal("ok = true, want false")
	}
	if res.Code != "" {
		t.Errorf("code = %q, want empty", res.Code)
	}
	if len(res.Diagnostics) == 0 {
		t.Fatal("no diagnostics")
	}
	d := res.Diagnostics[0]
	if d.Severity != "error" {
		t.Errorf("severity = %q", d.Severity)
	}
	if d.Range.Start.Line == 0 {
		t.Error("diagnostic has no position")
	}
}

func TestBuildJSONWarningCode(t *testing.T) {
	src := "func main() {\n    for {\n        yield()\n        d0.Bogus = 1\n    }\n}\n"
	res, err := ic10.BuildJSON("warn.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("got %d diagnostics, want 1: %+v", len(res.Diagnostics), res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Severity != "warning" || d.Code != "unknown-logic-type" {
		t.Errorf("got severity=%q code=%q", d.Severity, d.Code)
	}
	if !strings.Contains(d.Message, "Bogus") {
		t.Errorf("message = %q", d.Message)
	}
}

func TestBuildJSONNoMain(t *testing.T) {
	res, err := ic10.BuildJSON("nomain.icg", []byte("func foo() {}\n"), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK {
		t.Fatal("ok = true, want false")
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0].Code != "no-main" {
		t.Fatalf("diagnostics = %+v", res.Diagnostics)
	}
}

func TestBuildJSONDataOptions(t *testing.T) {
	res, err := ic10.BuildJSON("t.icg", []byte(jsonDataSrc), ic10.Options{
		DataAccessStack: true,
		DataLayout:      "middle",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Data.Access != "stack" || res.Data.Layout != "middle" {
		t.Errorf("access=%q layout=%q", res.Data.Access, res.Data.Layout)
	}
	if !strings.HasPrefix(res.Data.Loader, "poke ") {
		t.Errorf("loader does not use poke: %q", res.Data.Loader)
	}
}

// assertJSONFields marshals v and checks the top-level object has exactly the
// given keys, so accidental schema changes are caught.
func assertJSONFields(t *testing.T, v any, keys ...string) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Errorf("missing JSON field %q", k)
		}
	}
	if len(m) != len(keys) {
		t.Errorf("JSON has %d fields, want %d: %v", len(m), len(keys), m)
	}
}

func TestBuildJSONChips(t *testing.T) {
	src := "chip a {\n    func main() { d0.On = 1 }\n}\nchip b {\n    func main() { d1.On = 2 }\n}\n"
	res, err := ic10.BuildJSON("m.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if len(res.Chips) != 2 {
		t.Fatalf("chips = %d, want 2", len(res.Chips))
	}
	if res.Chips[0].Name != "a" || res.Chips[1].Name != "b" {
		t.Errorf("chip names = %q, %q", res.Chips[0].Name, res.Chips[1].Name)
	}
	if !strings.Contains(res.Chips[1].Code, "s d1 On 2") {
		t.Errorf("chip b code:\n%s", res.Chips[1].Code)
	}
}

// Each chip's JSON carries its own data segment/loader; a chip without data
// reports data.needed=false even when a later chip needs a loader.
func TestBuildJSONPerChipData(t *testing.T) {
	src := `chip a {
    func main() { d0.On = 1 }
}
chip b {
    data T = [10, 20]
    func main() { for { yield(); d1.Setting = T[0] } }
}
`
	res, err := ic10.BuildJSON("m.icg", []byte(src), ic10.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("ok = false, diagnostics: %+v", res.Diagnostics)
	}
	if len(res.Chips) != 2 {
		t.Fatalf("chips = %d, want 2", len(res.Chips))
	}
	a, b := res.Chips[0].Data, res.Chips[1].Data
	if a.Needed || a.Loader != "" || a.Start != 0 || a.End != 0 {
		t.Errorf("first chip should have no data/loader: %+v", a)
	}
	if !b.Needed || b.Loader == "" || !strings.Contains(b.Loader, "put db") {
		t.Errorf("second chip should have a loader: %+v", b)
	}
	if b.Sentinel == 0 || b.Start != b.Sentinel || b.End < b.Start {
		t.Errorf("second chip data range is incomplete: %+v", b)
	}
	if b.Access != "get" || b.Layout != "top" {
		t.Errorf("second chip access/layout = %q/%q", b.Access, b.Layout)
	}
	// Top-level fields remain compatible (mirroring the first chip).
	if res.Data.Needed || res.Data.Loader != "" {
		t.Errorf("top-level data should still mirror the first chip: %+v", res.Data)
	}
}
