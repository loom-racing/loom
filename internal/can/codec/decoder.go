package codec

import (
	"context"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "can.decoder",
		Description: "Publish signals from received CAN frames (DIY pedals, shifter, handbrake)",
		New:         newDecoder,
	})
}

// Decode extracts the frame's signals. Frames shorter than the definition
// are rejected (ok = false): a truncated pedal frame must not be read as 0.
func (f *FrameDef) Decode(fr can.Frame, now time.Time) (us []bus.Update, ok bool) {
	if int(fr.Len) < f.Length || fr.RTR {
		return nil, false
	}
	for i := range f.Fields {
		fd := &f.Fields[i]
		if fd.Signal == "" {
			continue
		}
		if v, ok := fd.FromRaw(fd.get(&fr.Data)); ok {
			us = append(us, bus.Update{Name: fd.Signal, Value: v, Time: now})
		}
	}
	if f.Online != "" {
		us = append(us, bus.Update{Name: f.Online, Value: 1, Time: now})
	}
	return us, true
}

// Decoder is the can.decoder module.
type Decoder struct {
	Port string
	Def  *Definition
}

func newDecoder(decode module.DecodeFunc) (module.Module, error) {
	opts := struct {
		CAN        string `toml:"can"`
		Definition string `toml:"definition"`
	}{CAN: "rig"}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	def, err := loadOption(opts.Definition)
	if err != nil {
		return nil, err
	}
	return &Decoder{Port: opts.CAN, Def: def}, nil
}

type frameKey struct {
	id  uint32
	ext bool
}

func (d *Decoder) Run(ctx context.Context, env module.Env) error {
	port, err := env.CAN.Port(d.Port)
	if err != nil {
		return err
	}
	frames := map[frameKey]*FrameDef{}
	for i := range d.Def.Frames {
		f := &d.Def.Frames[i]
		if f.enabled() {
			frames[frameKey{f.ID, f.Extended}] = f
		}
	}
	// Frames from the workbench sender (Dir TX) are decoded too, so pedals
	// can be simulated from the UI.
	sub := port.Subscribe(1024, func(fr can.Frame) bool {
		_, ok := frames[frameKey{fr.ID, fr.Extended}]
		return ok
	})
	defer sub.Close()
	env.Log.Info("decoding frames", "definition", d.Def.Name, "can", d.Port, "frames", len(frames))

	lastSeen := map[*FrameDef]time.Time{}
	online := map[*FrameDef]bool{}
	for _, f := range frames {
		if f.Online != "" {
			env.Bus.Set(f.Online, 0)
		}
	}
	check := time.NewTicker(20 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case fr := <-sub.C:
			f := frames[frameKey{fr.ID, fr.Extended}]
			now := time.Now()
			us, ok := f.Decode(fr, now)
			if !ok {
				env.Log.Debug("frame too short", "frame", fr.String(), "want", f.Length)
				continue
			}
			lastSeen[f] = now
			if !online[f] {
				online[f] = true
				if f.Online != "" {
					env.Log.Info("controller online", "signal", f.Online)
				}
			}
			env.Bus.Publish(us...)
		case now := <-check.C:
			for f, t := range lastSeen {
				if online[f] && f.Timeout > 0 && now.Sub(t) > f.Timeout {
					online[f] = false
					if f.Online != "" {
						env.Bus.Set(f.Online, 0)
						env.Log.Warn("controller timed out", "signal", f.Online, "after", f.Timeout)
					}
				}
			}
		}
	}
}
