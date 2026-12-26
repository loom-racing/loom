// Package sdktest provides an in-memory sdk.Host for unit-testing plugin
// modules without loom:
//
//	h := sdktest.NewHost("seat")
//	stop := h.Start(t, mod)
//	defer stop()
//	h.Inject(sdk.Signal{Name: "car.speed", Value: 20})
//	h.WaitFor(t, h.Port("rig").Subscribed) // the module subscribes asynchronously
//	h.Port("rig").Receive(sdk.Frame{ID: 0x5C1, Data: []byte{1}})
//	h.WaitFor(t, func() bool { return len(h.Port("rig").Sent()) > 0 })
package sdktest

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/loom-racing/loom/sdk"
)

// Host is an in-memory sdk.Host.
type Host struct {
	name string
	log  *slog.Logger

	mu        sync.Mutex
	values    map[string]sdk.Signal
	published []sdk.Signal
	subs      map[*sigSub]struct{}
	ports     map[string]*Port
	// Missing CAN ports make Send/Subscribe fail when true, like loom does
	// for ports that aren't configured. Default: ports are created on use.
	StrictPorts bool

	page *sdk.Page
}

type sigSub struct {
	patterns []string
	c        chan []sdk.Signal
}

// NewHost returns a host whose log goes to stderr.
func NewHost(name string) *Host {
	return &Host{
		name:   name,
		log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("module", name),
		values: map[string]sdk.Signal{},
		subs:   map[*sigSub]struct{}{},
		ports:  map[string]*Port{},
	}
}

func (h *Host) Name() string      { return h.name }
func (h *Host) Log() *slog.Logger { return h.log }

func (h *Host) Set(name string, v float64) error {
	return h.Publish(sdk.Signal{Name: name, Value: v})
}

// Publish records signals (see Published, Value) and delivers them to
// the module's own subscriptions, as loom's bus would.
func (h *Host) Publish(signals ...sdk.Signal) error {
	h.mu.Lock()
	h.published = append(h.published, signals...)
	h.mu.Unlock()
	h.deliver(signals)
	return nil
}

// Inject sets signals as if another module published them.
func (h *Host) Inject(signals ...sdk.Signal) { h.deliver(signals) }

func (h *Host) deliver(signals []sdk.Signal) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for i := range signals {
		if signals[i].Time.IsZero() {
			signals[i].Time = now
		}
		h.values[signals[i].Name] = signals[i]
	}
	for s := range h.subs {
		var batch []sdk.Signal
		for _, sig := range signals {
			if matches(s.patterns, sig.Name) {
				batch = append(batch, sig)
			}
		}
		if len(batch) > 0 {
			select {
			case s.c <- batch:
			default:
			}
		}
	}
}

func matches(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok || p == "*" {
			return true
		}
	}
	return false
}

func (h *Host) Subscribe(patterns ...string) (*sdk.Subscription, error) {
	s := &sigSub{patterns: patterns, c: make(chan []sdk.Signal, 64)}
	h.mu.Lock()
	var initial []sdk.Signal
	for _, v := range h.values {
		if matches(patterns, v.Name) {
			initial = append(initial, v)
		}
	}
	if len(initial) > 0 {
		s.c <- initial
	}
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return sdk.NewSubscription(s.c, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, s)
			close(s.c)
			h.mu.Unlock()
		})
	}), nil
}

// Published returns every signal the module published, in order.
func (h *Host) Published() []sdk.Signal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]sdk.Signal(nil), h.published...)
}

// Value returns a signal's latest value (published or injected).
func (h *Host) Value(name string) (float64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.values[name]
	return v.Value, ok
}

func (h *Host) CAN(name string) sdk.CANPort {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p, ok := h.ports[name]; ok {
		return p
	}
	if h.StrictPorts {
		return missingPort(name)
	}
	p := newPort()
	h.ports[name] = p
	return p
}

// Port returns (creating) the named port for inspecting and feeding frames.
func (h *Host) Port(name string) *Port {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.ports[name]
	if !ok {
		p = newPort()
		h.ports[name] = p
	}
	return p
}

