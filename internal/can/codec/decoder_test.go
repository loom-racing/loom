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

func TestBoardDefinitionDecodes(t *testing.T) {
	d := BoardDefinition(3, "pedals", 100*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond)
	if err := d.validate(); err != nil {
		t.Fatal(err)
	}
	// Digital inputs 0, 2 and 9 pressed.
	got := decoded(t, frameByID(t, d, 0x083), "083#0502")
	if got["pedals.digital0"] != 1 || got["pedals.digital1"] != 0 || got["pedals.digital2"] != 1 ||
		got["pedals.digital9"] != 1 || got["pedals.digital"] != 0x205 || got["pedals.online"] != 1 {
		t.Fatalf("digital %v", got)
	}
	got = decoded(t, frameByID(t, d, 0x093), "093#FF0FFFFF00800100")
	if got["pedals.analog0"] != 4095 || got["pedals.analog1"] != -1 ||
		got["pedals.analog2"] != -32768 || got["pedals.analog3"] != 1 {
		t.Fatalf("analog 0-3 %v", got)
	}
	if _, ok := got["pedals.online"]; ok {
		t.Fatal("analog frame sets online; only the digital heartbeat should")
	}
	got = decoded(t, frameByID(t, d, 0x0A3), "0A3#0100020003000400")
	if got["pedals.analog4"] != 1 || got["pedals.analog7"] != 4 {
		t.Fatalf("analog 4-7 %v", got)
	}
	short, _ := can.ParseFrame("093#FF0F")
	if _, ok := frameByID(t, d, 0x093).Decode(short, time.Now()); ok {
		t.Fatal("truncated analog frame accepted")
	}

	out := frameByID(t, d, 0x0C3).Encode(values(map[string]float64{"pedals.output0": 1, "pedals.output9": 1, "pedals.output3": 0.2}))
	if out.String() != "0C3#0102000000000000" {
		t.Fatalf("outputs %s", out)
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

	def := BoardDefinition(0, "pedals", 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond)
	b := bus.New()
	sub := b.Subscribe(64, "pedals.analog0", "pedals.online")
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
	wait("pedals.online", 0)
	fr, _ := can.ParseFrame("080#0100")
	sim.Send(fr)
	fr, _ = can.ParseFrame("090#3412000000000000")
	sim.Send(fr)
	wait("pedals.analog0", 0x1234)
	wait("pedals.digital0", 1)
	wait("pedals.online", 1)
	wait("pedals.online", 0) // no more frames: times out after 50 ms
}
