package main

import (
	"testing"

	"github.com/loom-racing/loom/sdk"
	"github.com/loom-racing/loom/sdk/sdktest"
)

func TestShiftLight(t *testing.T) {
	m, err := newShiftLight(sdk.Decoder("threshold = 6500\nport = \"rig\"\nbutton_id = 0x100\n"))
	if err != nil {
		t.Fatal(err)
	}
	h := sdktest.NewHost("shift")
	h.Start(t, m)

	h.Inject(sdk.Signal{Name: "car.rpm", Value: 6000})
	h.Inject(sdk.Signal{Name: "car.rpm", Value: 6800})
	h.WaitFor(t, func() bool { v, _ := h.Value("example.shift_light"); return v == 1 })
	h.WaitFor(t, func() bool {
		sent := h.Port("rig").Sent()
		return len(sent) > 0 && sent[len(sent)-1].ID == 0x3F0 && sent[len(sent)-1].Data[0] == 1
	})

	h.WaitFor(t, h.Port("rig").Subscribed)
	h.Port("rig").Receive(sdk.Frame{ID: 0x101, Data: []byte{9}}, sdk.Frame{ID: 0x100, Data: []byte{3}})
	h.WaitFor(t, func() bool { v, _ := h.Value("example.button"); return v == 3 })
}

func TestShiftLightOptions(t *testing.T) {
	for _, opts := range []string{"threshold = -1", "frame_id = 0x800", "treshold = 7000", "threshold = \"x\""} {
		if _, err := newShiftLight(sdk.Decoder(opts)); err == nil {
			t.Errorf("%q accepted", opts)
		}
	}
}
