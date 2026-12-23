package codec

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

func values(m map[string]float64) Lookup {
	return func(s string) (float64, bool) { v, ok := m[s]; return v, ok }
}

func frameByID(t *testing.T, d *Definition, id uint32) *FrameDef {
	t.Helper()
	for i := range d.Frames {
		if d.Frames[i].ID == id {
			return &d.Frames[i]
		}
	}
	t.Fatalf("frame %X not in definition", id)
	return nil
}

func TestRX8Definition(t *testing.T) {
	d, err := LoadDefinition("rx8")
	if err != nil {
		t.Fatal(err)
	}

	// 0x201: 4000 rpm -> 15400 = 0x3C28; 100 km/h -> (100+100)*100 - 49 = 19951 = 0x4DEF.
	f := frameByID(t, d, 0x201).Encode(values(map[string]float64{
		"car.rpm": 4000, "car.speed": 100 / 3.6,
	}))
	if got, want := f.String(), "201#3C2800004DEF0000"; got != want {
		t.Errorf("0x201 = %s, want %s", got, want)
	}

	// Clamping: 11000 rpm * 3.85 = 42350 = 0xA56E; 83.05 m/s * 360 + 9951 = 39849 = 0x9BA9.
	f = frameByID(t, d, 0x201).Encode(values(map[string]float64{"car.rpm": 99999, "car.speed": 500}))
	if got, want := f.String(), "201#A56E00009BA90000"; got != want {
		t.Errorf("clamped 0x201 = %s, want %s", got, want)
	}

	// 0x420 with no signals: defaults give normal temp, oil at L (engine off), no lights.
	f = frameByID(t, d, 0x420).Encode(values(nil))
	if got, want := f.String(), "420#85000000000000"; got != want {
		t.Errorf("idle 0x420 = %s, want %s", got, want)
	}
	// Hot: 125 °C -> raw 175 = 0xAF (hot zone); oil needle normal, battery light.
	f = frameByID(t, d, 0x420).Encode(values(map[string]float64{
		"car.water_temp": 125, "car.rpm": 3000, "car.light.battery": 1,
	}))
	if got, want := f.String(), "420#AF000000010040"; got != want {
		t.Errorf("hot 0x420 = %s, want %s", got, want)
	}

	// 0x212: handbrake + abs.
	f = frameByID(t, d, 0x212).Encode(values(map[string]float64{"car.light.handbrake": 1, "car.light.abs": 1}))
	if got, want := f.String(), "212#000000004800"; got != want {
		t.Errorf("0x212 = %s, want %s", got, want)
	}

	// 0x231 gear map.
	for gear, want := range map[float64]string{-1: "231#0200", 0: "231#0300", 3: "231#3080", 9: "231#0300"} {
		f = frameByID(t, d, 0x231).Encode(values(map[string]float64{"car.gear": gear}))
		if f.String() != want {
			t.Errorf("gear %v = %s, want %s", gear, f.String(), want)
		}
	}
}

func TestFieldLayouts(t *testing.T) {
	d, err := ParseDefinition(`
[[frame]]
id = 0x10
length = 4
period = "10ms"
  [[frame.field]]
  value = 0x1234
  byte = 0
  bits = 16
  order = "little"
  [[frame.field]]
  value = 5
  byte = 2
  bit = 4
  bits = 3
  [[frame.field]]
  value = 1
  byte = 3
  bit = 0
  invert = true
  [[frame.field]]
  value = 1
  byte = 3
  bit = 1
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Frames[0].Encode(values(nil)).String(); got != "010#34125002" {
		t.Fatalf("got %s", got)
	}
}

func TestValidation(t *testing.T) {
	bad := map[string]string{
		"past end":     "[[frame]]\nid=1\nlength=1\nperiod=\"1s\"\n[[frame.field]]\nvalue=1\nbyte=1\n",
		"crosses byte": "[[frame]]\nid=1\nlength=2\nperiod=\"1s\"\n[[frame.field]]\nvalue=1\nbit=6\nbits=4\n",
		"unaligned":    "[[frame]]\nid=1\nlength=2\nperiod=\"1s\"\n[[frame.field]]\nvalue=1\nbit=1\nbits=16\n",
		"no source":    "[[frame]]\nid=1\nlength=1\nperiod=\"1s\"\n[[frame.field]]\nbyte=0\n",
		"id range":     "[[frame]]\nid=0x800\nlength=1\nperiod=\"1s\"\n",
		"length":       "[[frame]]\nid=1\nlength=9\nperiod=\"1s\"\n",
	}
	for name, text := range bad {
		if _, err := ParseDefinition(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestModuleSendsFramesAndHandlesStaleSignals(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	hub := can.NewHub()
	tx := can.NewPort("rig", "virtual:encoder-test", log)
	mon := can.NewPort("mon", "virtual:encoder-test", log)
	hub.Add(tx)
	hub.Add(mon)
	go hub.Run(ctx)
	for !tx.Status().Up || !mon.Status().Up {
		time.Sleep(5 * time.Millisecond)
	}
	sub := mon.Subscribe(64, func(f can.Frame) bool { return f.ID == 0x201 })
	defer sub.Close()

	b := bus.New()
	m, err := newEncoder(func(v any) error {
		o := v.(*struct {
			CAN        string        `toml:"can"`
			Definition string        `toml:"definition"`
			Stale      time.Duration `toml:"stale"`
		})
		o.Definition = "rx8"
		o.Stale = 100 * time.Millisecond
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b.Set("car.rpm", 4000)
	go m.Run(ctx, module.Env{Bus: b, Log: log, CAN: hub})

	next := func() can.Frame {
		select {
		case f := <-sub.C:
			return f
		case <-time.After(time.Second):
			t.Fatal("no 0x201 frame")
			return can.Frame{}
		}
	}
	if f := next(); f.Data[0] != 0x3C || f.Data[1] != 0x28 {
		t.Fatalf("live rpm frame %s", f)
	}
	time.Sleep(150 * time.Millisecond) // rpm signal goes stale
	for range 3 {
		next() // drain frames queued before the signal went stale
	}
	if f := next(); f.Data[0] != 0 || f.Data[1] != 0 {
		t.Fatalf("stale rpm still sent: %s", f)
	}
}

func TestEncoderRequiresPeriod(t *testing.T) {
	path := filepath.Join(t.TempDir(), "in.toml")
	os.WriteFile(path, []byte("[[frame]]\nid = 0x80\nlength = 1\n  [[frame.field]]\n  signal = \"a.b\"\n  byte = 0\n  bits = 8\n"), 0o644)
	_, err := newEncoder(func(v any) error {
		v.(*struct {
			CAN        string        `toml:"can"`
			Definition string        `toml:"definition"`
			Stale      time.Duration `toml:"stale"`
		}).Definition = path // input definition: no periods
		return nil
	})
	if err == nil {
		t.Fatal("encoder accepted a definition without periods")
	}
}
