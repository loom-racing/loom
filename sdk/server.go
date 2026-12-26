package sdk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/loom-racing/loom/sdk/pluginpb"
)

type server struct {
	pb.UnimplementedPluginServer
	p *Plugin
}

func (s *server) Describe(context.Context, *pb.DescribeRequest) (*pb.Description, error) {
	d := &pb.Description{Name: s.p.Name, Version: s.p.Version}
	for _, m := range s.p.Modules {
		d.Types = append(d.Types, &pb.ModuleType{Name: m.Name, Description: m.Description})
	}
	return d, nil
}

func (s *server) Check(_ context.Context, req *pb.CheckRequest) (*pb.CheckResponse, error) {
	if _, err := s.p.build(req.Type, req.OptionsToml); err != nil {
		return &pb.CheckResponse{Error: err.Error()}, nil
	}
	return &pb.CheckResponse{}, nil
}

func (s *server) Run(stream pb.Plugin_RunServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "first message must be Start")
	}
	m, err := s.p.build(start.Type, start.OptionsToml)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	h := newStreamHost(start.Name, start.Pages, stream)
	go func() {
		h.recvLoop()
		cancel() // the host closed the stream: stop the module
	}()

	err = runModule(ctx, m, h)
	h.shutdown()
	if err != nil {
		return status.Error(codes.Aborted, err.Error())
	}
	if ctx.Err() == nil {
		return status.Error(codes.Aborted, "module stopped unexpectedly")
	}
	return nil
}

func runModule(ctx context.Context, m Module, h Host) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return m.Run(ctx, h)
}

// streamHost implements Host over one Run stream.
type streamHost struct {
	name   string
	pages  bool // loom supports ServePage
	stream pb.Plugin_RunServer
	log    *slog.Logger

	sendMu sync.Mutex

	mu      sync.Mutex
	closed  bool
	nextID  uint32
	pending map[uint32]chan string
	sigSubs map[uint32]chan []Signal
	frmSubs map[uint32]chan []Frame
	page    *pageServer
}

func newStreamHost(name string, pages bool, stream pb.Plugin_RunServer) *streamHost {
	h := &streamHost{
		name: name, pages: pages, stream: stream,
		pending: map[uint32]chan string{},
		sigSubs: map[uint32]chan []Signal{},
		frmSubs: map[uint32]chan []Frame{},
	}
	h.log = slog.New(&logHandler{h: h})
	return h
}

var errStopped = errors.New("module is stopping")

func (h *streamHost) send(m *pb.ModuleMessage) error {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	return h.stream.Send(m)
}

// request sends a message carrying a request id and waits for the reply.
func (h *streamHost) request(build func(id uint32) *pb.ModuleMessage, register func(id uint32)) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errStopped
	}
	h.nextID++
	id := h.nextID
	reply := make(chan string, 1)
	h.pending[id] = reply
	if register != nil {
		register(id)
	}
	h.mu.Unlock()

	if err := h.send(build(id)); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return err
	}
	msg, ok := <-reply
	if !ok {
		return errStopped
	}
	if msg != "" {
		return errors.New(msg)
	}
	return nil
}

func (h *streamHost) recvLoop() {
	for {
		m, err := h.stream.Recv()
		if err != nil {
			return
		}
		h.mu.Lock()
		switch x := m.Msg.(type) {
		case *pb.HostMessage_Reply:
			if c, ok := h.pending[x.Reply.Request]; ok {
				c <- x.Reply.Error
				delete(h.pending, x.Reply.Request)
			}
		case *pb.HostMessage_Signals:
			if c, ok := h.sigSubs[x.Signals.Sub]; ok {
				batch := make([]Signal, len(x.Signals.Signals))
				for i, s := range x.Signals.Signals {
					batch[i] = Signal{Name: s.Name, Value: s.Value, Time: time.Unix(0, s.TimeUnixNano)}
				}
				select {
				case c <- batch:
				default: // subscriber behind: drop
				}
			}
		case *pb.HostMessage_Frames:
			if c, ok := h.frmSubs[x.Frames.Sub]; ok {
				batch := make([]Frame, len(x.Frames.Frames))
				for i, f := range x.Frames.Frames {
					batch[i] = frameFromPB(f)
				}
				select {
				case c <- batch:
				default:
				}
			}
		}
		h.mu.Unlock()
	}
}

// shutdown fails pending requests, closes subscriptions and stops the page.
func (h *streamHost) shutdown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for id, c := range h.pending {
		close(c)
		delete(h.pending, id)
	}
	for id, c := range h.sigSubs {
		close(c)
		delete(h.sigSubs, id)
	}
	for id, c := range h.frmSubs {
		close(c)
		delete(h.frmSubs, id)
	}
	if h.page != nil {
		h.page.close()
		h.page = nil
	}
}

func (h *streamHost) Name() string      { return h.name }
func (h *streamHost) Log() *slog.Logger { return h.log }

func (h *streamHost) Set(name string, v float64) error {
	return h.Publish(Signal{Name: name, Value: v})
}

