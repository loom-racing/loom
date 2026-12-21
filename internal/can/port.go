package can

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Conn is an open connection to a CAN interface.
type Conn interface {
	// Read blocks for the next frame. Frames loom sent come back with Dir TX
	// once they are on the bus.
	Read() (Frame, error)
	Write(Frame) error
	Close() error
}

// Open opens an interface: "virtual:<name>" is an in-process bus, anything
// else is a SocketCAN interface (can0, vcan0, slcan0...).
func Open(iface string) (Conn, error) {
	if name, ok := strings.CutPrefix(iface, "virtual:"); ok {
		return openVirtual(name), nil
	}
	return openSocketCAN(iface)
}

// ErrDown is returned by Send while the interface is unavailable.
var ErrDown = errors.New("CAN interface is down")

// Status is a snapshot of a port's health.
type Status struct {
	Name      string
	Interface string
	Up        bool
	LastErr   string
	RX, TX    uint64 // frames seen on the bus (TX = our own echoed frames)
	TXErrors  uint64 // writes that failed (down, buffer full, bus-off...)
	UpSince   time.Time
}

// Port is a named, shared CAN interface. It reopens the interface whenever
// it disappears (adapter unplugged, link down), fans received frames out to
// subscribers and serialises writes.
type Port struct {
	name, iface string
	log         *slog.Logger
	open        func(string) (Conn, error)

	mu     sync.Mutex
	conn   Conn
	status Status
	subs   map[*FrameSub]struct{}
}

func NewPort(name, iface string, log *slog.Logger) *Port {
	return &Port{
		name: name, iface: iface, log: log.With("can", name, "iface", iface), open: Open,
		status: Status{Name: name, Interface: iface},
		subs:   map[*FrameSub]struct{}{},
	}
}

func (p *Port) Name() string { return p.name }

// Status returns a snapshot.
func (p *Port) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// Run keeps the interface open until ctx is cancelled.
func (p *Port) Run(ctx context.Context) {
	loggedDown := false
	for ctx.Err() == nil {
		conn, err := p.open(p.iface)
		if err != nil {
			p.setDown(err)
			if !loggedDown {
				p.log.Warn("CAN interface unavailable, retrying every second", "err", err)
				loggedDown = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		loggedDown = false
		p.mu.Lock()
		p.conn = conn
		p.status.Up, p.status.LastErr, p.status.UpSince = true, "", time.Now()
		p.mu.Unlock()
		p.log.Info("CAN interface up")

		stop := context.AfterFunc(ctx, func() { conn.Close() })
		err = p.readLoop(conn)
		stop()
		conn.Close()
		p.setDown(err)
		if ctx.Err() == nil {
			p.log.Warn("CAN interface lost", "err", err)
		}
	}
}

func (p *Port) setDown(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conn = nil
	p.status.Up = false
	if err != nil {
		p.status.LastErr = err.Error()
	}
}

func (p *Port) readLoop(conn Conn) error {
	for {
		f, err := conn.Read()
		if err != nil {
			return err
		}
		p.mu.Lock()
		if f.Dir == TX {
			p.status.TX++
		} else {
			p.status.RX++
		}
		subs := make([]*FrameSub, 0, len(p.subs))
		for s := range p.subs {
			subs = append(subs, s)
		}
		p.mu.Unlock()
		for _, s := range subs {
			s.deliver(f)
		}
	}
}

// Send writes a frame. It never blocks for long: if the interface is down
// or its queue is full the frame is dropped and an error returned.
func (p *Port) Send(f Frame) error {
	if err := f.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	var err error
	if conn == nil {
		err = ErrDown
	} else {
		err = conn.Write(f)
	}
	if err != nil {
		p.mu.Lock()
		p.status.TXErrors++
		p.mu.Unlock()
		return fmt.Errorf("can %s: %w", p.name, err)
	}
	return nil
}

// FrameSub receives frames on C. Slow subscribers lose frames (counted in
// Dropped) instead of stalling the bus.
type FrameSub struct {
	C      chan Frame
	filter func(Frame) bool
	port   *Port

	mu      sync.Mutex
	dropped uint64
}

// Subscribe returns frames for which filter returns true (all if nil).
func (p *Port) Subscribe(buf int, filter func(Frame) bool) *FrameSub {
	s := &FrameSub{C: make(chan Frame, max(buf, 1)), filter: filter, port: p}
	p.mu.Lock()
	p.subs[s] = struct{}{}
	p.mu.Unlock()
	return s
}

func (s *FrameSub) deliver(f Frame) {
	if s.filter != nil && !s.filter(f) {
		return
	}
	select {
	case s.C <- f:
	default:
		s.mu.Lock()
		s.dropped++
		s.mu.Unlock()
	}
}

func (s *FrameSub) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

func (s *FrameSub) Close() {
	s.port.mu.Lock()
	delete(s.port.subs, s)
	s.port.mu.Unlock()
}

// Hub holds all configured ports by name.
type Hub struct {
	ports map[string]*Port
	order []string
}

func NewHub() *Hub { return &Hub{ports: map[string]*Port{}} }

func (h *Hub) Add(p *Port) {
	h.ports[p.name] = p
	h.order = append(h.order, p.name)
}

// Port looks up a port by name.
func (h *Hub) Port(name string) (*Port, error) {
	if h == nil {
		return nil, fmt.Errorf("no CAN port %q configured", name)
	}
	p, ok := h.ports[name]
	if !ok {
		return nil, fmt.Errorf("no CAN port %q configured (add a [[can]] section)", name)
	}
	return p, nil
}

// Ports returns all ports in config order.
func (h *Hub) Ports() []*Port {
	if h == nil {
		return nil
	}
	out := make([]*Port, len(h.order))
	for i, n := range h.order {
		out[i] = h.ports[n]
	}
	return out
}

// Run runs all ports until ctx is cancelled.
func (h *Hub) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, p := range h.Ports() {
		wg.Go(func() { p.Run(ctx) })
	}
	wg.Wait()
}
