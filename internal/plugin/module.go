package plugin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
	pb "github.com/loom-racing/loom/sdk/pluginpb"
)

// remote is a module instance served by a plugin process.
type remote struct {
	path, typ, options string
}

// newModule re-encodes the module's options as TOML and lets the plugin
// validate them (in a short-lived process), so config checks catch plugin
// option errors before anything runs.
func newModule(path, typ string, decode module.DecodeFunc, log *slog.Logger) (module.Module, error) {
	opts := map[string]any{}
	if err := decode(&opts); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(opts); err != nil {
		return nil, err
	}
	m := &remote{path: path, typ: typ, options: buf.String()}
	err := withClient(context.Background(), path, log, func(cl pb.PluginClient) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := cl.Check(ctx, &pb.CheckRequest{Type: typ, OptionsToml: m.options})
		if err != nil {
			return err
		}
		if res.Error != "" {
			return errors.New(res.Error)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (m *remote) Run(ctx context.Context, env module.Env) error {
	client, cl, err := start(m.path, env.Log)
	if err != nil {
		return err
	}
	s := &session{env: env, subs: map[uint32]chan struct{}{}}
	defer s.removeSocket() // after Kill
	defer client.Kill()
	defer s.closeAll()

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := cl.Run(sctx)
	if err != nil {
		return err
	}
	s.stream = stream
	if err := s.send(&pb.HostMessage{Msg: &pb.HostMessage_Start{Start: &pb.Start{
		Type: m.typ, Name: env.Name, OptionsToml: m.options, Pages: env.ServePage != nil,
	}}}); err != nil {
		return err
	}

	for {
		msg, err := stream.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return errors.New("module stopped unexpectedly")
			}
			if st, ok := status.FromError(err); ok && st.Code() != codes.Unavailable {
				return errors.New(st.Message())
			}
			if client.Exited() {
				return errors.New("plugin process exited (see plugin stderr above)")
			}
			return err
		}
		s.handle(ctx, msg)
	}
}

// session proxies one Run stream to the bus and CAN ports.
type session struct {
	env    module.Env
	stream pb.Plugin_RunClient

	sendMu sync.Mutex
	mu     sync.Mutex
	subs   map[uint32]chan struct{} // subscription id -> stop
	wg     sync.WaitGroup
	socket string // page socket, only used by the receive loop
}

func (s *session) send(m *pb.HostMessage) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(m)
}

func (s *session) reply(id uint32, err error) {
	r := &pb.Reply{Request: id}
	if err != nil {
		r.Error = err.Error()
	}
	s.send(&pb.HostMessage{Msg: &pb.HostMessage_Reply{Reply: r}})
}

func (s *session) addSub(id uint32) chan struct{} {
	stop := make(chan struct{})
	s.mu.Lock()
	s.subs[id] = stop
	s.mu.Unlock()
	return stop
}

func (s *session) unsubscribe(id uint32) {
	s.mu.Lock()
	if stop, ok := s.subs[id]; ok {
		close(stop)
		delete(s.subs, id)
	}
	s.mu.Unlock()
}

