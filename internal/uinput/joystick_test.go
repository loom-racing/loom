package uinput

import (
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/loom-racing/loom/internal/bus"
)

// Struct layouts must match the kernel's exactly.
func TestStructSizes(t *testing.T) {
	if s := unsafe.Sizeof(uinputSetup{}); s != 92 {
		t.Errorf("uinput_setup = %d bytes, want 92", s)
	}
	if s := unsafe.Sizeof(uinputAbsSetup{}); s != 28 {
		t.Errorf("uinput_abs_setup = %d bytes, want 28", s)
	}
}

func TestButtonCodes(t *testing.T) {
	for n, want := range map[int]uint16{1: 0x120, 16: 0x12f, 17: 0x2c0, 56: 0x2e7} {
		if got, err := ButtonCode(n); err != nil || got != want {
			t.Errorf("button %d = %#x %v, want %#x", n, got, err, want)
		}
	}
	for _, bad := range []int{0, 57} {
		if _, err := ButtonCode(bad); err == nil {
			t.Errorf("button %d accepted", bad)
		}
	}
}

func f(v float64) *float64 { return &v }

func testJoystick(t *testing.T) *Joystick {
	t.Helper()
	m, err := newJoystick(func(v any) error {
		o := v.(*joystickOptions)
		o.Axes = []AxisMap{{Signal: "input.throttle", Axis: "Z"}, {Signal: "temp", Axis: "rx", Min: -40, Max: 120}}
		o.Buttons = []ButtonMap{
			{Signal: "input.shifter.gear", Button: 1, Equals: f(1)},
			{Signal: "input.shifter.gear", Button: 7, Equals: f(-1)},
			{Signal: "input.shifter.up", Button: 20},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m.(*Joystick)
}

func TestStateEmitsOnlyChanges(t *testing.T) {
	j := testJoystick(t)
	s := newState(j)

	evs := s.events(map[string]float64{"input.throttle": 0.5, "temp": 200, "input.shifter.gear": 1})
	want := []Event{Abs(0x02, 32768), Abs(0x03, AxisMax), Key(0x120, true)}
	if len(evs) != len(want) {
		t.Fatalf("events %v, want %v", evs, want)
	}
	for i := range want {
		if evs[i] != want[i] {
			t.Fatalf("event %d = %v, want %v", i, evs[i], want[i])
		}
	}
	if evs := s.events(map[string]float64{"input.throttle": 0.5}); len(evs) != 0 {
		t.Fatalf("unchanged value emitted %v", evs)
	}
	evs = s.events(map[string]float64{"input.shifter.gear": -1})
	if len(evs) != 2 || evs[0] != Key(0x120, false) || evs[1] != Key(0x126, true) {
		t.Fatalf("gear change -> %v", evs)
	}
	if spec := j.spec(); len(spec.Buttons) != 3 || spec.Buttons[0] != btnTrigger {
		t.Fatalf("spec buttons %v", spec.Buttons)
	}
}

func TestConfigErrors(t *testing.T) {
	cases := map[string]func(axes *[]AxisMap, btns *[]ButtonMap){
		"unknown axis": func(a *[]AxisMap, _ *[]ButtonMap) { *a = []AxisMap{{Signal: "s", Axis: "q"}} },
		"axis twice":   func(a *[]AxisMap, _ *[]ButtonMap) { *a = []AxisMap{{Signal: "s", Axis: "x"}, {Signal: "t", Axis: "X"}} },
		"button range": func(_ *[]AxisMap, b *[]ButtonMap) { *b = []ButtonMap{{Signal: "s", Button: 99}} },
		"no signal":    func(_ *[]AxisMap, b *[]ButtonMap) { *b = []ButtonMap{{Button: 2}} },
		"nothing":      func(*[]AxisMap, *[]ButtonMap) {},
		"empty range":  func(a *[]AxisMap, _ *[]ButtonMap) { *a = []AxisMap{{Signal: "s", Axis: "x", Min: 1, Max: 1}} },
	}
	for name, set := range cases {
		_, err := newJoystick(func(v any) error {
			o := v.(*joystickOptions)
			set(&o.Axes, &o.Buttons)
			return nil
		})
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestRealDevice creates an actual virtual joystick. It is opt-in because
// Steam and desktops react to new controllers:
//
//	LOOM_TEST_UINPUT=1 go test ./internal/uinput
func TestRealDevice(t *testing.T) {
	if os.Getenv("LOOM_TEST_UINPUT") == "" {
		t.Skip("set LOOM_TEST_UINPUT=1 to create a real uinput device")
	}
	j := testJoystick(t)
	dev, err := Create(j.spec())
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	node := dev.EventNode()
	t.Logf("created %s", node)
	if node == "" {
		t.Fatal("event node not found")
	}
	// udev tags joysticks for the logged-in user (uaccess) shortly after
	// creation; that is also how games get to read the device.
	var in *os.File
	for range 50 {
		if in, err = os.Open(node); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Skipf("can't read %s to verify events: %v", node, err)
	}
	defer in.Close()
	if out, err := exec.Command("udevadm", "info", "--query=property", node).Output(); err == nil {
		if !strings.Contains(string(out), "ID_INPUT_JOYSTICK=1") {
			t.Errorf("udev does not classify the device as a joystick:\n%s", out)
		}
	}

	if err := dev.Emit(Abs(0x02, 12345)); err != nil {
		t.Fatal(err)
	}
	in.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, eventSize)
	for {
		if _, err := in.Read(buf); err != nil {
			t.Fatal(err)
		}
		typ := binary.NativeEndian.Uint16(buf[16:])
		code := binary.NativeEndian.Uint16(buf[18:])
		val := int32(binary.NativeEndian.Uint32(buf[20:]))
		if typ == evAbs && code == 0x02 {
			if val != 12345 {
				t.Fatalf("axis value %d", val)
			}
			return
		}
	}
}

func TestStaleSignalsGoNeutral(t *testing.T) {
	j := testJoystick(t)
	j.Timeout = 50 * time.Millisecond
	s := newState(j)
	s.events(map[string]float64{"input.throttle": 1, "input.shifter.gear": 1})

	b := bus.New()
	b.Set("input.throttle", 1)
	b.Publish(bus.Update{Name: "input.shifter.gear", Value: 1, Time: time.Now().Add(-time.Second)})
	stale := j.staleValues(b, j.signals(), time.Now())
	if _, ok := stale["input.throttle"]; ok {
		t.Fatal("fresh throttle marked stale")
	}
	evs := s.events(stale)
	// gear button released; "temp" and "input.shifter.up" never seen -> already neutral
	if len(evs) != 1 || evs[0] != Key(0x120, false) {
		t.Fatalf("stale events %v", evs)
	}
}
