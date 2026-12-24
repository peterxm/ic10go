package ic10_test

import (
	"strings"
	"testing"

	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

// newBusWorld compiles a multi-chip bus program, wires each slot's access points
// (as `ic10c run` does) and returns the ready-to-run world.
func newBusWorld(t *testing.T, src string) *vm.World {
	t.Helper()
	res, diags, err := ic10.CompileResult("e2e.icg", []byte(src), ic10.Options{})
	if diags.HasErrors() {
		t.Fatalf("compile errors: %v", diags.Diags)
	}
	if err != nil {
		t.Fatal(err)
	}
	w := vm.NewWorld()
	for _, ch := range res.Chips {
		m := w.AddChip()
		if err := m.Load(ch.Code); err != nil {
			t.Fatalf("load chip %s: %v", ch.Name, err)
		}
	}
	busAccess := map[string][]string{}
	for _, ch := range res.Chips {
		for slot, conns := range ch.BusAccess {
			busAccess[slot] = append(busAccess[slot], conns...)
		}
	}
	for _, conns := range busAccess {
		w.Wire(conns...)
	}
	return w
}

// TestMultiChipBusDefault checks the default access point (`use`) is used when
// the slot is accessed without an inline `[dev][conn]`.
func TestMultiChipBusDefault(t *testing.T) {
	src := "bus B {\n    x num\n}\n" +
		"chip producer {\n    use B on db:0\n    func main() { for { yield(); B.x = d1.Pressure } }\n}\n" +
		"chip consumer {\n    use B on d2:1\n    func main() { for { yield(); d0.Setting = B.x } }\n}\n"
	w := newBusWorld(t, src)
	w.Set("d1", "Pressure", 123)
	if err := w.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := w.Get("d0", "Setting"); got != 123 {
		t.Errorf("consumer d0.Setting = %v, want 123 (default access point)", got)
	}
}

// TestMultiChipBusInline checks the inline access point `Bus.slot[dev][conn]`
// overrides the default and reaches the same channel.
func TestMultiChipBusInline(t *testing.T) {
	src := "bus B {\n    x num\n}\n" +
		"chip producer {\n    use B on db:0\n    func main() { for { yield(); B.x[d5][1] = d1.Pressure } }\n}\n" +
		"chip consumer {\n    func main() { for { yield(); d0.Setting = B.x[d3][0] } }\n}\n"
	w := newBusWorld(t, src)
	w.Set("d1", "Pressure", 123)
	if err := w.Run(50); err != nil && err != vm.ErrStepLimit {
		t.Fatalf("run: %v", err)
	}
	if got := w.Get("d0", "Setting"); got != 123 {
		t.Errorf("consumer d0.Setting = %v, want 123 (inline access point)", got)
	}
}

// `use` takes a single connection, and both use and inline bus access points
// must reject connection indices outside 0..7.
func TestBusConnectionGrammarAndRange(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{
			"multi use",
			"bus B {\n    x num\n}\nchip c {\n    use B on db:0, db:1\n    func main() { for { yield() } }\n}\n",
			"exactly one connection",
		},
		{
			"use conn high",
			"bus B {\n    x num\n}\nchip c {\n    use B on db:8\n    func main() { for { yield(); B.x = 1 } }\n}\n",
			"out of range",
		},
		{
			"inline conn high",
			"bus B {\n    x num\n}\nchip c {\n    func main() { for { yield(); B.x[d5][8] = 1 } }\n}\n",
			"out of range",
		},
	}
	for _, tc := range cases {
		_, diags, _ := ic10.Compile("t.icg", []byte(tc.src))
		found := false
		for _, d := range diags.Diags {
			if strings.Contains(d.Msg, tc.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: expected diagnostic containing %q, got %v", tc.name, tc.want, diags.Diags)
		}
	}
	valid := "bus B {\n    x num\n}\nchip c {\n    use B on db:7\n    func main() { for { yield(); B.x = 1; B.x[d2][0] = 2 } }\n}\n"
	if _, diags, err := ic10.Compile("t.icg", []byte(valid)); err != nil || diags.HasErrors() {
		t.Errorf("boundary connection 7 should compile: %v %v", err, diags.Diags)
	}
}
