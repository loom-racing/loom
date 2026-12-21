// Package encoder turns bus signals into periodic CAN frames, driven by a
// TOML frame definition (a small, write-only cousin of DBC). It drives
// instrument clusters and other real car modules that expect to see a
// running car on the bus.
//
// Definition format (see defs/rx8.toml):
//
//	[[frame]]
//	id = 0x201
//	length = 8
//	period = "20ms"
//	  [[frame.field]]
//	  signal = "car.rpm"   # or: value = 1 for a constant
//	  byte = 0             # first byte
//	  bit = 0              # lowest bit inside the byte (sub-byte fields)
//	  bits = 16            # width; multi-byte fields must be byte-aligned
//	  order = "big"        # or "little"
//	  scale = 3.85         # raw = value * scale + offset
//	  offset = 0
//	  min = 0              # clamp the value before scaling
//	  max = 11000
//	  default = 0          # used when the signal is missing or stale
//	  threshold = 0.5      # 1-bit fields: raw = value >= threshold
//	  invert = false       # 1-bit fields: flip the result
//	  map = [[-1, 0x0200], [0, 0x0300]]  # value (rounded) -> raw, overrides scale
//	  map_else = 0         # raw value when no map entry matches
package encoder

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

//go:embed defs/*.toml
var builtinDefs embed.FS

func init() {
	module.Register(module.Type{
		Name:        "can.encoder",
		Description: "Send bus signals as periodic CAN frames (e.g. RX8 cluster)",
		New:         newModule,
	})
}

type Definition struct {
	Name        string     `toml:"name"`
	Description string     `toml:"description"`
	Frames      []FrameDef `toml:"frame"`
}

type FrameDef struct {
	ID       uint32        `toml:"id"`
	Extended bool          `toml:"extended"`
	Length   int           `toml:"length"`
	Period   time.Duration `toml:"period"`
	Enabled  *bool         `toml:"enabled"`
	Comment  string        `toml:"comment"`
	Fields   []FieldDef    `toml:"field"`
}

type FieldDef struct {
	Signal    string    `toml:"signal"`
	Value     *float64  `toml:"value"`
	Byte      int       `toml:"byte"`
	Bit       int       `toml:"bit"`
	Bits      int       `toml:"bits"`
	Order     string    `toml:"order"`
	Scale     *float64  `toml:"scale"`
	Offset    float64   `toml:"offset"`
	Min       *float64  `toml:"min"`
	Max       *float64  `toml:"max"`
	Default   float64   `toml:"default"`
	Threshold *float64  `toml:"threshold"`
	Invert    bool      `toml:"invert"`
	Map       [][]int64 `toml:"map"`
	MapElse   int64     `toml:"map_else"`
	Comment   string    `toml:"comment"`
}

// LoadDefinition loads a built-in definition by name ("rx8") or a file path.
func LoadDefinition(ref string) (*Definition, error) {
	data, err := builtinDefs.ReadFile("defs/" + ref + ".toml")
	if err != nil {
		data, err = os.ReadFile(ref)
		if err != nil {
			return nil, fmt.Errorf("frame definition %q: not built in and %w", ref, err)
		}
	}
	return ParseDefinition(string(data))
}

// BuiltinDefinitions lists the names of embedded definitions.
func BuiltinDefinitions() []string {
	entries, _ := builtinDefs.ReadDir("defs")
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".toml"))
	}
	return out
}

func ParseDefinition(text string) (*Definition, error) {
	var d Definition
	if _, err := toml.Decode(text, &d); err != nil {
		return nil, err
	}
	return &d, d.validate()
}

