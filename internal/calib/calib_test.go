package calib

import (
	"math"
	"path/filepath"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestNormalizeRangeInvertDeadzones(t *testing.T) {
	a := Axis{RawMin: 1000, RawMax: 3000}
	for raw, want := range map[float64]float64{500: 0, 1000: 0, 2000: 0.5, 3000: 1, 4000: 1} {
		if got := a.Apply(raw); !near(got, want) {
			t.Errorf("raw %v -> %v, want %v", raw, got, want)
		}
	}

	a.Invert = true
	if got := a.Apply(1500); !near(got, 0.75) {
		t.Errorf("inverted 1500 -> %v", got)
	}

	// Load cell pedal mounted backwards: raw_min > raw_max also works.
	b := Axis{RawMin: 3000, RawMax: 1000}
	if got := b.Apply(1500); !near(got, 0.75) {
		t.Errorf("reversed range 1500 -> %v", got)
	}

	// 10% low and high deadzone: 0..0.1 -> 0, 0.9..1 -> 1, linear between.
	c := Axis{RawMin: 0, RawMax: 100, DeadzoneLow: 0.1, DeadzoneHigh: 0.1}
	for raw, want := range map[float64]float64{5: 0, 10: 0, 50: 0.5, 90: 1, 95: 1, 30: 0.25} {
		if got := c.Apply(raw); !near(got, want) {
			t.Errorf("deadzone raw %v -> %v, want %v", raw, got, want)
		}
	}
}

func TestCurve(t *testing.T) {
	a := Axis{RawMin: 0, RawMax: 1, Curve: [][]float64{{0.5, 0.25}}} // progressive
	for n, want := range map[float64]float64{0: 0, 0.25: 0.125, 0.5: 0.25, 0.75: 0.625, 1: 1} {
		if got := a.Apply(n); !near(got, want) {
			t.Errorf("curve %v -> %v, want %v", n, got, want)
		}
	}
	// Explicit endpoints: brake that starts at 10% output.
	b := Axis{RawMin: 0, RawMax: 1, Curve: [][]float64{{0, 0.1}, {1, 0.9}}}
	if got := b.Apply(0); !near(got, 0.1) {
		t.Errorf("explicit start -> %v", got)
	}
	if got := b.Apply(1); !near(got, 0.9) {
		t.Errorf("explicit end -> %v", got)
	}
}

func TestValidate(t *testing.T) {
	bad := []Axis{
		{RawMin: 1, RawMax: 1},
		{RawMax: 1, DeadzoneLow: 0.5},
		{RawMax: 1, SmoothingMs: -1},
		{RawMax: 1, Curve: [][]float64{{0.5, 0.5}, {0.4, 0.6}}},
		{RawMax: 1, Curve: [][]float64{{0.5}}},
		{RawMax: 1, Curve: [][]float64{{0.5, 1.5}}},
	}
	for i, a := range bad {
		if a.Validate() == nil {
			t.Errorf("bad axis %d accepted: %+v", i, a)
		}
	}
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestStorePersistsAndNotifies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loom", "calibration.toml")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := s.Get("throttle"); ok || a.RawMax != Default().RawMax {
		t.Fatalf("unknown axis = %+v %v", a, ok)
	}
	w := s.Watch()
	want := Axis{RawMin: 120, RawMax: 3900, DeadzoneLow: 0.02, Curve: [][]float64{{0.5, 0.3}}, SmoothingMs: 5}
	if err := s.Set("throttle", want); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	default:
		t.Fatal("watcher not notified")
	}
	if err := s.Set("brake", Axis{RawMin: 1, RawMax: 1}); err == nil {
		t.Fatal("invalid axis stored")
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := s2.Get("throttle")
	if !ok || got.RawMax != 3900 || got.DeadzoneLow != 0.02 || len(got.Curve) != 1 || got.Curve[0][1] != 0.3 {
		t.Fatalf("reloaded %+v %v", got, ok)
	}
}