func (s *session) closeAll() {
	s.mu.Lock()
	for id, stop := range s.subs {
		close(stop)
		delete(s.subs, id)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *session) handle(ctx context.Context, msg *pb.ModuleMessage) {
	switch x := msg.Msg.(type) {
	case *pb.ModuleMessage_Publish:
		us := make([]bus.Update, len(x.Publish.Signals))
		for i, sig := range x.Publish.Signals {
			us[i] = bus.Update{Name: sig.Name, Value: sig.Value, Time: time.Unix(0, sig.TimeUnixNano)}
		}
		s.env.Bus.Publish(us...)

	case *pb.ModuleMessage_Subscribe:
		s.subscribeSignals(x.Subscribe)

	case *pb.ModuleMessage_CanSubscribe:
		s.subscribeFrames(x.CanSubscribe)

	case *pb.ModuleMessage_CanSend:
		port, err := s.env.CAN.Port(x.CanSend.Port)
		if err == nil {
			for _, f := range x.CanSend.Frames {
				if err = port.Send(frameFromPB(f)); err != nil {
					break
				}
			}
		}
		s.reply(x.CanSend.Request, err)

	case *pb.ModuleMessage_Unsubscribe:
		s.unsubscribe(x.Unsubscribe.Sub)

	case *pb.ModuleMessage_ServePage:
		s.reply(x.ServePage.Request, s.servePage(x.ServePage))

	case *pb.ModuleMessage_Log:
		attrs := make([]any, 0, len(x.Log.Attrs))
		for _, a := range x.Log.Attrs {
			attrs = append(attrs, a)
		}
		if len(attrs)%2 == 1 {
			attrs = attrs[:len(attrs)-1]
		}
		s.env.Log.Log(ctx, slog.Level(x.Log.Level), x.Log.Msg, attrs...)
	}
}

func (s *session) servePage(p *pb.ServePage) error {
	switch {
	case s.env.ServePage == nil:
		return errors.New("pages are not available")
	case s.socket != "":
		return errors.New("the module already has a page")
	case p.Title == "" || !filepath.IsAbs(p.Socket):
		return errors.New("a page needs a title and an absolute socket path")
	}
	s.socket = p.Socket
	s.env.ServePage(p.Title, p.Socket)
	return nil
}

// removeSocket cleans up after a plugin that was killed or crashed. It only
// removes the socket and its directory if that is then empty.
func (s *session) removeSocket() {
	if s.socket == "" {
		return
	}
	if fi, err := os.Lstat(s.socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
		os.Remove(s.socket)
		os.Remove(filepath.Dir(s.socket))
	}
}

func (s *session) subscribeSignals(req *pb.Subscribe) {
	sub := s.env.Bus.Subscribe(256, req.Patterns...)
	stop := s.addSub(req.Request)
	// Current values first, then changes (duplicates are harmless).
	if snap := s.env.Bus.Snapshot(req.Patterns...); len(snap) > 0 {
		s.send(signalsMsg(req.Request, snap))
	}
	s.reply(req.Request, nil)
	s.wg.Go(func() {
		defer sub.Close()
		for {
			select {
			case <-stop:
				return
			case batch := <-sub.C:
				if s.send(signalsMsg(req.Request, batch)) != nil {
					return
				}
			}
		}
	})
}

func signalsMsg(id uint32, us []bus.Update) *pb.HostMessage {
	out := make([]*pb.Signal, len(us))
	for i, u := range us {
		out[i] = &pb.Signal{Name: u.Name, Value: u.Value, TimeUnixNano: u.Time.UnixNano()}
	}
	return &pb.HostMessage{Msg: &pb.HostMessage_Signals{Signals: &pb.Signals{Sub: id, Signals: out}}}
}

func (s *session) subscribeFrames(req *pb.CANSubscribe) {
	port, err := s.env.CAN.Port(req.Port)
	if err != nil {
		s.reply(req.Request, err)
		return
	}
	filters := req.Filters
	sub := port.Subscribe(1024, func(f can.Frame) bool {
		if f.Dir == can.TX && !req.IncludeTx {
			return false
		}
		if len(filters) == 0 {
			return true
		}
		for _, flt := range filters {
			if flt.Extended == f.Extended && f.ID&flt.Mask == flt.Id&flt.Mask {
				return true
			}
		}
		return false
	})
	stop := s.addSub(req.Request)
	s.reply(req.Request, nil)
	s.wg.Go(func() {
		defer sub.Close()
		batch := make([]*pb.Frame, 0, 64)
		for {
			select {
			case <-stop:
				return
			case f := <-sub.C:
				batch = append(batch[:0], frameToPB(f))
			drain: // send whatever else is already queued in one message
				for len(batch) < cap(batch) {
					select {
					case f := <-sub.C:
						batch = append(batch, frameToPB(f))
					default:
						break drain
					}
				}
				msg := &pb.HostMessage{Msg: &pb.HostMessage_Frames{Frames: &pb.Frames{Sub: req.Request, Frames: batch}}}
				if s.send(msg) != nil {
					return
				}
				batch = make([]*pb.Frame, 0, 64) // the sent slice belongs to gRPC now
			}
		}
	})
}

func frameToPB(f can.Frame) *pb.Frame {
	return &pb.Frame{
		Id: f.ID, Extended: f.Extended, Rtr: f.RTR, Data: append([]byte(nil), f.Data[:f.Len]...),
		TimeUnixNano: f.Time.UnixNano(), Tx: f.Dir == can.TX,
	}
}

func frameFromPB(f *pb.Frame) can.Frame {
	fr := can.Frame{ID: f.Id, Extended: f.Extended, RTR: f.Rtr, Len: uint8(min(len(f.Data), 8))}
	copy(fr.Data[:], f.Data)
	if len(f.Data) > 8 {
		fr.Len = 9 // rejected by Validate in Port.Send
	}
	return fr
}
