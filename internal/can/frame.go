// Package can gives loom access to CAN buses: SocketCAN interfaces
// (can0, vcan0) and in-process virtual buses, shared by all modules through
// named, self-reconnecting Ports.
package can

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Dir says whether a frame was received from the bus or sent by loom.
type Dir uint8

const (
	RX Dir = iota
	TX
)

func (d Dir) String() string {
	if d == TX {
		return "tx"
	}
	return "rx"
}

// Frame is a classic CAN 2.0 frame.
type Frame struct {
	ID       uint32 // 11-bit, or 29-bit when Extended
	Extended bool
	RTR      bool
	Len      uint8
	Data     [8]byte

	Time time.Time // receive / echo time
	Dir  Dir
}

const (
	MaxStdID = 0x7FF
	MaxExtID = 0x1FFFFFFF
)

// Bytes returns the used data bytes.
func (f Frame) Bytes() []byte { return f.Data[:f.Len] }

// String uses can-utils notation: 201#0FA0000000000000, 18DAF110#01,
// 123#R for remote frames.
func (f Frame) String() string {
	var b strings.Builder
	if f.Extended {
		fmt.Fprintf(&b, "%08X#", f.ID)
	} else {
		fmt.Fprintf(&b, "%03X#", f.ID)
	}
	if f.RTR {
		b.WriteString("R")
		return b.String()
	}
	b.WriteString(strings.ToUpper(hex.EncodeToString(f.Bytes())))
	return b.String()
}

// Validate checks ID range and length.
func (f Frame) Validate() error {
	if f.Len > 8 {
		return fmt.Errorf("frame length %d > 8", f.Len)
	}
	if f.Extended && f.ID > MaxExtID || !f.Extended && f.ID > MaxStdID {
		return fmt.Errorf("CAN ID %X out of range", f.ID)
	}
	return nil
}

// ParseFrame parses can-utils notation ("201#0FA0", "18DAF110#01",
// "123#R"). IDs longer than 3 hex digits are extended. Dots and spaces in
// the data are ignored ("201#0F.A0", "201#0F A0").
func ParseFrame(s string) (Frame, error) {
	s = strings.TrimSpace(s)
	idPart, dataPart, ok := strings.Cut(s, "#")
	if !ok {
		return Frame{}, fmt.Errorf("frame %q: expected ID#DATA", s)
	}
	id, err := ParseID(idPart)
	if err != nil {
		return Frame{}, err
	}
	digits := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(idPart), "0x"), "0X")
	f := Frame{ID: id, Extended: len(digits) > 3 || id > MaxStdID}
	if strings.EqualFold(dataPart, "R") {
		f.RTR = true
		return f, f.Validate()
	}
	data, err := ParseData(dataPart)
	if err != nil {
		return Frame{}, err
	}
	f.Len = uint8(copy(f.Data[:], data))
	return f, f.Validate()
}

// ParseID parses a hex CAN ID, with or without 0x.
func ParseID(s string) (uint32, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	id, err := strconv.ParseUint(s, 16, 32)
	if err != nil || s == "" {
		return 0, fmt.Errorf("bad CAN ID %q", s)
	}
	if id > MaxExtID {
		return 0, fmt.Errorf("CAN ID %X out of range", id)
	}
	return uint32(id), nil
}

// ParseData parses up to 8 hex bytes, ignoring spaces and dots.
func ParseData(s string) ([]byte, error) {
	s = strings.NewReplacer(" ", "", ".", "", ":", "").Replace(s)
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("data %q: odd number of hex digits", s)
	}
	data, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("data %q: %w", s, err)
	}
	if len(data) > 8 {
		return nil, fmt.Errorf("data %q: more than 8 bytes", s)
	}
	return data, nil
}
