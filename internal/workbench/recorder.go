package workbench

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/can"
)

// Recorder writes CAN traffic to candump log files
// ("(1700000000.123456) can0 201#0FA0..."), which can-utils' canplayer,
// SavvyCAN and most CAN tools can read.
type Recorder struct {
	dir string

	mu      sync.Mutex
	file    *os.File
	w       *bufio.Writer
	name    string
	port    string // "" = all ports
	frames  uint64
	started time.Time
}

func newRecorder(dir string) *Recorder { return &Recorder{dir: dir} }

// DefaultCaptureDir is $XDG_STATE_HOME/loom/captures.
func DefaultCaptureDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "loom", "captures")
}

// RecorderStatus is shown in the UI.
type RecorderStatus struct {
	Recording bool   `json:"recording"`
	Name      string `json:"name"`
	Port      string `json:"port"`
	Frames    uint64 `json:"frames"`
	Seconds   int64  `json:"seconds"`
}

func (r *Recorder) Status() RecorderStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := RecorderStatus{Recording: r.file != nil, Name: r.name, Port: r.port, Frames: r.frames}
	if r.file != nil {
		s.Seconds = int64(time.Since(r.started).Seconds())
	}
	return s
}

// Start begins a capture of one port ("" for all). label becomes part of the
// file name, e.g. "seat-forward-button".
func (r *Recorder) Start(port, label string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		return "", errors.New("already recording " + r.name)
	}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return "", err
	}
	name := time.Now().Format("20060102-150405")
	if l := sanitize(label); l != "" {
		name += "-" + l
	}
	name += ".log"
	f, err := os.Create(filepath.Join(r.dir, name))
	if err != nil {
		return "", err
	}
	r.file, r.w, r.name, r.port, r.frames, r.started = f, bufio.NewWriterSize(f, 64<<10), name, port, 0, time.Now()
	return name, nil
}

func (r *Recorder) Stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := errors.Join(r.w.Flush(), r.file.Close())
	r.file, r.w = nil, nil
	return err
}

func (r *Recorder) write(p *can.Port, f can.Frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil || (r.port != "" && r.port != p.Name()) {
		return
	}
	iface := strings.TrimPrefix(p.Status().Interface, "virtual:")
	ts := f.Time.UnixMicro()
	fmt.Fprintf(r.w, "(%d.%06d) %s %s\n", ts/1e6, ts%1e6, iface, f)
	r.frames++
}

// Capture is a saved capture file.
type Capture struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	Time time.Time `json:"time"`
}

// List returns saved captures, newest first.
func (r *Recorder) List() []Capture {
	entries, _ := os.ReadDir(r.dir)
	var out []Capture
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		if info, err := e.Info(); err == nil {
			out = append(out, Capture{Name: e.Name(), Size: info.Size(), Time: info.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out
}

// Path returns the file path of a capture, refusing anything that isn't a
// plain file name inside the capture directory.
func (r *Recorder) Path(name string) (string, error) {
	if name != filepath.Base(name) || !strings.HasSuffix(name, ".log") || strings.HasPrefix(name, ".") {
		return "", errors.New("bad capture name")
	}
	return filepath.Join(r.dir, name), nil
}

func sanitize(s string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case c == ' ' || c == '-' || c == '_':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
