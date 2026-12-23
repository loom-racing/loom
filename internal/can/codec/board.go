package codec

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/loom-racing/loom/internal/module"
)

func init() {
	module.Register(module.Type{
		Name:        "diy.board",
		Description: "A loom DIY controller board: 8 analog and 16 digital inputs, 16 outputs",
		New:         newBoard,
	})
}

// The loom DIY board protocol. Every board has a number n (0..15) and
// sends generic inputs; routes give them meaning (throttle, gears, ...).
// 11-bit IDs, little-endian:
//
//	0x080+n  board -> loom  2 bytes  digital inputs 0..15 (input i = bit i%8
//	                                 of byte i/8), on change and at 50 Hz;
//	                                 also the board's heartbeat
//	0x090+n  board -> loom  8 bytes  analog 0..3, signed 16-bit
//	0x0A0+n  board -> loom  8 bytes  analog 4..7, signed 16-bit
//	0x0C0+n  loom -> board  8 bytes  outputs 0..15 in bytes 0..1 (same bit
//	                                 order), bytes 2..7 reserved (0); the
//	                                 board turns outputs off after 500 ms
//	                                 without one
//
// A board skips analog frames it has no sensors for, and stops one when a
// sensor fails, so every frame has its own timeout.
const (
	BoardDigitalID = 0x080
	BoardAnalogLo  = 0x090
	BoardAnalogHi  = 0x0A0
	BoardOutputID  = 0x0C0
	MaxBoards      = 16
)

var boardName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// BoardDefinition returns the frame layout of board n, publishing its
// signals as <name>.analog0..7, <name>.digital0..15, <name>.digital (all
// sixteen as one integer) and <name>.online, and sending <name>.output0..15.
func BoardDefinition(n int, name string, digitalTimeout, analogTimeout, outputPeriod time.Duration) *Definition {
	id := uint32(n)
	digital := FrameDef{
		ID: BoardDigitalID + id, Length: 2, Timeout: digitalTimeout,
		Online:  name + ".online",
		Comment: "digital inputs",
		Fields:  []FieldDef{{Signal: name + ".digital", Byte: 0, Bits: 16, Order: "little"}},
	}
	output := FrameDef{ID: BoardOutputID + id, Length: 8, Period: outputPeriod, Comment: "outputs"}
	half := 0.5
	for i := range 16 {
		digital.Fields = append(digital.Fields, FieldDef{
			Signal: fmt.Sprintf("%s.digital%d", name, i), Byte: i / 8, Bit: i % 8, Bits: 1, Order: "big",
		})
		output.Fields = append(output.Fields, FieldDef{
			Signal: fmt.Sprintf("%s.output%d", name, i), Byte: i / 8, Bit: i % 8, Bits: 1, Order: "big",
			Threshold: &half,
		})
	}
	analog := func(base uint32, first int) FrameDef {
		f := FrameDef{ID: base + id, Length: 8, Timeout: analogTimeout,
			Comment: fmt.Sprintf("analog %d..%d", first, first+3)}
		for i := range 4 {
			f.Fields = append(f.Fields, FieldDef{
				Signal: fmt.Sprintf("%s.analog%d", name, first+i), Byte: 2 * i, Bits: 16, Order: "little", Signed: true,
			})
		}
		return f
	}
	return &Definition{
		Name:        fmt.Sprintf("diy board %d (%s)", n, name),
		Description: "loom DIY board protocol",
		Frames:      []FrameDef{digital, analog(BoardAnalogLo, 0), analog(BoardAnalogHi, 4), output},
	}
}

// Board is the diy.board module: a decoder for the board's inputs and,
// unless disabled, an encoder for its outputs, on one CAN port.
type Board struct {
	Decoder *Decoder
	Encoder *Encoder // nil: outputs disabled
}

func newBoard(decode module.DecodeFunc) (module.Module, error) {
	opts := struct {
		Number         *int          `toml:"number"`
		Name           string        `toml:"name"`
		CAN            string        `toml:"can"`
		DigitalTimeout time.Duration `toml:"digital_timeout"`
		AnalogTimeout  time.Duration `toml:"analog_timeout"`
		Outputs        *bool         `toml:"outputs"`
		OutputPeriod   time.Duration `toml:"output_period"`
		Stale          time.Duration `toml:"stale"`
	}{
		CAN:            "rig",
		DigitalTimeout: 100 * time.Millisecond,
		AnalogTimeout:  50 * time.Millisecond,
		OutputPeriod:   50 * time.Millisecond,
		Stale:          time.Second,
	}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	switch {
	case opts.Number == nil:
		return nil, errors.New("number is required (0..15, set in the board's firmware)")
	case *opts.Number < 0 || *opts.Number >= MaxBoards:
		return nil, fmt.Errorf("number must be 0..%d", MaxBoards-1)
	case !boardName.MatchString(opts.Name):
		return nil, errors.New(`name is required: lowercase letters, digits and _, e.g. name = "pedals"`)
	case opts.DigitalTimeout <= 0 || opts.AnalogTimeout <= 0:
		return nil, errors.New("timeouts must be positive")
	case opts.OutputPeriod <= 0 || opts.OutputPeriod >= 500*time.Millisecond:
		return nil, errors.New("output_period must be under 500ms (the board turns outputs off after that)")
	}
	def := BoardDefinition(*opts.Number, opts.Name, opts.DigitalTimeout, opts.AnalogTimeout, opts.OutputPeriod)
	if err := def.validate(); err != nil {
		return nil, err // a bug in BoardDefinition
	}
	inputs := *def
	inputs.Frames = def.Frames[:3]
	b := &Board{Decoder: &Decoder{Port: opts.CAN, Def: &inputs}}
	if opts.Outputs == nil || *opts.Outputs {
		outputs := *def
		outputs.Frames = def.Frames[3:]
		b.Encoder = &Encoder{Port: opts.CAN, Def: &outputs, Stale: opts.Stale}
	}
	return b, nil
}

func (b *Board) Run(ctx context.Context, env module.Env) error {
	if b.Encoder == nil {
		return b.Decoder.Run(ctx, env)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- b.Decoder.Run(ctx, env) }()
	go func() { errc <- b.Encoder.Run(ctx, env) }()
	err := <-errc
	cancel()
	if err2 := <-errc; err == nil {
		err = err2
	}
	return err
}
