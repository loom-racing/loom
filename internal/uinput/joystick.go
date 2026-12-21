package uinput

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "uinput.joystick",
		Description: "Virtual joystick driven by bus signals (pedals, shifter, handbrake)",
		New:         newJoystick,
	})
}

// AxisMap drives a joystick axis from a signal.
type AxisMap struct {
	Signal string  `toml:"signal"`
	Axis   string  `toml:"axis"` // x, y, z, rx, ry, rz, throttle, rudder, wheel, gas, brake
	Min    float64 `toml:"min"`  // signal value for the axis minimum (default 0)
	Max    float64 `toml:"max"`  // signal value for the axis maximum (default 1)
	code   uint16
}

// ButtonMap drives a button from a signal. The button is pressed while
// signal == equals (when set), else while signal >= threshold (default 0.5).
type ButtonMap struct {
	Signal    string   `toml:"signal"`
	Button    int      `toml:"button"` // 1-based
	Equals    *float64 `toml:"equals"`
	Threshold *float64 `toml:"threshold"`
	code      uint16
}

// Joystick is the uinput.joystick module.
type Joystick struct {
	Name            string
	Vendor, Product uint16
	Axes            []AxisMap
	Buttons         []ButtonMap
	// Timeout returns a signal's axis/button to neutral (axis minimum,
	// released) when it hasn't updated for this long: a shifter that drops
	// off the bus must not leave a gear engaged. 0 disables it.
	Timeout time.Duration
}

type joystickOptions struct {
	Name    string        `toml:"device_name"`
	Vendor  uint16        `toml:"vendor"`
	Product uint16        `toml:"product"`
	Timeout time.Duration `toml:"timeout"`
	Axes    []AxisMap     `toml:"axis"`
	Buttons []ButtonMap   `toml:"button"`
}

func newJoystick(decode module.DecodeFunc) (module.Module, error) {
	opts := joystickOptions{
		// pid.codes test VID/PID: free to use, unlikely to clash with a real
		// device that a game has special handling for.
		Name: "loom Joystick", Vendor: 0x1209, Product: 0x0001,
	}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	j := &Joystick{Name: opts.Name, Vendor: opts.Vendor, Product: opts.Product, Timeout: opts.Timeout}
	usedAxis := map[uint16]bool{}
	for i, a := range opts.Axes {
		code, ok := AxisCodes[strings.ToLower(a.Axis)]
		if !ok {
			return nil, fmt.Errorf("axis #%d: unknown axis %q", i+1, a.Axis)
		}
		if usedAxis[code] {
			return nil, fmt.Errorf("axis %q mapped twice", a.Axis)
		}
		usedAxis[code] = true
		if a.Signal == "" {
			return nil, fmt.Errorf("axis %q: signal is required", a.Axis)
		}
		if a.Min == 0 && a.Max == 0 {
			a.Max = 1
		}
		if a.Min == a.Max {
			return nil, fmt.Errorf("axis %q: min == max", a.Axis)
		}
		a.code = code
		j.Axes = append(j.Axes, a)
	}
	usedBtn := map[uint16]bool{}
	for i, b := range opts.Buttons {
		code, err := ButtonCode(b.Button)
		if err != nil {
			return nil, fmt.Errorf("button #%d: %w", i+1, err)
		}
		if usedBtn[code] {
			return nil, fmt.Errorf("button %d mapped twice", b.Button)
		}
		usedBtn[code] = true
		if b.Signal == "" {
			return nil, fmt.Errorf("button %d: signal is required", b.Button)
		}
		b.code = code
		j.Buttons = append(j.Buttons, b)
	}
	if len(j.Axes) == 0 && len(j.Buttons) == 0 {
		return nil, errors.New("no axes or buttons configured")
	}
	return j, nil
}

// spec builds the device description. udev only tags a device as a joystick
// (and SDL/Proton only pick it up) if it has joystick buttons, so button 1
// is always declared.
func (j *Joystick) spec() Spec {
	s := Spec{Name: j.Name, Vendor: j.Vendor, Product: j.Product}
	for _, a := range j.Axes {
		s.Axes = append(s.Axes, a.code)
	}
	s.Buttons = []uint16{btnTrigger}
	for _, b := range j.Buttons {
		if b.code != btnTrigger {
			s.Buttons = append(s.Buttons, b.code)
		}
	}
	return s
}

