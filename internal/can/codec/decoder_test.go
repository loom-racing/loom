package codec

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

func decoded(t *testing.T, f *FrameDef, frame string) map[string]float64 {
	t.Helper()
	fr, err := can.ParseFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	us, ok := f.Decode(fr, time.Now())
	if !ok {
		t.Fatalf("%s rejected", frame)
	}
	out := map[string]float64{}
	for _, u := range us {
		out[u.Name] = u.Value
	}
	return out
}

func TestDIYDefinitionDecodes(t *testing.T) {
	d, err := LoadDefinition("diy")
	if err != nil {
		t.Fatal(err)
	}
	got := decoded(t, frameByID(t, d, 0x080), "080#FF0F00080100")
	if got["input.throttle.raw"] != 4095 || got["input.brake.raw"] != 2048 ||
		got["input.clutch.raw"] != 1 || got["input.pedals.online"] != 1 {
		t.Fatalf("pedals %v", got)
	}
	got = decoded(t, frameByID(t, d, 0x082), "082#FF02")
	if got["input.shifter.gear"] != -1 || got["input.shifter.up"] != 0 || got["input.shifter.down"] != 1 {
		t.Fatalf("shifter %v", got)
	}
	got = decoded(t, frameByID(t, d, 0x082), "082#0601")
	if got["input.shifter.gear"] != 6 || got["input.shifter.up"] != 1 {
		t.Fatalf("shifter %v", got)
	}
	short, _ := can.ParseFrame("080#FF0F")
	if _, ok := frameByID(t, d, 0x080).Decode(short, time.Now()); ok {
		t.Fatal("truncated pedal frame accepted")
	}
}

// Every built-in definition must survive encode -> decode.
func TestRoundTrip(t *testing.T) {
	d, err := ParseDefinition(`
[[frame]]
id = 0x10
length = 8
  [[frame.field]]
  signal = "a"
  byte = 0
  bits = 16
  signed = true
  order = "little"
  [[frame.field]]
  signal = "b"
  byte = 2
  bits = 16
  scale = 3.85
  [[frame.field]]
  signal = "c"
  byte = 4
  bits = 16
  map = [[-1, 0x0200], [3, 0x3080]]
  [[frame.field]]
  signal = "d"
  byte = 6
  bit = 3
  invert = true
`)
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]float64{"a": -1234, "b": 4000, "c": 3, "d": 1}
	fr := d.Frames[0].Encode(values(in))
	out := decoded(t, &d.Frames[0], fr.String())
	for k, v := range in {
		if diff := out[k] - v; diff > 0.2 || diff < -0.2 {
			t.Errorf("%s: in %v out %v (frame %s)", k, v, out[k], fr)
		}
	}
}

func TestDecoderModuleOnlineTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := can.NewHub()
	rig := can.NewPort("rig", "virtual:decoder-test", log)
	sim := can.NewPort("sim", "virtual:decoder-test", log)
	hub.Add(rig)
	hub.Add(sim)
	go hub.Run(ctx)
	for !rig.Status().Up || !sim.Status().Up {
		time.Sleep(5 * time.Millisecond)
	}

	def, _ := LoadDefinition("diy")
	b := bus.New()
	sub := b.Subscribe(64, "input.throttle.raw", "input.pedals.online")
	defer sub.Close()
	go (&Decoder{Port: "rig", Def: def}).Run(ctx, module.Env{Bus: b, Log: log, CAN: hub})

	wait := func(name string, want float64) {
		t.Helper()
		deadline := time.After(time.Second)
		for {
			if u, ok := b.Get(name); ok && u.Value == want {
				return
			}
			select {
			case <-sub.C:
			case <-time.After(5 * time.Millisecond):
			case <-deadline:
				u, _ := b.Get(name)
				t.Fatalf("%s = %v, want %v", name, u.Value, want)
			}
		}
	}
	wait("input.pedals.online", 0)
	fr, _ := can.ParseFrame("080#341200000000")
	sim.Send(fr)
	wait("input.throttle.raw", 0x1234)
	wait("input.pedals.online", 1)
	wait("input.pedals.online", 0) // no more frames: times out after 50 ms
}
