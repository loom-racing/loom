package input

import (
	"context"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/calib"
	"github.com/loom-racing/loom/internal/module"
)

func start(t *testing.T, c *Calibrate) (*bus.Bus, *calib.Store, context.CancelFunc) {
	t.Helper()
	store, _ := calib.Open("")
	store.Set("throttle", calib.Axis{RawMin: 0, RawMax: 1000})
	b := bus.New()
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go c.Run(ctx, module.Env{Bus: b, Log: log, Calib: store})
	waitFor(t, b, "input.throttle", 0) // module started
	return b, store, cancel
}

func waitFor(t *testing.T, b *bus.Bus, name string, want float64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if u, ok := b.Get(name); ok && math.Abs(u.Value-want) < 1e-6 {
			return
		}
		if time.Now().After(deadline) {
			u, _ := b.Get(name)
			t.Fatalf("%s = %v, want %v", name, u.Value, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCalibrateLiveUpdateAndFailsafe(t *testing.T) {
	b, store, cancel := start(t, &Calibrate{Axes: []string{"throttle"}, Timeout: 80 * time.Millisecond})
	defer cancel()

	b.Set("input.throttle.raw", 500)
	waitFor(t, b, "input.throttle", 0.5)

	// Recalibrating applies to the current raw value right away.
	store.Set("throttle", calib.Axis{RawMin: 0, RawMax: 500})
	waitFor(t, b, "input.throttle", 1)

	// Raw stops arriving (keep it fresh for a bit first): output must drop to 0.
	for range 5 {
		b.Set("input.throttle.raw", 500)
		time.Sleep(20 * time.Millisecond)
	}
	if u, _ := b.Get("input.throttle"); u.Value != 1 {
		t.Fatalf("fresh input lost early: %v", u.Value)
	}
	waitFor(t, b, "input.throttle", 0)

	// And comes back as soon as the controller does.
	b.Set("input.throttle.raw", 250)
	waitFor(t, b, "input.throttle", 0.5)
}

func TestCalibrateLatency(t *testing.T) {
	b, _, cancel := start(t, &Calibrate{Axes: []string{"throttle"}, Timeout: time.Second})
	defer cancel()
	sub := b.Subscribe(16, "input.throttle")
	defer sub.Close()

	var worst time.Duration
	for i := range 200 {
		raw := float64(i%2) * 1000
		sent := time.Now()
		b.Set("input.throttle.raw", raw)
		for {
			batch := <-sub.C
			if batch[len(batch)-1].Value == raw/1000 {
				break
			}
		}
		worst = max(worst, time.Since(sent))
	}
	t.Logf("raw -> calibrated worst latency over 200 samples: %v", worst)
	if worst > 5*time.Millisecond {
		t.Errorf("worst latency %v", worst)
	}
}

// A late republish of an old raw value (a route profile reload) does not
// bring a timed-out axis back.
func TestCalibrateIgnoresOldValues(t *testing.T) {
	b, _, cancel := start(t, &Calibrate{Axes: []string{"throttle"}, Timeout: 50 * time.Millisecond})
	defer cancel()
	b.Publish(bus.Update{Name: "input.throttle.raw", Value: 800, Time: time.Now().Add(-time.Second)})
	time.Sleep(30 * time.Millisecond)
	if u, _ := b.Get("input.throttle"); u.Value != 0 {
		t.Fatalf("old raw value revived the axis: %v", u.Value)
	}
	b.Set("input.throttle.raw", 800)
	waitFor(t, b, "input.throttle", 0.8)
}
