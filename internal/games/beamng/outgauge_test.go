package beamng

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"net"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/module"
)

// samplePacket builds a realistic OutGauge packet.
func samplePacket() []byte {
	b := make([]byte, 96)
	le := binary.LittleEndian
	putF := func(off int, v float32) { le.PutUint32(b[off:], math.Float32bits(v)) }
	le.PutUint32(b[0:], 1234)
	copy(b[4:], "beam")
	b[10] = 3 // 2nd gear
	putF(12, 27.5)
	putF(16, 4200)
	putF(24, 90)
	putF(28, 0.75)
	le.PutUint32(b[40:], 1<<2|1<<10) // car has handbrake + abs lights
	le.PutUint32(b[44:], 1<<2)       // handbrake on
	putF(48, 0.6)
	copy(b[60:], "hello")
	return b
}

func TestParse(t *testing.T) {
	p, err := Parse(samplePacket())
	if err != nil {
		t.Fatal(err)
	}
	if p.Car != "beam" || p.Gear != 2 || p.Speed != 27.5 || p.RPM != 4200 ||
		p.Fuel != 0.75 || p.Throttle != 0.6 || p.Display1 != "hello" {
		t.Fatalf("parsed %+v", p)
	}
	if _, err := Parse(make([]byte, 50)); err == nil {
		t.Fatal("short packet accepted")
	}
}

func TestUpdatesLights(t *testing.T) {
	p, _ := Parse(samplePacket())
	got := map[string]float64{}
	for _, u := range p.Updates() {
		got[u.Name] = u.Value
	}
	if got["car.light.handbrake"] != 1 {
		t.Errorf("handbrake light = %v", got["car.light.handbrake"])
	}
	if v, ok := got["car.light.abs"]; !ok || v != 0 {
		t.Errorf("abs light = %v %v, want present and 0", v, ok)
	}
	if _, ok := got["car.light.tc"]; ok {
		t.Error("tc light published though the car doesn't have it")
	}
}

func TestSourceOverUDP(t *testing.T) {
	// Grab a free port.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()

	b := bus.New()
	sub := b.Subscribe(16, "car.rpm")
	defer sub.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &Source{Listen: addr, Timeout: time.Second}
	done := make(chan error, 1)
	go func() {
		done <- src.Run(ctx, module.Env{Bus: b, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	}()

	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case batch := <-sub.C:
			if batch[0].Value != 4200 {
				t.Fatalf("rpm = %v", batch[0].Value)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v", err)
			}
			return
		case <-tick.C:
			conn.Write(samplePacket()) // listener may not be up yet; resend
		case <-deadline:
			t.Fatal("no telemetry received")
		}
	}
}