func (d *Definition) validate() error {
	var errs []error
	for i := range d.Frames {
		f := &d.Frames[i]
		where := fmt.Sprintf("frame %03X", f.ID)
		if err := (can.Frame{ID: f.ID, Extended: f.Extended, Len: uint8(min(max(f.Length, 0), 255))}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
		if f.Period <= 0 {
			errs = append(errs, fmt.Errorf("%s: period must be > 0", where))
		}
		for j := range f.Fields {
			fd := &f.Fields[j]
			if fd.Bits == 0 {
				fd.Bits = 1
			}
			if fd.Order == "" {
				fd.Order = "big"
			}
			if err := fd.validate(f.Length); err != nil {
				errs = append(errs, fmt.Errorf("%s field #%d (%s): %w", where, j+1, fd.label(), err))
			}
		}
	}
	return errors.Join(errs...)
}

func (fd *FieldDef) label() string {
	if fd.Signal != "" {
		return fd.Signal
	}
	return "constant"
}

func (fd *FieldDef) validate(length int) error {
	switch {
	case fd.Signal == "" && fd.Value == nil:
		return errors.New("needs signal or value")
	case fd.Bits < 1 || fd.Bits > 32:
		return errors.New("bits must be 1..32")
	case fd.Bit < 0 || fd.Bit > 7:
		return errors.New("bit must be 0..7")
	case fd.Bits <= 8 && fd.Bit+fd.Bits > 8:
		return errors.New("sub-byte field crosses a byte boundary")
	case fd.Bits > 8 && (fd.Bit != 0 || fd.Bits%8 != 0):
		return errors.New("multi-byte fields must be byte-aligned and a whole number of bytes")
	case fd.Order != "big" && fd.Order != "little":
		return errors.New(`order must be "big" or "little"`)
	}
	nbytes := max(1, fd.Bits/8)
	if fd.Byte < 0 || fd.Byte+nbytes > length {
		return fmt.Errorf("bytes %d..%d outside frame length %d", fd.Byte, fd.Byte+nbytes-1, length)
	}
	for _, m := range fd.Map {
		if len(m) != 2 {
			return errors.New("map entries must be [value, raw] pairs")
		}
	}
	return nil
}

// Raw computes a field's raw value from a signal value.
func (fd *FieldDef) Raw(v float64) uint32 {
	if fd.Min != nil {
		v = math.Max(v, *fd.Min)
	}
	if fd.Max != nil {
		v = math.Min(v, *fd.Max)
	}
	var raw int64
	switch {
	case len(fd.Map) > 0:
		raw = fd.MapElse
		key := int64(math.Round(v))
		for _, m := range fd.Map {
			if m[0] == key {
				raw = m[1]
				break
			}
		}
	case fd.Threshold != nil:
		if v >= *fd.Threshold {
			raw = 1
		}
	default:
		scale := 1.0
		if fd.Scale != nil {
			scale = *fd.Scale
		}
		raw = int64(math.Round(v*scale + fd.Offset))
	}
	if fd.Invert && fd.Bits == 1 {
		raw ^= 1
	}
	maxRaw := int64(1)<<fd.Bits - 1
	return uint32(min(max(raw, 0), maxRaw))
}

// put writes raw into data according to the field layout.
func (fd *FieldDef) put(data *[8]byte, raw uint32) {
	if fd.Bits <= 8 {
		mask := byte(1<<fd.Bits-1) << fd.Bit
		data[fd.Byte] = data[fd.Byte]&^mask | byte(raw)<<fd.Bit&mask
		return
	}
	n := fd.Bits / 8
	for i := range n {
		b := byte(raw >> (8 * i))
		if fd.Order == "big" {
			data[fd.Byte+n-1-i] = b
		} else {
			data[fd.Byte+i] = b
		}
	}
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

func newModule(decode module.DecodeFunc) (module.Module, error) {
	opts := struct {
		CAN        string        `toml:"can"`
		Definition string        `toml:"definition"`
		Stale      time.Duration `toml:"stale"`
	}{CAN: "rig", Stale: time.Second}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	if opts.Definition == "" {
		return nil, fmt.Errorf("definition is required (built-in: %s, or a file path)",
			strings.Join(BuiltinDefinitions(), ", "))
	}
	def, err := LoadDefinition(opts.Definition)
	if err != nil {
		return nil, err
	}
	return &Encoder{Port: opts.CAN, Def: def, Stale: opts.Stale}, nil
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
		if f.Enabled != nil && !*f.Enabled {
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

// BuiltinDefinitionText returns the TOML source of a built-in definition.
func BuiltinDefinitionText(name string) (string, error) {
	data, err := builtinDefs.ReadFile("defs/" + name + ".toml")
	if err != nil {
		return "", fmt.Errorf("no built-in definition %q (have: %s)", name, strings.Join(BuiltinDefinitions(), ", "))
	}
	return string(data), nil
}
