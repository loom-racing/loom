package can

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

func TestParseAndString(t *testing.T) {
	cases := map[string]string{
		"201#0FA0000000000000": "201#0FA0000000000000",
		"18DAF110#01":          "18DAF110#01",
		"123#R":                "123#R",
		"7ff#":                 "7FF#",
		"0x42#01 02.03":        "042#010203",
	}
	for in, want := range cases {
		f, err := ParseFrame(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := f.String(); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	for _, bad := range []string{"201", "XYZ#00", "201#0", "201#000000000000000000", "#00"} {
		if _, err := ParseFrame(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	for _, f := range []Frame{
		{ID: 0x201, Len: 8, Data: [8]byte{1, 2, 3, 4, 5, 6, 7, 8}},
		{ID: 0x18DAF110, Extended: true, Len: 1, Data: [8]byte{0xAA}},
		{ID: 0x123, RTR: true},
	} {
		buf := encodeFrame(f)
		if got := decodeFrame(buf[:]); got != f {
			t.Errorf("round trip %v -> %v", f, got)
		}
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func waitUp(t *testing.T, p *Port) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !p.Status().Up {
		if time.Now().After(deadline) {
			t.Fatalf("port %s never came up: %s", p.Name(), p.Status().LastErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestVirtualPortsExchangeFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := NewPort("a", "virtual:test-exchange", quietLog())
	b := NewPort("b", "virtual:test-exchange", quietLog())
	go a.Run(ctx)
	go b.Run(ctx)
	waitUp(t, a)
	waitUp(t, b)

	subA := a.Subscribe(4, nil)
	subB := b.Subscribe(4, func(f Frame) bool { return f.ID == 0x201 })
	defer subA.Close()
	defer subB.Close()

	if err := a.Send(Frame{ID: 0x100, Len: 1}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(Frame{ID: 0x201, Len: 2, Data: [8]byte{0x0F, 0xA0}}); err != nil {
		t.Fatal(err)
	}

	got := <-subB.C // 0x100 filtered out
	if got.ID != 0x201 || got.Dir != RX || got.Data[1] != 0xA0 {
		t.Fatalf("b got %+v", got)
	}
	if echo := <-subA.C; echo.ID != 0x100 || echo.Dir != TX {
		t.Fatalf("a echo %+v", echo)
	}
}

func TestSendWhileDownCountsError(t *testing.T) {
	p := NewPort("x", "nonexistent0", quietLog())
	if err := p.Send(Frame{ID: 1}); err == nil {
		t.Fatal("send on a down port succeeded")
	}
	if p.Status().TXErrors != 1 {
		t.Fatalf("TXErrors = %d", p.Status().TXErrors)
	}
	if err := p.Send(Frame{ID: 0x800}); err == nil {
		t.Fatal("out-of-range standard ID accepted")
	}
}

func TestPortReconnects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := NewPort("r", "virtual:test-reconnect", quietLog())
	conns := make(chan Conn, 4)
	p.open = func(iface string) (Conn, error) {
		c, err := Open(iface)
		conns <- c
		return c, err
	}
	go p.Run(ctx)
	waitUp(t, p)
	(<-conns).Close() // simulate the adapter vanishing
	select {
	case <-conns: // reopened
	case <-time.After(3 * time.Second):
		t.Fatal("port did not reopen")
	}
	waitUp(t, p)
}

// TestSocketCAN runs against vcan0 when it exists (see deploy/nixos).
func TestSocketCAN(t *testing.T) {
	if _, err := net.InterfaceByName("vcan0"); err != nil {
		t.Skip("vcan0 not available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := NewPort("a", "vcan0", quietLog())
	b := NewPort("b", "vcan0", quietLog())
	go a.Run(ctx)
	go b.Run(ctx)
	waitUp(t, a)
	waitUp(t, b)
	subA, subB := a.Subscribe(16, nil), b.Subscribe(16, nil)
	defer subA.Close()
	defer subB.Close()

	want := Frame{ID: 0x18DAF110, Extended: true, Len: 3, Data: [8]byte{1, 2, 3}}
	if err := a.Send(want); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sub *FrameSub
		dir Dir
	}{{subA, TX}, {subB, RX}} {
		select {
		case f := <-c.sub.C:
			if f.ID != want.ID || f.Data != want.Data || f.Dir != c.dir {
				t.Fatalf("got %+v dir %v, want %v dir %v", f, f.Dir, want, c.dir)
			}
		case <-time.After(time.Second):
			t.Fatal("frame not received")
		}
	}
}
