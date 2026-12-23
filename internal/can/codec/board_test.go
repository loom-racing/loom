package codec

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

func newBoardFromTOML(opts string) (*Board, error) {
	m, err := newBoard(func(v any) error {
		_, err := toml.Decode(opts, v)
		return err
	})
	if err != nil {
		return nil, err
	}
	return m.(*Board), nil
}

func TestBoardOptions(t *testing.T) {
	for _, bad := range []string{
		`name = "pedals"`,
		`number = 16
name = "pedals"`,
		`number = 1`,
		`number = 1
name = "Pedals"`,
		`number = 1
name = "pedals"
output_period = "600ms"`,
	} {
		if _, err := newBoardFromTOML(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	b, err := newBoardFromTOML(`number = 2
name = "shifter"
outputs = false`)
	if err != nil || b.Encoder != nil || b.Decoder.Def.Frames[0].ID != 0x082 {
		t.Fatalf("%+v %v", b, err)
	}
}

// Two boards share a port; each decodes only its own frames, and loom
// sends each one its outputs.
func TestBoardModules(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := can.NewHub()
	rig := can.NewPort("rig", "virtual:board-test", log)
	sim := can.NewPort("sim", "virtual:board-test", log)
	hub.Add(rig)
	hub.Add(sim)
	go hub.Run(ctx)
	for !rig.Status().Up || !sim.Status().Up {
		time.Sleep(5 * time.Millisecond)
	}
	b := bus.New()
	env := module.Env{Bus: b, Log: log, CAN: hub}
	pedals, err := newBoardFromTOML(`number = 0
name = "pedals"`)
	if err != nil {
		t.Fatal(err)
	}
	shifter, err := newBoardFromTOML(`number = 1
name = "shifter"
output_period = "10ms"`)
	if err != nil {
		t.Fatal(err)
	}
	go pedals.Run(ctx, env)
	go shifter.Run(ctx, env)

	sent := sim.Subscribe(64, func(f can.Frame) bool { return f.ID == 0x0C1 })
	defer sent.Close()
	b.Set("shifter.output3", 1)

	wait := func(name string, want float64) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			if u, ok := b.Get(name); ok && u.Value == want {
				return
			}
			if time.Now().After(deadline) {
				u, _ := b.Get(name)
				t.Fatalf("%s = %v, want %v", name, u.Value, want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	wait("shifter.online", 0) // modules started
	wait("pedals.online", 0)
	fr, _ := can.ParseFrame("081#0300")
	sim.Send(fr)
	wait("shifter.digital", 3)
	wait("shifter.online", 1)
	if u, ok := b.Get("pedals.digital"); ok {
		t.Fatalf("pedals decoded the shifter's frame: %v", u.Value)
	}

	deadline := time.After(time.Second)
	for {
		select {
		case f := <-sent.C:
			if strings.HasPrefix(f.String(), "0C1#08000000") {
				return
			}
		case <-deadline:
			t.Fatal("no output frame with output3 set")
		}
	}
}