// ServePage records the module's page (see Page).
func (h *Host) ServePage(p sdk.Page) error {
	if p.Title == "" || p.Handler == nil {
		return errors.New("a page needs a title and a handler")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.page != nil {
		return errors.New("the module already has a page")
	}
	h.page = &p
	return nil
}

// Page returns the handler the module passed to ServePage, or nil. Call it
// with paths as the module sees them ("/" is the page itself).
//
//	h.WaitFor(t, func() bool { return h.Page() != nil })
//	rec := httptest.NewRecorder()
//	h.Page().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
func (h *Host) Page() http.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.page == nil {
		return nil
	}
	return h.page.Handler
}

// Start runs m in the background. The returned stop function cancels it
// and returns its error.
func (h *Host) Start(t testing.TB, m sdk.Module) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, h) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Errorf("module did not stop within 5s of cancellation")
			}
		})
		return err
	}
	t.Cleanup(func() { stop() })
	return stop
}

// WaitFor polls cond for up to 2 s and fails the test if it never holds.
func (h *Host) WaitFor(t testing.TB, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 2s")
		}
		time.Sleep(time.Millisecond)
	}
}

// Port is an in-memory CAN port.
type Port struct {
	mu   sync.Mutex
	sent []sdk.Frame
	subs map[*frameSub]struct{}
	// SendErr, when set, is returned by Send (e.g. simulate an unplugged adapter).
	SendErr error
}

type frameSub struct {
	opts sdk.FrameOptions
	c    chan []sdk.Frame
}

func newPort() *Port { return &Port{subs: map[*frameSub]struct{}{}} }

func (p *Port) Send(frames ...sdk.Frame) error {
	p.mu.Lock()
	if p.SendErr != nil {
		p.mu.Unlock()
		return p.SendErr
	}
	for _, f := range frames {
		if len(f.Data) > 8 {
			p.mu.Unlock()
			return errors.New("more than 8 data bytes")
		}
	}
	p.sent = append(p.sent, frames...)
	p.mu.Unlock()
	echo := make([]sdk.Frame, len(frames))
	for i, f := range frames {
		f.TX, f.Time = true, time.Now()
		echo[i] = f
	}
	p.Receive(echo...)
	return nil
}

// Sent returns every frame the module sent, in order.
func (p *Port) Sent() []sdk.Frame {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sdk.Frame(nil), p.sent...)
}

// Subscribed reports whether the module has subscribed to this port. Wait
// for it before Receive: frames received before that are lost, as on a
// real bus.
//
//	h.WaitFor(t, h.Port("rig").Subscribed)
func (p *Port) Subscribed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs) > 0
}

// Receive delivers frames to the module's subscriptions as if they came
// from the bus.
func (p *Port) Receive(frames ...sdk.Frame) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := range p.subs {
		var batch []sdk.Frame
		for _, f := range frames {
			if f.Time.IsZero() {
				f.Time = time.Now()
			}
			if f.TX && !s.opts.IncludeTX {
				continue
			}
			if len(s.opts.Filters) > 0 {
				ok := false
				for _, flt := range s.opts.Filters {
					ok = ok || flt.Matches(f)
				}
				if !ok {
					continue
				}
			}
			batch = append(batch, f)
		}
		if len(batch) > 0 {
			select {
			case s.c <- batch:
			default:
			}
		}
	}
}

func (p *Port) Subscribe(opts sdk.FrameOptions) (*sdk.FrameSubscription, error) {
	s := &frameSub{opts: opts, c: make(chan []sdk.Frame, 256)}
	p.mu.Lock()
	p.subs[s] = struct{}{}
	p.mu.Unlock()
	var once sync.Once
	return sdk.NewFrameSubscription(s.c, func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.subs, s)
			close(s.c)
			p.mu.Unlock()
		})
	}), nil
}

type missingPort string

func (m missingPort) Send(...sdk.Frame) error {
	return errors.New("no CAN port " + string(m))
}

func (m missingPort) Subscribe(sdk.FrameOptions) (*sdk.FrameSubscription, error) {
	return nil, errors.New("no CAN port " + string(m))
}
