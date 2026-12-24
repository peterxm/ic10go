package main

import (
	"encoding/json"
	"strings"
	"testing"

	"ic10go/internal/testbench"
)

// TestParseWrite covers `set`/`get` operand parsing: port logic, the port's
// network connection (`dN:C` — a cable-network channel), device-by-id,
// including the id form with a connection (`id:N:C`), and slot accessors.
func TestParseWrite(t *testing.T) {
	cases := []struct {
		in    string
		port  string
		id    int // -1 when unset
		conn  int // -1 when unset
		slot  int // -1 when unset
		logic string
		value float64
	}{
		{"d1.Setting=10", "d1", -1, -1, -1, "Setting", 10},
		{"db.On=1", "db", -1, -1, -1, "On", 1},
		{"d1:0.Channel0=1", "d1:0", -1, -1, -1, "Channel0", 1},
		{"db:0.Channel3=0.5", "db:0", -1, -1, -1, "Channel3", 0.5},
		{"id:12327.Channel0=1", "", 12327, -1, -1, "Channel0", 1},
		{"id:12327:1.Channel7=2", "", 12327, 1, -1, "Channel7", 2},
		{"d2.slot[0].Occupied=1", "d2", -1, -1, 0, "Occupied", 1},
		{"db.slot[3].On=1", "db", -1, -1, 3, "On", 1},
		{"d1.slot[2].Open=0", "d1", -1, -1, 2, "Open", 0},
		{"id:12327.slot[5].Occupied=0.5", "", 12327, -1, 5, "Occupied", 0.5},
		{"id:12327:1.slot[4].Lock=1", "", 12327, 1, 4, "Lock", 1},
	}
	for _, c := range cases {
		w, ok := parseWrite(c.in)
		if !ok {
			t.Errorf("%q: parse failed", c.in)
			continue
		}
		if w.Port != c.port {
			t.Errorf("%q: port = %q, want %q", c.in, w.Port, c.port)
		}
		if c.id < 0 {
			if w.ID != nil {
				t.Errorf("%q: id = %d, want none", c.in, *w.ID)
			}
		} else if w.ID == nil || *w.ID != c.id {
			t.Errorf("%q: id = %v, want %d", c.in, w.ID, c.id)
		}
		if c.conn < 0 {
			if w.Conn != nil {
				t.Errorf("%q: conn = %d, want none", c.in, *w.Conn)
			}
		} else if w.Conn == nil || *w.Conn != c.conn {
			t.Errorf("%q: conn = %v, want %d", c.in, w.Conn, c.conn)
		}
		if c.slot < 0 {
			if w.Slot != nil {
				t.Errorf("%q: slot = %d, want none", c.in, *w.Slot)
			}
		} else if w.Slot == nil || *w.Slot != c.slot {
			t.Errorf("%q: slot = %v, want %d", c.in, w.Slot, c.slot)
		}
		if w.Logic != c.logic {
			t.Errorf("%q: logic = %q, want %q", c.in, w.Logic, c.logic)
		}
		if w.Value != c.value {
			t.Errorf("%q: value = %v, want %v", c.in, w.Value, c.value)
		}
	}
	for _, bad := range []string{
		"", "d1", "d1.Setting", "setting=1", "id:x.Channel0=1", "id:=1",
		"d2.slot[].Occupied=1", "d2.slot[-1].Occupied=1", "d2.slot[x].Occupied=1",
		"d2.slot[0]=1", "d2.slot[0].=1", "d2.slot[0].Occupied",
	} {
		if _, ok := parseWrite(bad); ok {
			t.Errorf("%q: expected parse to fail", bad)
		}
	}
}

func TestBenchDiffCollectsWritesAndChecksRegs(t *testing.T) {
	sc := &testbench.Scenario{
		Program: "x.icg",
		Cases: []testbench.Case{{
			Name: "writes and reg", Run: 1,
			Expect:    map[string]float64{"d0.Setting": 5},
			ExpectReg: map[string]float64{"r0": 7},
		}},
	}
	code := "move r0 7\ns d0 Setting 5\nyield"
	rep, err := benchDiff(sc, code, nil)
	if err != nil {
		t.Fatalf("benchDiff: %v", err)
	}
	if !rep.OK() || len(rep.Cases) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	c := rep.Cases[0]
	if len(c.Writes) != 1 || c.Writes[0].Port != "d0" || c.Writes[0].Logic != "Setting" {
		t.Fatalf("writes = %+v", c.Writes)
	}
	if c.Writes[0].Value == nil || float64(*c.Writes[0].Value) != 5 {
		t.Fatalf("write value = %+v", c.Writes[0].Value)
	}

	// ExpectReg is now checked in the VM too, with the scenario tolerance.
	sc.Cases[0].ExpectReg = map[string]float64{"r0": 8}
	rep, err = benchDiff(sc, code, nil)
	if err != nil {
		t.Fatalf("benchDiff: %v", err)
	}
	if rep.Failed != 1 || len(rep.Cases[0].Failures) != 1 || rep.Cases[0].Failures[0].Key != "r0" {
		t.Fatalf("expectReg mismatch not reported: %+v", rep)
	}
}