func (a *AxisMap) value(v float64) int32 {
	n := (v - a.Min) / (a.Max - a.Min)
	n = math.Min(1, math.Max(0, n))
	return int32(math.Round(n * AxisMax))
}

func (b *ButtonMap) pressed(v float64) bool {
	if b.Equals != nil {
		return math.Abs(v-*b.Equals) < 1e-6
	}
	th := 0.5
	if b.Threshold != nil {
		th = *b.Threshold
	}
	return v >= th
}

// state tracks what the device currently reports, to emit only changes.
type state struct {
	j       *Joystick
	axes    map[uint16]int32
	buttons map[uint16]bool
}

func newState(j *Joystick) *state {
	return &state{j: j, axes: map[uint16]int32{}, buttons: map[uint16]bool{}}
}

// neutral marks a signal whose source went silent (see Joystick.Timeout).
var neutral = math.NaN()

// events returns the events needed to reflect the given signal values.
// A NaN value puts the axis at its minimum / releases the button.
func (s *state) events(values map[string]float64) []Event {
	var evs []Event
	for i := range s.j.Axes {
		a := &s.j.Axes[i]
		v, ok := values[a.Signal]
		if !ok {
			continue
		}
		var raw int32
		if !math.IsNaN(v) {
			raw = a.value(v)
		}
		if s.axes[a.code] != raw {
			s.axes[a.code] = raw
			evs = append(evs, Abs(a.code, raw))
		}
	}
	for i := range s.j.Buttons {
		b := &s.j.Buttons[i]
		v, ok := values[b.Signal]
		if !ok {
			continue
		}
		if p := !math.IsNaN(v) && b.pressed(v); s.buttons[b.code] != p {
			s.buttons[b.code] = p
			evs = append(evs, Key(b.code, p))
		}
	}
	return evs
}

func (j *Joystick) signals() []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range j.Axes {
		if !seen[a.Signal] {
			seen[a.Signal] = true
			out = append(out, a.Signal)
		}
	}
	for _, b := range j.Buttons {
		if !seen[b.Signal] {
			seen[b.Signal] = true
			out = append(out, b.Signal)
		}
	}
	return out
}

// staleValues returns NaN for every signal that is missing or older than
// Timeout, so events() returns them to neutral.
func (j *Joystick) staleValues(b *bus.Bus, names []string, now time.Time) map[string]float64 {
	out := map[string]float64{}
	for _, name := range names {
		if u, ok := b.Get(name); !ok || now.Sub(u.Time) > j.Timeout {
			out[name] = neutral
		}
	}
	return out
}

func (j *Joystick) Run(ctx context.Context, env module.Env) error {
	dev, err := Create(j.spec())
	if err != nil {
		return err
	}
	defer dev.Close()
	env.Log.Info("virtual joystick created", "name", j.Name, "device", dev.EventNode(),
		"axes", len(j.Axes), "buttons", len(j.Buttons))

	names := j.signals()
	sub := env.Bus.Subscribe(1024, names...)
	defer sub.Close()

	st := newState(j)
	initial := map[string]float64{}
	for _, u := range env.Bus.Snapshot(names...) {
		initial[u.Name] = u.Value
	}
	if j.Timeout > 0 {
		for k, v := range j.staleValues(env.Bus, names, time.Now()) {
			initial[k] = v
		}
	}
	if err := dev.Emit(st.events(initial)...); err != nil {
		return err
	}

	var check <-chan time.Time
	if j.Timeout > 0 {
		t := time.NewTicker(max(j.Timeout/4, 5*time.Millisecond))
		defer t.Stop()
		check = t.C
	}
	values := map[string]float64{}
	for {
		select {
		case <-ctx.Done():
			return nil
		case batch := <-sub.C:
			clear(values)
			for _, u := range batch {
				values[u.Name] = u.Value
			}
			if err := dev.Emit(st.events(values)...); err != nil {
				return fmt.Errorf("emit: %w", err)
			}
		case now := <-check:
			if stale := j.staleValues(env.Bus, names, now); len(stale) > 0 {
				if err := dev.Emit(st.events(stale)...); err != nil {
					return fmt.Errorf("emit: %w", err)
				}
			}
		}
	}
}
