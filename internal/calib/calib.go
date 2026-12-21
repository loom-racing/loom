// Package calib holds axis calibrations (pedals, handbrake) and the
// input.calibrate module that applies them: raw sensor value -> range ->
// deadzones -> response curve -> smoothing -> 0..1.
//
// Calibrations live in their own file (calibration.toml next to the config),
// written by the UI, so they can be tuned live while driving.
package calib

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/BurntSushi/toml"
)

// Axis is one axis calibration. Values are fractions of the travel (0..1).
type Axis struct {
	RawMin       float64     `toml:"raw_min" json:"raw_min"`
	RawMax       float64     `toml:"raw_max" json:"raw_max"`
	Invert       bool        `toml:"invert" json:"invert"`
	DeadzoneLow  float64     `toml:"deadzone_low" json:"deadzone_low"`
	DeadzoneHigh float64     `toml:"deadzone_high" json:"deadzone_high"`
	Curve        [][]float64 `toml:"curve,omitempty" json:"curve"` // [x, y] points; empty = linear
	SmoothingMs  float64     `toml:"smoothing_ms" json:"smoothing_ms"`
}

// Default is used for axes that were never calibrated: a 12-bit ADC.
func Default() Axis { return Axis{RawMin: 0, RawMax: 4095} }

func (a Axis) Validate() error {
	switch {
	case a.RawMin == a.RawMax:
		return errors.New("raw range is empty (raw_min == raw_max)")
	case a.DeadzoneLow < 0 || a.DeadzoneLow > 0.45 || a.DeadzoneHigh < 0 || a.DeadzoneHigh > 0.45:
		return errors.New("deadzones must be between 0 and 0.45")
	case a.SmoothingMs < 0 || a.SmoothingMs > 1000:
		return errors.New("smoothing must be 0..1000 ms")
	case len(a.Curve) > 32:
		return errors.New("curve has more than 32 points")
	}
	prevX := -1.0
	for i, p := range a.Curve {
		if len(p) != 2 || p[0] < 0 || p[0] > 1 || p[1] < 0 || p[1] > 1 {
			return fmt.Errorf("curve point %d must be [x, y] within 0..1", i)
		}
		if p[0] <= prevX {
			return errors.New("curve points must have increasing x")
		}
		prevX = p[0]
	}
	return nil
}

// Normalize maps raw to 0..1 through range, invert and deadzones (no curve).
func (a Axis) Normalize(raw float64) float64 {
	if a.RawMax == a.RawMin {
		return 0
	}
	n := (raw - a.RawMin) / (a.RawMax - a.RawMin)
	if a.Invert {
		n = 1 - n
	}
	n = clamp01(n)
	span := 1 - a.DeadzoneLow - a.DeadzoneHigh
	switch {
	case n <= a.DeadzoneLow:
		return 0
	case n >= 1-a.DeadzoneHigh:
		return 1
	default:
		return (n - a.DeadzoneLow) / span
	}
}

// Shape applies the response curve to a normalized value. The curve is
// piecewise linear through its points, anchored at (0,0) and (1,1) unless
// points at x=0 / x=1 say otherwise.
func (a Axis) Shape(n float64) float64 {
	if len(a.Curve) == 0 {
		return n
	}
	pts := a.Curve
	if pts[0][0] > 0 {
		pts = append([][]float64{{0, 0}}, pts...)
	}
	if pts[len(pts)-1][0] < 1 {
		pts = append(pts, []float64{1, 1})
	}
	i := sort.Search(len(pts), func(i int) bool { return pts[i][0] >= n })
	if i == 0 {
		return clamp01(pts[0][1])
	}
	p0, p1 := pts[i-1], pts[min(i, len(pts)-1)]
	if p1[0] == p0[0] {
		return clamp01(p1[1])
	}
	t := (n - p0[0]) / (p1[0] - p0[0])
	return clamp01(p0[1] + t*(p1[1]-p0[1]))
}

// Apply is Shape(Normalize(raw)): the axis output without smoothing.
func (a Axis) Apply(raw float64) float64 { return a.Shape(a.Normalize(raw)) }

func clamp01(v float64) float64 { return math.Min(1, math.Max(0, v)) }

// Store holds all calibrations and persists them.
type Store struct {
	path string

	mu      sync.RWMutex
	axes    map[string]Axis
	version uint64
	watch   []chan struct{}
}

type file struct {
	Axis map[string]Axis `toml:"axis"`
}

// DefaultPath is $XDG_CONFIG_HOME/loom/calibration.toml.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "loom", "calibration.toml")
}

// Open loads the store from path; a missing file is an empty store.
func Open(path string) (*Store, error) {
	s := &Store{path: path, axes: map[string]Axis{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if _, err := toml.Decode(string(data), &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, a := range f.Axis {
		if err := a.Validate(); err != nil {
			return nil, fmt.Errorf("%s: axis %s: %w", path, name, err)
		}
		s.axes[name] = a
	}
	return s, nil
}

// Get returns an axis calibration, or the default for unknown axes.
func (s *Store) Get(name string) (Axis, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.axes[name]
	if !ok {
		return Default(), false
	}
	return a, true
}

// All returns a copy of every stored calibration.
func (s *Store) All() map[string]Axis {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Axis, len(s.axes))
	for k, v := range s.axes {
		out[k] = v
	}
	return out
}

// Set validates, stores and saves an axis calibration, then notifies
// watchers so running modules pick it up immediately.
func (s *Store) Set(name string, a Axis) error {
	if err := a.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	s.axes[name] = a
	s.version++
	err := s.save()
	watch := append([]chan struct{}(nil), s.watch...)
	s.mu.Unlock()
	for _, c := range watch {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	return err
}

// Watch returns a channel that receives after every change.
func (s *Store) Watch() <-chan struct{} {
	c := make(chan struct{}, 1)
	s.mu.Lock()
	s.watch = append(s.watch, c)
	s.mu.Unlock()
	return c
}

// save writes the file atomically. Caller holds mu.
func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString("# Written by loom's calibration page. Raw values come from the CAN decoder.\n\n")
	if err := toml.NewEncoder(&buf).Encode(file{Axis: s.axes}); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