func TestCompareReportsMatches(t *testing.T) {
	real := &testbench.Report{Cases: []testbench.CaseResult{{
		Name: "ok", Passed: true,
		Writes: []testbench.WriteRecord{
			{Seq: 10, ID: 100, Device: "LED", Port: "d0", Logic: "Setting", Slot: -1, Value: numVal(5)},
		},
	}}, Passed: 1}
	vmRep := &testbench.Report{Cases: []testbench.CaseResult{{
		Name: "ok", Passed: true,
		Writes: []testbench.WriteRecord{
			{Port: "d0", Device: "d0", Logic: "Setting", Slot: -1, Value: numVal(5.0000001)},
		},
	}}, Passed: 1}
	d := compareReports(real, vmRep)
	if !d.Matched || d.MismatchedCases != 0 || d.WriteMismatches != 0 || d.AssertionMismatches != 0 {
		t.Fatalf("diff = %+v", d)
	}
	if !strings.Contains(d.String(), "match") {
		t.Errorf("human diff = %q", d.String())
	}
}

func TestCompareReportsMismatches(t *testing.T) {
	real := &testbench.Report{Cases: []testbench.CaseResult{{
		Name: "bad", Passed: false,
		Failures: []testbench.Failure{{Key: "d0.Setting", Want: "5", Got: "6"}},
		Writes: []testbench.WriteRecord{
			{Port: "d0", Logic: "Setting", Slot: -1, Value: numVal(6)},
			{Port: "d1", Logic: "On", Slot: -1, Value: numVal(1)},
		},
	}}, Failed: 1}
	vmRep := &testbench.Report{Cases: []testbench.CaseResult{{
		Name: "bad", Passed: true,
		Writes: []testbench.WriteRecord{
			{Port: "d0", Logic: "Setting", Slot: -1, Value: numVal(5)},
		},
	}}, Passed: 1}
	d := compareReports(real, vmRep)
	if d.Matched || d.MismatchedCases != 1 || d.AssertionMismatches != 1 || d.WriteMismatches != 2 {
		t.Fatalf("diff = %+v", d)
	}
	if len(d.Cases[0].Mismatches) == 0 {
		t.Errorf("mismatch details missing: %+v", d.Cases[0])
	}
	s := d.String()
	if !strings.Contains(s, "REAL vs VM") || !strings.Contains(s, "1/1 case") || !strings.Contains(s, "write #0") {
		t.Errorf("human diff = %q", s)
	}
}

func TestBenchRunExitCodes(t *testing.T) {
	okRep := &testbench.Report{Cases: []testbench.CaseResult{{Name: "ok", Passed: true}}, Passed: 1}
	failRep := &testbench.Report{Cases: []testbench.CaseResult{{Name: "bad", Passed: false}}, Failed: 1}
	envRep := &testbench.Report{Cases: []testbench.CaseResult{{Name: "rig", Env: true}}, EnvFailed: 1}
	vmFail := &testbench.Report{Cases: []testbench.CaseResult{{Name: "bad", Passed: false}}, Failed: 1}
	matched := &DiffResult{Matched: true}
	unmatched := &DiffResult{Matched: false}

	if rc := benchRunExit(okRep, false, nil, nil, ""); rc != 0 {
		t.Errorf("real ok without diff = %d, want 0", rc)
	}
	if rc := benchRunExit(failRep, false, nil, nil, ""); rc != 1 {
		t.Errorf("real assertion fail = %d, want 1", rc)
	}
	if rc := benchRunExit(envRep, false, nil, nil, ""); rc != 2 {
		t.Errorf("real env fail = %d, want 2", rc)
	}
	if rc := benchRunExit(okRep, true, okRep, matched, ""); rc != 0 {
		t.Errorf("real+vm match = %d, want 0", rc)
	}
	if rc := benchRunExit(okRep, true, vmFail, unmatched, ""); rc != 1 {
		t.Errorf("real pass, vm mismatch = %d, want 1", rc)
	}
	if rc := benchRunExit(okRep, true, okRep, matched, "load failed"); rc != 1 {
		t.Errorf("vm error = %d, want 1", rc)
	}
	if rc := benchRunExit(failRep, true, vmFail, matched, ""); rc != 1 {
		t.Errorf("both fail = %d, want 1", rc)
	}
	if rc := benchRunExit(envRep, true, vmFail, unmatched, "vm error"); rc != 2 {
		t.Errorf("real env fail must win over diff = %d, want 2", rc)
	}
}

