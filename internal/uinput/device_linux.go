// Package uinput creates virtual input devices through /dev/uinput and the
// uinput.joystick module that drives one from bus signals. Games (native or
// through Proton/SDL) see them as ordinary USB joysticks.
package uinput

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux input constants (include/uapi/linux/input-event-codes.h).
const (
	evSyn = 0x00
	evKey = 0x01
	evAbs = 0x03

	synReport = 0

	btnTrigger      = 0x120 // first of 16 BTN_JOYSTICK buttons
	btnTriggerHappy = 0x2c0 // BTN_TRIGGER_HAPPY1, 40 more buttons

	busUSB = 0x03

	// Axis range reported to games.
	AxisMax = 65535
)

// uinput ioctls (include/uapi/linux/uinput.h), 'U' = 0x55.
const (
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	uiDevSetup   = 0x405c5503 // _IOW('U', 3, struct uinput_setup), 92 bytes
	uiAbsSetup   = 0x401c5504 // _IOW('U', 4, struct uinput_abs_setup), 28 bytes
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiSetAbsBit  = 0x40045567
)

func uiGetSysname(n int) uintptr { return uintptr(2<<30 | n<<16 | 0x55<<8 | 44) }

// AxisCodes maps config names to ABS_* codes.
var AxisCodes = map[string]uint16{
	"x": 0x00, "y": 0x01, "z": 0x02, "rx": 0x03, "ry": 0x04, "rz": 0x05,
	"throttle": 0x06, "rudder": 0x07, "wheel": 0x08, "gas": 0x09, "brake": 0x0a,
}

// MaxButtons is the number of joystick buttons a device can have.
const MaxButtons = 56

// ButtonCode returns the key code of joystick button n (1-based): the 16
// BTN_JOYSTICK codes first (what most games expect), then BTN_TRIGGER_HAPPY.
func ButtonCode(n int) (uint16, error) {
	switch {
	case n >= 1 && n <= 16:
		return uint16(btnTrigger + n - 1), nil
	case n > 16 && n <= MaxButtons:
		return uint16(btnTriggerHappy + n - 17), nil
	}
	return 0, fmt.Errorf("button %d out of range 1..%d", n, MaxButtons)
}

type inputID struct {
	Bustype, Vendor, Product, Version uint16
}

type uinputSetup struct {
	ID           inputID
	Name         [80]byte
	FFEffectsMax uint32
}

type absInfo struct {
	Value, Minimum, Maximum, Fuzz, Flat, Resolution int32
}

type uinputAbsSetup struct {
	Code uint16
	_    uint16
	Info absInfo
}

// Spec describes a device to create.
type Spec struct {
	Name            string
	Vendor, Product uint16
	Axes            []uint16 // ABS_* codes
	Buttons         []uint16 // KEY/BTN codes
}

// Device is a live virtual input device.
type Device struct {
	f       *os.File
	sysname string
}

// Create registers the device with the kernel.
func Create(s Spec) (*Device, error) {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/uinput: %w (is hardware.uinput enabled and are you in the uinput group?)", err)
	}
	d := &Device{f: f}
	if err := d.setup(s); err != nil {
		f.Close()
		return nil, err
	}
	return d, nil
}

func (d *Device) ioctl(req, arg uintptr) error {
	rc, err := d.f.SyscallConn()
	if err != nil {
		return err
	}
	var errno unix.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, req, arg)
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

func (d *Device) setup(s Spec) error {
	if len(s.Buttons) > 0 {
		if err := d.ioctl(uiSetEvBit, evKey); err != nil {
			return fmt.Errorf("UI_SET_EVBIT EV_KEY: %w", err)
		}
		for _, b := range s.Buttons {
			if err := d.ioctl(uiSetKeyBit, uintptr(b)); err != nil {
				return fmt.Errorf("UI_SET_KEYBIT %#x: %w", b, err)
			}
		}
	}
	if len(s.Axes) > 0 {
		if err := d.ioctl(uiSetEvBit, evAbs); err != nil {
			return fmt.Errorf("UI_SET_EVBIT EV_ABS: %w", err)
		}
		for _, a := range s.Axes {
			if err := d.ioctl(uiSetAbsBit, uintptr(a)); err != nil {
				return fmt.Errorf("UI_SET_ABSBIT %#x: %w", a, err)
			}
			as := uinputAbsSetup{Code: a, Info: absInfo{Minimum: 0, Maximum: AxisMax}}
			if err := d.ioctl(uiAbsSetup, uintptr(unsafe.Pointer(&as))); err != nil {
				return fmt.Errorf("UI_ABS_SETUP %#x: %w", a, err)
			}
		}
	}
	setup := uinputSetup{ID: inputID{Bustype: busUSB, Vendor: s.Vendor, Product: s.Product, Version: 1}}
	copy(setup.Name[:len(setup.Name)-1], s.Name)
	if err := d.ioctl(uiDevSetup, uintptr(unsafe.Pointer(&setup))); err != nil {
		return fmt.Errorf("UI_DEV_SETUP: %w", err)
	}
	if err := d.ioctl(uiDevCreate, 0); err != nil {
		return fmt.Errorf("UI_DEV_CREATE: %w", err)
	}
	var name [64]byte
	if d.ioctl(uiGetSysname(len(name)), uintptr(unsafe.Pointer(&name[0]))) == nil {
		d.sysname = strings.TrimRight(string(name[:]), "\x00")
	}
	return nil
}

// EventNode returns the /dev/input/eventN path of the device, if known.
func (d *Device) EventNode() string {
	if d.sysname == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join("/sys/devices/virtual/input", d.sysname, "event*"))
	if len(matches) == 0 {
		return ""
	}
	return "/dev/input/" + filepath.Base(matches[0])
}

// Event is one input event.
type Event struct {
	Type, Code uint16
	Value      int32
}

func Abs(code uint16, v int32) Event { return Event{evAbs, code, v} }
func Key(code uint16, down bool) Event {
	if down {
		return Event{evKey, code, 1}
	}
	return Event{evKey, code, 0}
}

const eventSize = 24 // struct input_event on 64-bit: timeval(16) + type + code + value

// Emit writes the events followed by SYN_REPORT in a single write, so the
// game sees them as one atomic update.
func (d *Device) Emit(events ...Event) error {
	if len(events) == 0 {
		return nil
	}
	buf := make([]byte, 0, (len(events)+1)*eventSize)
	for _, e := range append(events, Event{evSyn, synReport, 0}) {
		var b [eventSize]byte // zero time: the kernel stamps it
		binary.NativeEndian.PutUint16(b[16:], e.Type)
		binary.NativeEndian.PutUint16(b[18:], e.Code)
		binary.NativeEndian.PutUint32(b[20:], uint32(e.Value))
		buf = append(buf, b[:]...)
	}
	_, err := d.f.Write(buf)
	return err
}

// Close destroys the device.
func (d *Device) Close() error {
	return errors.Join(d.ioctl(uiDevDestroy, 0), d.f.Close())
}
