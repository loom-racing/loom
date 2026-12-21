package codec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "can.encoder",
		Description: "Send bus signals as periodic CAN frames (e.g. RX8 cluster)",
		New:         newEncoder,
	})
}

// Lookup returns the current value of a signal.
type Lookup func(signal string) (float64, bool)

// Encode builds a frame from the definition and current signal values.
func (f *FrameDef) Encode(get Lookup) can.Frame {
	out := can.Frame{ID: f.ID, Extended: f.Extended, Len: uint8(f.Length)}
	for i := range f.Fields {
		fd := &f.Fields[i]
		v := fd.Default
		if fd.Value != nil {
			v = *fd.Value
		} else if got, ok := get(fd.Signal); ok {
			v = got
		}
		fd.put(&out.Data, fd.Raw(v))
	}
	return out
}

// Encoder is the can.encoder module.
type Encoder struct {
	Port  string
	Def   *Definition
	Stale time.Duration // signal older than this counts as missing
}

func newEncoder(decode module.DecodeFunc) (module.Module, error) {
	opts := struct {
		CAN        string        `toml:"can"`
		Definition string        `toml:"definition"`
		Stale      time.Duration `toml:"stale"`
	}{CAN: "rig", Stale: time.Second}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	def, err := loadOption(opts.Definition)
	if err != nil {
		return nil, err
	}
	for _, f := range def.Frames {
		if f.enabled() && f.Period <= 0 {
			return nil, fmt.Errorf("%s: period is required for sending", f.where())
		}
	}
	return &Encoder{Port: opts.CAN, Def: def, Stale: opts.Stale}, nil
}

func loadOption(ref string) (*Definition, error) {
	if ref == "" {
		return nil, fmt.Errorf("definition is required (built-in: %s, or a file path)",
			strings.Join(BuiltinDefinitions(), ", "))
	}
	return LoadDefinition(ref)
}

func (e *Encoder) Run(ctx context.Context, env module.Env) error {
	port, err := env.CAN.Port(e.Port)
	if err != nil {
		return err
	}
	get := e.lookup(env.Bus)
	env.Log.Info("sending frames", "definition", e.Def.Name, "can", e.Port, "frames", len(e.Def.Frames))

	// One goroutine per frame keeps each period exact and independent.
	errc := make(chan error, len(e.Def.Frames))
	n := 0
	for i := range e.Def.Frames {
		f := &e.Def.Frames[i]
		if !f.enabled() {
			continue
		}
		n++
		go func() {
			t := time.NewTicker(f.Period)
			defer t.Stop()
			var lastErr string
			for {
				select {
				case <-ctx.Done():
					errc <- nil
					return
				case <-t.C:
				}
				// Send errors (bus down, no ACK) are expected while hardware is
				// missing; the port counts them. Log only when they change.
				if err := port.Send(f.Encode(get)); err != nil {
					if err.Error() != lastErr {
						env.Log.Debug("send failed", "id", fmt.Sprintf("%03X", f.ID), "err", err)
						lastErr = err.Error()
					}
				} else {
					lastErr = ""
				}
			}
		}()
	}
	if n == 0 {
		<-ctx.Done() // nothing to send, but don't look like a crash
	}
	for range n {
		<-errc
	}
	return nil
}

func (e *Encoder) lookup(b *bus.Bus) Lookup {
	return func(name string) (float64, bool) {
		u, ok := b.Get(name)
		if !ok || (e.Stale > 0 && time.Since(u.Time) > e.Stale) {
			return 0, false
		}
		return u.Value, true
	}
}