func TestRunDiffJSONKeepsRealFields(t *testing.T) {
	rep := &testbench.Report{Cases: []testbench.CaseResult{{Name: "ok", Passed: true}}, Passed: 1}
	vmRep := &testbench.Report{Cases: []testbench.CaseResult{{Name: "ok", Passed: true}}, Passed: 1}
	b, err := json.Marshal(&runDiffJSON{Report: rep, VM: vmRep, Diff: compareReports(rep, vmRep)})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"cases", "passed", "failed", "vm", "diff"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("JSON missing %q: %s", key, b)
		}
	}
	if _, ok := obj["vmError"]; ok {
		t.Errorf("empty vmError should be omitted: %s", b)
	}
}

func numVal(v float64) *testbench.Num {
	n := testbench.Num(v)
	return &n
}

func TestSplitSlotSpec(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		spec string
		ok   bool
	}{
		{"3=1550107", 3, "1550107", true},
		{"0=Exterior Vent 01", 0, "Exterior Vent 01", true},
		{"=5", 0, "", false},
		{"5=", 0, "", false},
		{"x=5", 0, "", false},
		{"-1=5", 0, "", false},
		{"5", 0, "", false},
	}
	for _, c := range cases {
		n, spec, ok := splitSlotSpec(c.in)
		if ok != c.ok || (ok && (n != c.n || spec != c.spec)) {
			t.Errorf("splitSlotSpec(%q) = (%d, %q, %v), want (%d, %q, %v)", c.in, n, spec, ok, c.n, c.spec, c.ok)
		}
	}
}

func TestParseCountArg(t *testing.T) {
	if n, err := parseCountArg(nil, 1, "step count"); err != nil || n != 1 {
		t.Errorf("default = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := parseCountArg([]string{"7"}, 1, "step count"); err != nil || n != 7 {
		t.Errorf("7 = (%d, %v), want (7, nil)", n, err)
	}
	for _, bad := range [][]string{{"abc"}, {"-1"}, {"1.5"}} {
		if _, err := parseCountArg(bad, 1, "step count"); err == nil {
			t.Errorf("parseCountArg(%v) should fail loudly", bad)
		}
	}
}

func TestParseRunToArgs(t *testing.T) {
	line, max, err := parseRunToArgs([]string{"--line", "12", "--max", "50"})
	if err != nil || line != 12 || max != 50 {
		t.Errorf("flags = (%d, %d, %v), want (12, 50, nil)", line, max, err)
	}
	line, max, err = parseRunToArgs([]string{"9"})
	if err != nil || line != 9 || max != 20000 {
		t.Errorf("positional = (%d, %d, %v), want (9, 20000, nil)", line, max, err)
	}
	for _, bad := range [][]string{
		{"--line", "abc"},
		{"--line"},
		{"--max", "xyz"},
		{"--max", "0"},
		{"--max"},
		{"12x"},
		{"--bogus", "1"},
		{},
	} {
		if _, _, err := parseRunToArgs(bad); err == nil {
			t.Errorf("parseRunToArgs(%v) should fail loudly", bad)
		}
	}
}

func TestSortedKeysAndAllZero(t *testing.T) {
	m := map[int]int{5: 7, 0: 3, 3: 0}
	if got := sortedKeys(m); len(got) != 3 || got[0] != 0 || got[1] != 3 || got[2] != 5 {
		t.Errorf("sortedKeys = %v, want [0 3 5]", got)
	}
	if allZero(m) {
		t.Errorf("allZero(%v) = true, want false", m)
	}
	if !allZero(map[int]int{1: 0, 2: 0}) || allZero(map[int]int{}) {
		t.Errorf("allZero boundary wrong")
	}
}
