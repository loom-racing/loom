package main

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/loom-racing/loom/sdk"
)

type options struct {
	RPM       string  `toml:"rpm"`       // input signal
	Threshold float64 `toml:"threshold"` // rpm at which the light turns on
	Output    string  `toml:"output"`    // published signal, 0/1
	Port      string  `toml:"port"`      // CAN port name; empty = no CAN
	FrameID   uint32  `toml:"frame_id"`  // frame sent with the light state
	ButtonID  uint32  `toml:"button_id"` // frame whose first byte is a button; 0 = none
}

type shiftLight struct{ opts options }

func newShiftLight(decode sdk.DecodeFunc) (sdk.Module, error) {
	o := options{RPM: "car.rpm", Threshold: 7000, Output: "example.shift_light", FrameID: 0x3F0}
	if err := decode(&o); err != nil {
		return nil, err
	}
	if o.Threshold <= 0 {
		return nil, errors.New("threshold must be positive")
	}
	if o.FrameID > 0x7FF || o.ButtonID > 0x7FF {
		return nil, errors.New("frame ids must be 11-bit (max 0x7FF)")
	}
	return &shiftLight{opts: o}, nil
}

func (s *shiftLight) Run(ctx context.Context, h sdk.Host) error {
	sub, err := h.Subscribe(s.opts.RPM)
	if err != nil {
		return err
	}
	defer sub.Close()

	var buttons <-chan []sdk.Frame
	if s.opts.Port != "" && s.opts.ButtonID != 0 {
		fs, err := h.CAN(s.opts.Port).Subscribe(sdk.FrameOptions{Filters: []sdk.Filter{sdk.ExactID(s.opts.ButtonID)}})
		if err != nil {
			return err
		}
		defer fs.Close()
		buttons = fs.C
	}

	// Resend the state periodically: real modules often switch off
	// without a keepalive.
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()

	// The page runs on other goroutines, so it shares atomics with this loop.
	var on, test atomic.Bool
	if err := h.ServePage(page(&on, &test)); err != nil {
		h.Log().Warn("no page", "err", err) // e.g. an older loom; the light still works
	}

	rpm := 0.0
	update := func() {
		if now := test.Load() || rpm >= s.opts.Threshold; now != on.Load() {
			on.Store(now)
			h.Set(s.opts.Output, b2f(now))
			s.sendCAN(h, now)
		}
	}
	h.Set(s.opts.Output, 0)
	h.Log().Info("shift light ready", "threshold", s.opts.Threshold, "can", s.opts.Port != "")
	for {
		select {
		case <-ctx.Done():
			return nil
		case batch, ok := <-sub.C:
			if !ok {
				return nil
			}
			rpm = batch[len(batch)-1].Value
			update()
		case frames := <-buttons:
			for _, f := range frames {
				if len(f.Data) > 0 {
					h.Set("example.button", float64(f.Data[0]))
				}
			}
		case <-tick.C:
			update() // the page's test button
			s.sendCAN(h, on.Load())
		}
	}
}

func (s *shiftLight) sendCAN(h sdk.Host, on bool) {
	if s.opts.Port == "" {
		return
	}
	var b byte
	if on {
		b = 1
	}
	if err := h.CAN(s.opts.Port).Send(sdk.Frame{ID: s.opts.FrameID, Data: []byte{b}}); err != nil {
		h.Log().Debug("CAN send failed", "err", err)
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
