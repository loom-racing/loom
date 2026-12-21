// Package beamng reads BeamNG.drive telemetry from its OutGauge UDP stream.
//
// In BeamNG: Options > Other > Protocols > OutGauge, IP 127.0.0.1, port 4444
// (must match the module's listen option).
package beamng

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "beamng.outgauge",
		Description: "BeamNG.drive telemetry via OutGauge UDP",
		New: func(decode module.DecodeFunc) (module.Module, error) {
			s := &Source{Listen: "127.0.0.1:4444", Timeout: 2 * time.Second}
			var opts struct {
				Listen string `toml:"listen"`
			}
			if err := decode(&opts); err != nil {
				return nil, err
			}
			if opts.Listen != "" {
				s.Listen = opts.Listen
			}
			return s, nil
		},
	})
}

// OutGauge dash light bits (LFS/BeamNG DL_* flags).
var lightNames = []string{
	0:  "shift",
	1:  "fullbeam",
	2:  "handbrake",
	3:  "pitspeed",
	4:  "tc",
	5:  "signal_l",
	6:  "signal_r",
	7:  "signal_any",
	8:  "oilwarn",
	9:  "battery",
	10: "abs",
	11: "spare",
}

// Packet is a decoded OutGauge packet.
type Packet struct {
	Time        uint32
	Car         string
	Flags       uint16
	Gear        int // -1 reverse, 0 neutral, 1.. forward
	Speed       float32
	RPM         float32
	Turbo       float32 // bar
	EngTemp     float32 // °C
	Fuel        float32 // 0..1
	OilPressure float32 // bar
	OilTemp     float32 // °C
	DashLights  uint32  // lights the car has
	ShowLights  uint32  // lights currently on
	Throttle    float32
	Brake       float32
	Clutch      float32
	Display1    string
	Display2    string
}

// Parse decodes a 92-byte (or 96-byte, with trailing id) OutGauge packet.
func Parse(b []byte) (Packet, error) {
	if len(b) < 92 {
		return Packet{}, fmt.Errorf("outgauge: short packet (%d bytes)", len(b))
	}
	le := binary.LittleEndian
	f := func(off int) float32 { return math.Float32frombits(le.Uint32(b[off:])) }
	return Packet{
		Time:        le.Uint32(b[0:]),
		Car:         cstr(b[4:8]),
		Flags:       le.Uint16(b[8:]),
		Gear:        int(b[10]) - 1,
		Speed:       f(12),
		RPM:         f(16),
		Turbo:       f(20),
		EngTemp:     f(24),
		Fuel:        f(28),
		OilPressure: f(32),
		OilTemp:     f(36),
		DashLights:  le.Uint32(b[40:]),
		ShowLights:  le.Uint32(b[44:]),
		Throttle:    f(48),
		Brake:       f(52),
		Clutch:      f(56),
		Display1:    cstr(b[60:76]),
		Display2:    cstr(b[76:92]),
	}, nil
}

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// Updates converts a packet into bus signals.
func (p Packet) Updates() []bus.Update {
	us := []bus.Update{
		{Name: "car.speed", Value: float64(p.Speed)},
		{Name: "car.rpm", Value: float64(p.RPM)},
		{Name: "car.gear", Value: float64(p.Gear)},
		{Name: "car.turbo", Value: float64(p.Turbo)},
		{Name: "car.water_temp", Value: float64(p.EngTemp)},
		{Name: "car.fuel", Value: float64(p.Fuel)},
		{Name: "car.oil_pressure", Value: float64(p.OilPressure)},
		{Name: "car.oil_temp", Value: float64(p.OilTemp)},
		{Name: "car.throttle", Value: float64(p.Throttle)},
		{Name: "car.brake", Value: float64(p.Brake)},
		{Name: "car.clutch", Value: float64(p.Clutch)},
	}
	for bit, name := range lightNames {
		if p.DashLights&(1<<bit) == 0 {
			continue // the car doesn't have this light
		}
		v := 0.0
		if p.ShowLights&(1<<bit) != 0 {
			v = 1
		}
		us = append(us, bus.Update{Name: "car.light." + name, Value: v})
	}
	return us
}

// Source listens for OutGauge packets and publishes them to the bus.
// It also publishes game.beamng.active (1 while packets arrive, 0 after
// Timeout without any).
type Source struct {
	Listen  string
	Timeout time.Duration
}

func (s *Source) Run(ctx context.Context, env module.Env) error {
	addr, err := net.ResolveUDPAddr("udp", s.Listen)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	env.Log.Info("listening for OutGauge", "addr", conn.LocalAddr())

	go func() { <-ctx.Done(); conn.Close() }()

	active := false
	setActive := func(v bool) {
		if v == active {
			return
		}
		active = v
		val := 0.0
		if v {
			val = 1
			env.Log.Info("BeamNG telemetry started")
		} else {
			env.Log.Info("BeamNG telemetry stopped")
		}
		env.Bus.Set("game.beamng.active", val)
	}
	env.Bus.Set("game.beamng.active", 0)

	buf := make([]byte, 512)
	for {
		conn.SetReadDeadline(time.Now().Add(s.Timeout))
		n, _, err := conn.ReadFromUDP(buf)
		if ctx.Err() != nil {
			return nil
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			setActive(false)
			continue
		}
		if err != nil {
			return err
		}
		p, err := Parse(buf[:n])
		if err != nil {
			env.Log.Debug("bad packet", "err", err)
			continue
		}
		setActive(true)
		env.Bus.Publish(p.Updates()...)
	}
}