func (h *streamHost) Publish(signals ...Signal) error {
	if len(signals) == 0 {
		return nil
	}
	now := time.Now()
	out := make([]*pb.Signal, len(signals))
	for i, s := range signals {
		t := s.Time
		if t.IsZero() {
			t = now
		}
		out[i] = &pb.Signal{Name: s.Name, Value: s.Value, TimeUnixNano: t.UnixNano()}
	}
	return h.send(&pb.ModuleMessage{Msg: &pb.ModuleMessage_Publish{Publish: &pb.Publish{Signals: out}}})
}

func (h *streamHost) Subscribe(patterns ...string) (*Subscription, error) {
	c := make(chan []Signal, 64)
	var id uint32
	err := h.request(func(rid uint32) *pb.ModuleMessage {
		return &pb.ModuleMessage{Msg: &pb.ModuleMessage_Subscribe{Subscribe: &pb.Subscribe{Request: rid, Patterns: patterns}}}
	}, func(rid uint32) { id = rid; h.sigSubs[rid] = c })
	if err != nil {
		h.unsubscribe(id, false)
		return nil, err
	}
	return NewSubscription(c, func() { h.unsubscribe(id, false) }), nil
}

func (h *streamHost) unsubscribe(id uint32, frames bool) {
	h.mu.Lock()
	var found bool
	if frames {
		var c chan []Frame
		if c, found = h.frmSubs[id]; found {
			close(c)
			delete(h.frmSubs, id)
		}
	} else {
		var c chan []Signal
		if c, found = h.sigSubs[id]; found {
			close(c)
			delete(h.sigSubs, id)
		}
	}
	closed := h.closed
	h.mu.Unlock()
	if found && !closed {
		h.send(&pb.ModuleMessage{Msg: &pb.ModuleMessage_Unsubscribe{Unsubscribe: &pb.Unsubscribe{Sub: id}}})
	}
}

func (h *streamHost) CAN(port string) CANPort { return &streamPort{h: h, port: port} }

type streamPort struct {
	h    *streamHost
	port string
}

func (p *streamPort) Send(frames ...Frame) error {
	out := make([]*pb.Frame, len(frames))
	for i, f := range frames {
		if len(f.Data) > 8 {
			return fmt.Errorf("frame %X: %d data bytes, max 8", f.ID, len(f.Data))
		}
		out[i] = frameToPB(f)
	}
	return p.h.request(func(id uint32) *pb.ModuleMessage {
		return &pb.ModuleMessage{Msg: &pb.ModuleMessage_CanSend{CanSend: &pb.CANSend{Request: id, Port: p.port, Frames: out}}}
	}, nil)
}

func (p *streamPort) Subscribe(opts FrameOptions) (*FrameSubscription, error) {
	c := make(chan []Frame, 256)
	filters := make([]*pb.CANFilter, len(opts.Filters))
	for i, f := range opts.Filters {
		filters[i] = &pb.CANFilter{Id: f.ID, Mask: f.Mask, Extended: f.Extended}
	}
	var id uint32
	err := p.h.request(func(rid uint32) *pb.ModuleMessage {
		return &pb.ModuleMessage{Msg: &pb.ModuleMessage_CanSubscribe{CanSubscribe: &pb.CANSubscribe{
			Request: rid, Port: p.port, Filters: filters, IncludeTx: opts.IncludeTX,
		}}}
	}, func(rid uint32) { id = rid; p.h.frmSubs[rid] = c })
	if err != nil {
		p.h.unsubscribe(id, true)
		return nil, err
	}
	return NewFrameSubscription(c, func() { p.h.unsubscribe(id, true) }), nil
}

func frameToPB(f Frame) *pb.Frame {
	var t int64
	if !f.Time.IsZero() {
		t = f.Time.UnixNano()
	}
	return &pb.Frame{Id: f.ID, Extended: f.Extended, Rtr: f.RTR, Data: f.Data, TimeUnixNano: t, Tx: f.TX}
}

func frameFromPB(f *pb.Frame) Frame {
	return Frame{ID: f.Id, Extended: f.Extended, RTR: f.Rtr, Data: f.Data, Time: time.Unix(0, f.TimeUnixNano), TX: f.Tx}
}

// logHandler forwards slog records to loom's log over the stream.
type logHandler struct {
	h      *streamHost
	attrs  []string
	prefix string
}

func (l *logHandler) Enabled(context.Context, slog.Level) bool { return true }

func (l *logHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := append([]string(nil), l.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		attrs = appendAttr(attrs, l.prefix, a)
		return true
	})
	return l.h.send(&pb.ModuleMessage{Msg: &pb.ModuleMessage_Log{Log: &pb.Log{
		Level: int32(r.Level), Msg: r.Message, Attrs: attrs,
	}}})
}

func (l *logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	n := *l
	n.attrs = append([]string(nil), l.attrs...)
	for _, a := range as {
		n.attrs = appendAttr(n.attrs, l.prefix, a)
	}
	return &n
}

func (l *logHandler) WithGroup(name string) slog.Handler {
	n := *l
	n.prefix = l.prefix + name + "."
	return &n
}

func appendAttr(out []string, prefix string, a slog.Attr) []string {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		for _, g := range v.Group() {
			out = appendAttr(out, prefix+a.Key+".", g)
		}
		return out
	}
	return append(out, prefix+a.Key, v.String())
}
