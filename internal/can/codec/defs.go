// Package codec maps between bus signals and CAN frames using TOML frame
// definitions, a small cousin of DBC. One definition describes the layout;
// the can.encoder module uses it to send frames (instrument clusters, car
// modules) and can.decoder to read them (third-party controllers). The
// diy.board module builds the loom DIY board layout in code (board.go).
//
// Definition format (see defs/rx8.toml):
//
//	[[frame]]
//	id = 0x201
//	length = 8
//	period = "20ms"        # encoder: send interval
//	timeout = "100ms"      # decoder: frame counts as lost after this
//	online = "input.pedals.online"  # decoder: 1 while frames arrive, 0 after timeout
//	  [[frame.field]]
//	  signal = "car.rpm"   # or (encoder only): value = 1 for a constant
//	  byte = 0             # first byte
//	  bit = 0              # lowest bit inside the byte (sub-byte fields)
//	  bits = 16            # width; multi-byte fields must be byte-aligned
//	  order = "big"        # or "little"
//	  signed = false       # two's complement
//	  scale = 3.85         # raw = value * scale + offset (decoder inverts it)
//	  offset = 0
//	  min = 0              # clamp the value
//	  max = 11000
//	  default = 0          # encoder: used when the signal is missing or stale
//	  threshold = 0.5      # encoder, 1-bit fields: raw = value >= threshold
//	  invert = false       # 1-bit fields: flip the bit
//	  map = [[-1, 0x0200], [0, 0x0300]]  # [value, raw] pairs, overrides scale
//	  map_else = 0         # encoder: raw value when no map entry matches
package codec

import (
	"embed"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/loom-racing/loom/internal/can"
)

//go:embed defs/*.toml
var builtinDefs embed.FS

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
	Timeout  time.Duration `toml:"timeout"`
	Online   string        `toml:"online"`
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
	Signed    bool      `toml:"signed"`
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

// BuiltinDefinitionText returns the TOML source of a built-in definition.
func BuiltinDefinitionText(name string) (string, error) {
	data, err := builtinDefs.ReadFile("defs/" + name + ".toml")
	if err != nil {
		return "", fmt.Errorf("no built-in definition %q (have: %s)", name, strings.Join(BuiltinDefinitions(), ", "))
	}
	return string(data), nil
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
		where := f.where()
		if err := (can.Frame{ID: f.ID, Extended: f.Extended, Len: uint8(min(max(f.Length, 0), 255))}).Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
		if f.Period < 0 || f.Timeout < 0 {
			errs = append(errs, fmt.Errorf("%s: negative period or timeout", where))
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

func (f *FrameDef) where() string { return fmt.Sprintf("frame %03X", f.ID) }

func (f *FrameDef) enabled() bool { return f.Enabled == nil || *f.Enabled }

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
	case fd.Scale != nil && *fd.Scale == 0:
		return errors.New("scale must not be 0")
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

func (fd *FieldDef) scale() float64 {
	if fd.Scale != nil {
		return *fd.Scale
	}
	return 1
}

func (fd *FieldDef) clamp(v float64) float64 {
	if fd.Min != nil {
		v = math.Max(v, *fd.Min)
	}
	if fd.Max != nil {
		v = math.Min(v, *fd.Max)
	}
	return v
}

// rawRange is the representable raw range of the field.
func (fd *FieldDef) rawRange() (lo, hi int64) {
	if fd.Signed {
		return -(int64(1) << (fd.Bits - 1)), int64(1)<<(fd.Bits-1) - 1
	}
	return 0, int64(1)<<fd.Bits - 1
}

// Raw computes a field's raw bits from a signal value (encoding).
func (fd *FieldDef) Raw(v float64) uint32 {
	v = fd.clamp(v)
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
		raw = int64(math.Round(v*fd.scale() + fd.Offset))
	}
	if fd.Invert && fd.Bits == 1 {
		raw ^= 1
	}
	lo, hi := fd.rawRange()
	raw = min(max(raw, lo), hi)
	return uint32(raw) & uint32(int64(1)<<fd.Bits-1)
}

// FromRaw computes a signal value from a field's raw bits (decoding). ok is
// false for a mapped field whose raw value has no map entry.
func (fd *FieldDef) FromRaw(bits uint32) (v float64, ok bool) {
	raw := int64(bits)
	if fd.Signed && bits&(1<<(fd.Bits-1)) != 0 {
		raw -= int64(1) << fd.Bits
	}
	if fd.Invert && fd.Bits == 1 {
		raw ^= 1
	}
	switch {
	case len(fd.Map) > 0:
		for _, m := range fd.Map {
			if m[1] == raw {
				return fd.clamp(float64(m[0])), true
			}
		}
		return 0, false
	case fd.Bits == 1 && fd.Threshold != nil:
		return float64(raw), true
	default:
		return fd.clamp((float64(raw) - fd.Offset) / fd.scale()), true
	}
}

// put writes raw bits into data according to the field layout.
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

// get reads raw bits from data according to the field layout.
func (fd *FieldDef) get(data *[8]byte) uint32 {
	if fd.Bits <= 8 {
		return uint32(data[fd.Byte]>>fd.Bit) & (1<<fd.Bits - 1)
	}
	n := fd.Bits / 8
	var raw uint32
	for i := range n {
		var b byte
		if fd.Order == "big" {
			b = data[fd.Byte+n-1-i]
		} else {
			b = data[fd.Byte+i]
		}
		raw |= uint32(b) << (8 * i)
	}
	return raw
}
