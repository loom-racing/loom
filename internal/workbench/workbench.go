package workbench

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/can"
)

// Limits that keep a typo from flooding the bus for hours.
const (
	MaxRate       = 2000 // frames per second per job
	MaxSweepTotal = 10_000_000
	recentKeep    = 5 * time.Second // sent-frame history kept for marks
	markWindow    = 2 * time.Second // frames before a mark that get attached
)

// Workbench is shared by all UI clients.
type Workbench struct {
	hub *can.Hub
	log *slog.Logger
	rec *Recorder

	mu       sync.Mutex
	sniffers map[string]*Sniffer
	jobs     map[int]*Job
	nextJob  int
	marks    []Mark
}

func New(hub *can.Hub, log *slog.Logger, captureDir string) *Workbench {
	w := &Workbench{
		hub: hub, log: log.With("component", "workbench"),
		sniffers: map[string]*Sniffer{}, jobs: map[int]*Job{},
	}
	w.rec = newRecorder(captureDir)
	for _, p := range hub.Ports() {
		w.sniffers[p.Name()] = NewSniffer()
	}
	return w
}

// Run feeds the sniffers until ctx is cancelled.
func (w *Workbench) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, p := range w.hub.Ports() {
		sn := w.sniffers[p.Name()]
		sub := p.Subscribe(4096, nil)
		wg.Go(func() {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case f := <-sub.C:
					sn.Add(f)
					w.rec.write(p, f)
				}
			}
		})
	}
	wg.Wait()
	w.StopAll()
	w.rec.Stop()
}

func (w *Workbench) Sniffer(port string) (*Sniffer, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.sniffers[port]
	if !ok {
		return nil, fmt.Errorf("no CAN port %q", port)
	}
	return s, nil
}

func (w *Workbench) Recorder() *Recorder { return w.rec }

// SendOnce sends a single frame.
func (w *Workbench) SendOnce(port string, f can.Frame) error {
	p, err := w.hub.Port(port)
	if err != nil {
		return err
	}
	return p.Send(f)
}

// Job is a running sender (periodic or sweep).
type Job struct {
	ID      int
	Port    string
	Kind    string // "periodic" | "sweep"
	Desc    string
	Started time.Time
	Total   uint64 // sweep only

	cancel context.CancelFunc

	mu      sync.Mutex
	sent    uint64
	errors  uint64
	lastErr string
	current string
	done    bool
	recent  []sent
}

type sent struct {
	t time.Time
	f string
}

func (j *Job) record(f can.Frame, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	j.current = f.String()
	if err != nil {
		j.errors++
		j.lastErr = err.Error()
		return
	}
	j.sent++
	j.recent = append(j.recent, sent{now, j.current})
	// Drop history older than recentKeep, amortised: only trim once the
	// oldest entry is twice that old.
	if now.Sub(j.recent[0].t) > 2*recentKeep {
		cut := sort.Search(len(j.recent), func(i int) bool { return now.Sub(j.recent[i].t) <= recentKeep })
		j.recent = append(j.recent[:0], j.recent[cut:]...)
	}
}

// JobView is a job snapshot for the UI.
type JobView struct {
	ID      int    `json:"id"`
	Port    string `json:"port"`
	Kind    string `json:"kind"`
	Desc    string `json:"desc"`
	Sent    uint64 `json:"sent"`
	Total   uint64 `json:"total"`
	Errors  uint64 `json:"errors"`
	LastErr string `json:"last_err"`
	Current string `json:"current"`
	Done    bool   `json:"done"`
	Seconds int64  `json:"seconds"`
}

func (j *Job) view() JobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	return JobView{
		ID: j.ID, Port: j.Port, Kind: j.Kind, Desc: j.Desc, Sent: j.sent, Total: j.Total,
		Errors: j.errors, LastErr: j.lastErr, Current: j.current, Done: j.done,
		Seconds: int64(time.Since(j.Started).Seconds()),
	}
}

// Jobs lists jobs, newest first. Finished jobs stay listed until removed.
func (w *Workbench) Jobs() []JobView {
	w.mu.Lock()
	jobs := make([]*Job, 0, len(w.jobs))
	for _, j := range w.jobs {
		jobs = append(jobs, j)
	}
	w.mu.Unlock()
	out := make([]JobView, len(jobs))
	for i, j := range jobs {
		out[i] = j.view()
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID > out[b].ID })
	return out
}

func (w *Workbench) startJob(port, kind, desc string, total uint64, run func(ctx context.Context, p *can.Port, j *Job)) (int, error) {
	p, err := w.hub.Port(port)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.nextJob++
	j := &Job{ID: w.nextJob, Port: port, Kind: kind, Desc: desc, Total: total, Started: time.Now(), cancel: cancel}
	w.jobs[j.ID] = j
	w.mu.Unlock()
	w.log.Info("job started", "id", j.ID, "kind", kind, "desc", desc)
	go func() {
		run(ctx, p, j)
		j.mu.Lock()
		j.done = true
		j.mu.Unlock()
		cancel()
	}()
	return j.ID, nil
}

