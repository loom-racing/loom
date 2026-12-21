package workbench

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/can"
)

func TestSnifferChangesAndBaseline(t *testing.T) {
	s := NewSniffer()
	t0 := time.Now()
	s.Add(can.Frame{ID: 0x100, Len: 2, Data: [8]byte{1, 2}, Time: t0})
	s.Add(can.Frame{ID: 0x100, Len: 2, Data: [8]byte{1, 3}, Time: t0.Add(600 * time.Millisecond)})

	v, hasBL := s.View(t0.Add(1200 * time.Millisecond))
	if hasBL || len(v) != 1 || v[0].ID != "100" || v[0].Count != 2 {
		t.Fatalf("view %+v", v)
	}
	// byte 0 last changed at t0 (1.2 s ago), byte 1 at t0+600ms (0.6 s ago)
	if v[0].Changed[0] || !v[0].Changed[1] {
		t.Fatalf("changed = %v", v[0].Changed)
	}
	if v[0].Hz < 1.6 || v[0].Hz > 1.7 {
		t.Fatalf("hz = %v", v[0].Hz)
	}

	s.SetBaseline()
	s.Add(can.Frame{ID: 0x100, Len: 2, Data: [8]byte{9, 3}, Time: t0.Add(700 * time.Millisecond)})
	s.Add(can.Frame{ID: 0x1ABCDEF0, Extended: true, Len: 1, Time: t0.Add(700 * time.Millisecond)})
	v, hasBL = s.View(t0.Add(800 * time.Millisecond))
	if !hasBL || len(v) != 2 {
		t.Fatalf("view %+v", v)
	}
	if !v[0].Diff[0] || v[0].Diff[1] || v[0].New {
		t.Fatalf("diff for known id = %+v", v[0])
	}
	if !v[1].New || v[1].ID != "1ABCDEF0" {
		t.Fatalf("new id = %+v", v[1])
	}
}

func TestParseTemplate(t *testing.T) {
	data, sweep, err := ParseTemplate("01 xx 03")
	if err != nil || sweep != 1 || len(data) != 3 || data[0] != 1 || data[2] != 3 {
		t.Fatalf("got %v %d %v", data, sweep, err)
	}
	for _, bad := range []string{"XX XX", "0", "0102030405060708 09", "ZZ"} {
		if _, _, err := ParseTemplate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSweepLimits(t *testing.T) {
	ok := SweepSpec{IDFrom: 0x100, IDTo: 0x10F, Template: "XX", Rate: 100, Repeat: 2}
	if n, err := ok.total(); err != nil || n != 16*256*2 {
		t.Fatalf("total = %d, %v", n, err)
	}
	for name, s := range map[string]SweepSpec{
		"reversed": {IDFrom: 2, IDTo: 1, Rate: 1, Repeat: 1},
		"rate":     {IDTo: 1, Rate: MaxRate + 1, Repeat: 1},
		"huge":     {IDTo: can.MaxExtID, Extended: true, Template: "XX", Rate: 1, Repeat: 1},
		"std id":   {IDTo: 0x800, Rate: 1, Repeat: 1},
	} {
		if _, err := s.total(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func setup(t *testing.T, bus string) (*Workbench, *can.Port, context.CancelFunc) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := can.NewHub()
	rig := can.NewPort("rig", "virtual:"+bus, log)
	hub.Add(rig)
	ctx, cancel := context.WithCancel(context.Background())
	go hub.Run(ctx)
	for !rig.Status().Up {
		time.Sleep(5 * time.Millisecond)
	}
	w := New(hub, log, t.TempDir())
	go w.Run(ctx)
	time.Sleep(20 * time.Millisecond) // let the sniffer subscribe
	return w, rig, cancel
}

func TestSweepMarkAndRecord(t *testing.T) {
	w, rig, cancel := setup(t, "wb-sweep")
	defer cancel()

	name, err := w.Recorder().Start("", "seat test!")
	if err != nil || !strings.HasSuffix(name, "-seat-test.log") {
		t.Fatalf("Start = %q, %v", name, err)
	}

	id, err := w.StartSweep("rig", SweepSpec{IDFrom: 0x5A0, IDTo: 0x5A0, Template: "00 XX", Rate: 1000, Repeat: 1})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !w.Jobs()[0].Done {
		if time.Now().After(deadline) {
			t.Fatalf("sweep did not finish: %+v", w.Jobs()[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	j := w.Jobs()[0]
	if j.ID != id || j.Sent != 256 || j.Current != "5A0#00FF" {
		t.Fatalf("job = %+v", j)
	}

	m := w.AddMark("moved")
	if len(m.Frames) == 0 || !strings.Contains(m.Frames[0], "5A0#00FF") {
		t.Fatalf("mark frames = %v", m.Frames[:min(3, len(m.Frames))])
	}

	time.Sleep(50 * time.Millisecond) // let echoes reach the recorder
	if err := w.Recorder().Stop(); err != nil {
		t.Fatal(err)
	}
	path, _ := w.Recorder().Path(name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 256 || !strings.HasSuffix(lines[0], " wb-sweep 5A0#0000") {
		t.Fatalf("capture has %d lines, first %q", len(lines), lines[0])
	}
	if rig.Status().TX != 256 {
		t.Fatalf("port TX = %d", rig.Status().TX)
	}

	sn, _ := w.Sniffer("rig")
	v, _ := sn.View(time.Now())
	if len(v) != 1 || v[0].Dir != "tx" || v[0].Count != 256 {
		t.Fatalf("sniffer %+v", v)
	}
}

func TestPeriodicStop(t *testing.T) {
	w, _, cancel := setup(t, "wb-periodic")
	defer cancel()
	f, _ := can.ParseFrame("123#01")
	id, err := w.StartPeriodic("rig", f, 5*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	w.Stop(id)
	time.Sleep(20 * time.Millisecond)
	j := w.Jobs()[0]
	if !j.Done || j.Sent < 5 {
		t.Fatalf("job = %+v", j)
	}
	w.RemoveFinished()
	if len(w.Jobs()) != 0 {
		t.Fatal("finished job not removed")
	}
	if _, err := w.StartPeriodic("rig", f, time.Microsecond); err == nil {
		t.Fatal("too-fast period accepted")
	}
	if _, err := w.StartPeriodic("nope", f, time.Second); err == nil {
		t.Fatal("unknown port accepted")
	}
}

func TestRecorderPathRejectsTraversal(t *testing.T) {
	r := newRecorder(t.TempDir())
	for _, bad := range []string{"../x.log", "a/b.log", ".hidden.log", "x.txt"} {
		if _, err := r.Path(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if p, err := r.Path("20260101-000000.log"); err != nil || filepath.Base(p) != "20260101-000000.log" {
		t.Fatalf("good name: %q %v", p, err)
	}
}
