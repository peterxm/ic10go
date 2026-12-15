package vm

import (
	"errors"
	"testing"
)

func TestStrictUnknownDeviceIDReturnsError(t *testing.T) {
	m := New()
	m.Strict = true
	if err := m.Load("s 99 On 1\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(10); err == nil || !errors.Is(err, ErrUnknownDeviceID) {
		t.Fatalf("got err %v, want ErrUnknownDeviceID", err)
	}
}

func TestPopPeekUpperBound(t *testing.T) {
	for _, src := range []string{"move sp 600\npop r0\n", "move sp 600\npeek r0\n"} {
		m := New()
		if err := m.Load(src); err != nil {
			t.Fatal(err)
		}
		if err := m.Run(10); err == nil || !errors.Is(err, ErrStackOverflow) {
			t.Fatalf("%q: got err %v, want ErrStackOverflow", src, err)
		}
	}
}

func TestWorldChipFindsSharedDevice(t *testing.T) {
	w := NewWorld()
	sensor := w.Device("sensor")
	sensor.Hash = 7
	sensor.Values["Setting"] = 42
	sensor.Values["ReferenceId"] = 77
	m := w.AddChip()
	if err := m.Load("lb r0 7 Setting 1\ns d0 Setting r0\nmove r1 77\nld r2 r1 Setting\ns d1 Setting r2\nhcf\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Run(20); err != nil && err != ErrStepLimit {
		t.Fatal(err)
	}
	if got := w.Get("d0", "Setting"); got != 42 {
		t.Fatalf("batch read got %v, want 42", got)
	}
	if got := w.Get("d1", "Setting"); got != 42 {
		t.Fatalf("id read got %v, want 42", got)
	}
}