// StartPeriodic sends f every period until stopped: keepalives, wake-up
// messages, simulated modules.
func (w *Workbench) StartPeriodic(port string, f can.Frame, period time.Duration) (int, error) {
	if err := f.Validate(); err != nil {
		return 0, err
	}
	if period < time.Second/MaxRate {
		return 0, fmt.Errorf("period must be at least %v", time.Second/MaxRate)
	}
	desc := fmt.Sprintf("%s every %v", f, period)
	return w.startJob(port, "periodic", desc, 0, func(ctx context.Context, p *can.Port, j *Job) {
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			j.record(f, p.Send(f))
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

// SweepSpec describes a brute-force sweep: every ID in [IDFrom, IDTo], and
// if Template contains "XX", every value 00..FF in that byte; each frame is
// sent Repeat times at Rate frames per second.
type SweepSpec struct {
	IDFrom, IDTo uint32
	Extended     bool
	Template     string // e.g. "00 XX 00 00"; "" sends zero-length frames
	Rate         int
	Repeat       int
}

// ParseTemplate returns the template bytes and the index of the swept
// byte (-1 if none).
func ParseTemplate(s string) ([]byte, int, error) {
	s = strings.ToUpper(strings.NewReplacer(" ", "", ".", "", ":", "").Replace(s))
	if len(s)%2 != 0 {
		return nil, -1, errors.New("template: odd number of hex digits")
	}
	if len(s) > 16 {
		return nil, -1, errors.New("template: more than 8 bytes")
	}
	sweep := -1
	var data []byte
	for i := 0; i < len(s); i += 2 {
		tok := s[i : i+2]
		if tok == "XX" {
			if sweep >= 0 {
				return nil, -1, errors.New("template: only one XX byte may be swept")
			}
			sweep = i / 2
			data = append(data, 0)
			continue
		}
		b, err := can.ParseData(tok)
		if err != nil {
			return nil, -1, fmt.Errorf("template: %w", err)
		}
		data = append(data, b[0])
	}
	return data, sweep, nil
}

func (s SweepSpec) total() (uint64, error) {
	if s.IDTo < s.IDFrom {
		return 0, errors.New("ID range is reversed")
	}
	limit := uint32(can.MaxStdID)
	if s.Extended {
		limit = can.MaxExtID
	}
	if s.IDTo > limit {
		return 0, fmt.Errorf("ID %X out of range", s.IDTo)
	}
	if s.Rate < 1 || s.Rate > MaxRate {
		return 0, fmt.Errorf("rate must be 1..%d frames/s", MaxRate)
	}
	if s.Repeat < 1 {
		return 0, errors.New("repeat must be at least 1")
	}
	_, sweep, err := ParseTemplate(s.Template)
	if err != nil {
		return 0, err
	}
	values := uint64(1)
	if sweep >= 0 {
		values = 256
	}
	t := uint64(s.IDTo-s.IDFrom+1) * values * uint64(s.Repeat)
	if t > MaxSweepTotal {
		return 0, fmt.Errorf("sweep is %d frames; limit is %d", t, MaxSweepTotal)
	}
	return t, nil
}

func (w *Workbench) StartSweep(port string, s SweepSpec) (int, error) {
	total, err := s.total()
	if err != nil {
		return 0, err
	}
	data, sweep, _ := ParseTemplate(s.Template)
	desc := fmt.Sprintf("IDs %X-%X data %q, %d/s ×%d", s.IDFrom, s.IDTo, s.Template, s.Rate, s.Repeat)
	return w.startJob(port, "sweep", desc, total, func(ctx context.Context, p *can.Port, j *Job) {
		t := time.NewTicker(time.Second / time.Duration(s.Rate))
		defer t.Stop()
		hi := 0
		if sweep >= 0 {
			hi = 255
		}
		for id := s.IDFrom; id <= s.IDTo; id++ {
			for v := 0; v <= hi; v++ {
				f := can.Frame{ID: id, Extended: s.Extended, Len: uint8(len(data))}
				copy(f.Data[:], data)
				if sweep >= 0 {
					f.Data[sweep] = byte(v)
				}
				for range s.Repeat {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
					}
					j.record(f, p.Send(f))
				}
			}
		}
	})
}

// Stop cancels a job; StopAll cancels every job.
func (w *Workbench) Stop(id int) error {
	w.mu.Lock()
	j, ok := w.jobs[id]
	w.mu.Unlock()
	if !ok {
		return fmt.Errorf("no job %d", id)
	}
	j.cancel()
	return nil
}

func (w *Workbench) StopAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, j := range w.jobs {
		j.cancel()
	}
}

// RemoveFinished forgets jobs that are done.
func (w *Workbench) RemoveFinished() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, j := range w.jobs {
		if j.view().Done {
			delete(w.jobs, id)
		}
	}
}

// Mark is a moment the user flagged ("the seat just moved"), with the
// frames the workbench sent shortly before it.
type Mark struct {
	Time   time.Time `json:"time"`
	Note   string    `json:"note"`
	Frames []string  `json:"frames"` // newest first, "job 3: 0x5A1#00FF"
}

// AddMark records a mark with frames sent in the last markWindow.
func (w *Workbench) AddMark(note string) Mark {
	now := time.Now()
	m := Mark{Time: now, Note: note}
	w.mu.Lock()
	jobs := make([]*Job, 0, len(w.jobs))
	for _, j := range w.jobs {
		jobs = append(jobs, j)
	}
	w.mu.Unlock()
	type tagged struct {
		t time.Time
		s string
	}
	var all []tagged
	for _, j := range jobs {
		j.mu.Lock()
		for _, r := range j.recent {
			if now.Sub(r.t) <= markWindow {
				all = append(all, tagged{r.t, fmt.Sprintf("job %d: %s", j.ID, r.f)})
			}
		}
		j.mu.Unlock()
	}
	sort.Slice(all, func(a, b int) bool { return all[a].t.After(all[b].t) })
	for _, a := range all {
		m.Frames = append(m.Frames, fmt.Sprintf("-%dms %s", now.Sub(a.t).Milliseconds(), a.s))
	}
	w.mu.Lock()
	w.marks = append([]Mark{m}, w.marks...)
	w.mu.Unlock()
	return m
}

func (w *Workbench) Marks() []Mark {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Mark(nil), w.marks...)
}

func (w *Workbench) ClearMarks() {
	w.mu.Lock()
	w.marks = nil
	w.mu.Unlock()
}
