// Package input turns raw controller signals into game inputs: the
// input.calibrate module applies axis calibrations from the calib store.
package input

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/calib"
	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "input.calibrate",
		Description: "Calibrate raw axes (input.<axis>.raw -> input.<axis>, 0..1)",
		New:         newModule,
	})
}

// Calibrate reads input.<axis>.raw and publishes input.<axis>.
//
// Fail-safe: if an axis' raw value stops updating for Timeout (controller
// unplugged, firmware hung, bus off) its output drops to 0, so a lost pedal
// board can never hold the throttle open.
type Calibrate struct {
	Axes    []string
	Timeout time.Duration
}

func newModule(decode module.DecodeFunc) (module.Module, error) {
	opts := struct {
		Axes    []string      `toml:"axes"`
		Timeout time.Duration `toml:"timeout"`
	}{Timeout: 100 * time.Millisecond}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	if len(opts.Axes) == 0 {
		return nil, errors.New(`axes is required, e.g. axes = ["throttle", "brake", "clutch"]`)
	}
	return &Calibrate{Axes: opts.Axes, Timeout: opts.Timeout}, nil
}

func RawSignal(axis string) string { return "input." + axis + ".raw" }
func OutSignal(axis string) string { return "input." + axis }

type axisState struct {
	name     string
	cal      calib.Axis
	raw      float64
	hasRaw   bool
	rawTime  time.Time
	out      float64
	outTime  time.Time
	failsafe bool
}

func (c *Calibrate) Run(ctx context.Context, env module.Env) error {
	if env.Calib == nil {
		return errors.New("no calibration store")
	}
	byRaw := map[string]*axisState{}
	var names []string
	for _, a := range c.Axes {
		cal, _ := env.Calib.Get(a)
		byRaw[RawSignal(a)] = &axisState{name: a, cal: cal}
		names = append(names, RawSignal(a))
	}
	sub := env.Bus.Subscribe(1024, names...)
	defer sub.Close()
	changed := env.Calib.Watch()

	// Start every axis at 0 so the joystick exists with sane values.
	for _, st := range byRaw {
		env.Bus.Set(OutSignal(st.name), 0)
		st.failsafe = true
	}

	check := time.NewTicker(10 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil

		case batch := <-sub.C:
			var out []bus.Update
			for _, u := range batch {
				st := byRaw[u.Name]
				if st == nil {
					continue
				}
				// A stored value republished late (a route profile
				// reload keeps its input's time) must not revive an axis.
				if c.Timeout > 0 && time.Since(u.Time) > c.Timeout {
					continue
				}
				st.raw, st.hasRaw, st.rawTime = u.Value, true, u.Time
				if st.failsafe {
					st.failsafe = false
					st.outTime = time.Time{} // no smoothing from the fail-safe 0
					env.Log.Info("axis live", "axis", st.name)
				}
				out = append(out, st.update(u.Time))
			}
			env.Bus.Publish(out...)

		case <-changed:
			var out []bus.Update
			for _, st := range byRaw {
				st.cal, _ = env.Calib.Get(st.name)
				if st.hasRaw && !st.failsafe {
					st.outTime = time.Time{}
					out = append(out, st.update(time.Now()))
				}
			}
			env.Bus.Publish(out...)

		case now := <-check.C:
			for _, st := range byRaw {
				if !st.failsafe && c.Timeout > 0 && now.Sub(st.rawTime) > c.Timeout {
					st.failsafe = true
					st.out = 0
					env.Bus.Set(OutSignal(st.name), 0)
					env.Log.Warn("axis input lost, output forced to 0", "axis", st.name, "after", c.Timeout)
				}
			}
		}
	}
}

// update computes the output for the current raw value, applying
// time-based exponential smoothing.
func (st *axisState) update(now time.Time) bus.Update {
	target := st.cal.Apply(st.raw)
	if st.cal.SmoothingMs > 0 && !st.outTime.IsZero() {
		dt := now.Sub(st.outTime).Seconds()
		alpha := 1 - math.Exp(-dt/(st.cal.SmoothingMs/1000))
		st.out += alpha * (target - st.out)
	} else {
		st.out = target
	}
	st.outTime = now
	return bus.Update{Name: OutSignal(st.name), Value: st.out, Time: now}
}
