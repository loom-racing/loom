// Package workbench is loom's CAN reverse-engineering toolkit: a per-ID
// sniffer with change and baseline highlighting, one-shot and periodic
// senders, ID/byte sweeps with "mark" support, and candump-format capture.
package workbench

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/can"
)

// changedFor is how long a changed byte stays highlighted.
const changedFor = time.Second

type key uint32

func keyOf(f can.Frame) key {
	k := key(f.ID)
	if f.Extended {
		k |= 1 << 31
	}
	return k
}

type entry struct {
	frame     can.Frame
	count     uint64
	interval  float64 // EWMA of seconds between frames
	changedAt [8]time.Time
}

type baseline struct {
	len  uint8
	data [8]byte
}

// Sniffer keeps the latest frame per CAN ID, like cansniffer.
type Sniffer struct {
	mu       sync.Mutex
	entries  map[key]*entry
	baseline map[key]baseline // nil when no baseline is set
}

func NewSniffer() *Sniffer { return &Sniffer{entries: map[key]*entry{}} }

func (s *Sniffer) Add(f can.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := keyOf(f)
	e, ok := s.entries[k]
	if !ok {
		e = &entry{frame: f, count: 1}
		for i := range f.Len {
			e.changedAt[i] = f.Time
		}
		s.entries[k] = e
		return
	}
	dt := f.Time.Sub(e.frame.Time).Seconds()
	if e.interval == 0 {
		e.interval = dt
	} else {
		e.interval = 0.9*e.interval + 0.1*dt
	}
	for i := range max(f.Len, e.frame.Len) {
		if i >= f.Len || i >= e.frame.Len || f.Data[i] != e.frame.Data[i] {
			e.changedAt[i] = f.Time
		}
	}
	e.frame = f
	e.count++
}

// Clear forgets all IDs (the baseline stays).
func (s *Sniffer) Clear() {
	s.mu.Lock()
	s.entries = map[key]*entry{}
	s.mu.Unlock()
}

// SetBaseline remembers the current data of every ID. From then on the view
// flags bytes that differ from it and IDs that weren't there: press a button
// on the seat and see exactly what moved.
func (s *Sniffer) SetBaseline() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.baseline = map[key]baseline{}
	for k, e := range s.entries {
		s.baseline[k] = baseline{len: e.frame.Len, data: e.frame.Data}
	}
}

func (s *Sniffer) ClearBaseline() {
	s.mu.Lock()
	s.baseline = nil
	s.mu.Unlock()
}

// EntryView is one row of the sniffer table, ready for JSON.
type EntryView struct {
	ID      string   `json:"id"`
	Dir     string   `json:"dir"`
	Bytes   []string `json:"bytes"`
	Changed []bool   `json:"changed"` // changed in the last second
	Diff    []bool   `json:"diff"`    // differs from baseline
	New     bool     `json:"new"`     // ID not in baseline
	Count   uint64   `json:"count"`
	Hz      float64  `json:"hz"`
	AgeMs   int64    `json:"age_ms"`
}

// View returns all rows sorted by ID, plus whether a baseline is set.
func (s *Sniffer) View(now time.Time) ([]EntryView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]key, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	out := make([]EntryView, 0, len(keys))
	for _, k := range keys {
		e := s.entries[k]
		f := e.frame
		v := EntryView{
			Dir:   f.Dir.String(),
			Count: e.count,
			AgeMs: now.Sub(f.Time).Milliseconds(),
		}
		if f.Extended {
			v.ID = fmt.Sprintf("%08X", f.ID)
		} else {
			v.ID = fmt.Sprintf("%03X", f.ID)
		}
		if e.interval > 0 {
			v.Hz = 1 / e.interval
		}
		bl, inBaseline := s.baseline[k]
		v.New = s.baseline != nil && !inBaseline
		for i := range f.Len {
			v.Bytes = append(v.Bytes, fmt.Sprintf("%02X", f.Data[i]))
			v.Changed = append(v.Changed, now.Sub(e.changedAt[i]) < changedFor)
			v.Diff = append(v.Diff, inBaseline && (i >= bl.len || bl.data[i] != f.Data[i]))
		}
		out = append(out, v)
	}
	return out, s.baseline != nil
}
