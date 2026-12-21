// Package daemon wires loom together: it instantiates modules from config,
// supervises them (restarting failed ones with backoff), tracks game
// sessions announced over IPC and serves the web UI.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/calib"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/config"
	"github.com/loom-racing/loom/internal/ipc"
	"github.com/loom-racing/loom/internal/launcher"
	"github.com/loom-racing/loom/internal/module"
	"github.com/loom-racing/loom/internal/route"
	"github.com/loom-racing/loom/internal/workbench"
)

// ModuleState is a snapshot of one module instance for the UI.
type ModuleState struct {
	Name     string
	Type     string
	Enabled  bool
	Running  bool
	LastErr  string
	Restarts int
}

// Session is the currently running game, if any.
type Session struct {
	Game    launcher.Game
	PID     int
	Started time.Time
}

type Daemon struct {
	Cfg       *config.Config
	Bus       *bus.Bus
	CAN       *can.Hub
	Workbench *workbench.Workbench
	Calib     *calib.Store
	Profiles  *route.Profiles
	Router    *route.Router
	Log       *slog.Logger
	Socket    string

	ready chan struct{}

	mu      sync.Mutex
	modules []*ModuleState
	session *Session
}

func New(cfg *config.Config, log *slog.Logger) (*Daemon, error) {
	hub := can.NewHub()
	for _, p := range cfg.CAN {
		hub.Add(can.NewPort(p.Name, p.Interface, log))
	}
	// Calibrations and route profiles live next to the config file they
	// belong to (UI-managed files, separate from the hand-written config).
	dir := filepath.Dir(calib.DefaultPath())
	if cfg.Path != "" {
		dir = filepath.Dir(cfg.Path)
	}
	store, err := calib.Open(filepath.Join(dir, "calibration.toml"))
	if err != nil {
		return nil, err
	}
	profiles, err := route.OpenProfiles(filepath.Join(dir, "profiles"))
	if err != nil {
		return nil, err
	}
	b := bus.New()
	return &Daemon{
		Cfg: cfg, Bus: b, CAN: hub, Calib: store, Log: log, Socket: ipc.SocketPath(),
		Workbench: workbench.New(hub, log, workbench.DefaultCaptureDir()),
		Profiles:  profiles,
		Router:    route.NewRouter(b, profiles, log),
		ready:     make(chan struct{}),
	}, nil
}

// Ready is closed once the daemon accepts sessions and UI connections.
func (d *Daemon) Ready() <-chan struct{} { return d.ready }

// Modules returns a copy of the module states.
func (d *Daemon) Modules() []ModuleState {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ModuleState, len(d.modules))
	for i, m := range d.modules {
		out[i] = *m
	}
	return out
}

// Session returns the running game session, or nil.
func (d *Daemon) Session() *Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return nil
	}
	s := *d.session
	return &s
}

// Run starts everything and blocks until ctx is cancelled or a fatal error
// occurs (socket or HTTP listener can't be opened). handler is the web UI.
func (d *Daemon) Run(ctx context.Context, handler func(*Daemon) http.Handler) error {
	ln, err := ipc.Listen(d.Socket)
	if err != nil {
		return err
	}
	defer ln.Close()

	httpLn, err := net.Listen("tcp", d.Cfg.Web.Listen)
	if err != nil {
		return fmt.Errorf("web UI: %w", err)
	}
	defer httpLn.Close()
	srv := &http.Server{Handler: handler(d), ReadHeaderTimeout: 5 * time.Second}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() { d.CAN.Run(ctx) })
	wg.Go(func() { d.Workbench.Run(ctx) })
	wg.Go(func() { d.Router.Run(ctx) })
	if err := d.startModules(ctx, &wg); err != nil {
		cancel()
		wg.Wait()
		return err
	}

	errc := make(chan error, 2)
	go func() { errc <- ipc.Serve(ln, d.handleSession) }()
	go func() { errc <- srv.Serve(httpLn) }()
	close(d.ready)
	d.Log.Info("loom daemon running", "ui", "http://"+httpLn.Addr().String(), "socket", d.Socket)

	select {
	case <-ctx.Done():
		err = nil
	case err = <-errc:
	}
	cancel()
	shutCtx, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	srv.Shutdown(shutCtx)
	ln.Close()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

func (d *Daemon) startModules(ctx context.Context, wg *sync.WaitGroup) error {
	for _, mc := range d.Cfg.Modules {
		st := &ModuleState{Name: mc.Name, Type: mc.Type, Enabled: mc.IsEnabled()}
		d.modules = append(d.modules, st)
		if !st.Enabled {
			continue
		}
		typ, err := module.Lookup(mc.Type)
		if err != nil {
			return fmt.Errorf("module %q: %w", mc.Name, err)
		}
		mc := mc
		m, err := typ.New(func(v any) error { return d.Cfg.DecodeOptions(mc, v) })
		if err != nil {
			return fmt.Errorf("module %q: %w", mc.Name, err)
		}
		env := module.Env{Name: mc.Name, Bus: d.Bus, CAN: d.CAN, Calib: d.Calib, Log: d.Log.With("module", mc.Name)}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.supervise(ctx, m, env, st)
		}()
	}
	return nil
}

// supervise runs a module, restarting it with exponential backoff (max 30 s)
// when it fails. A panic is treated as a failure so one bad module can't
// take the daemon down.
func (d *Daemon) supervise(ctx context.Context, m module.Module, env module.Env, st *ModuleState) {
	backoff := 500 * time.Millisecond
	for {
		d.setModule(st, func() { st.Running = true })
		start := time.Now()
		err := runSafely(ctx, m, env)
		d.setModule(st, func() {
			st.Running = false
			if err != nil {
				st.LastErr = err.Error()
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("module stopped unexpectedly")
		}
		if time.Since(start) > time.Minute {
			backoff = 500 * time.Millisecond
		}
		env.Log.Error("module failed, restarting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
		d.setModule(st, func() { st.Restarts++ })
	}
}

func runSafely(ctx context.Context, m module.Module, env module.Env) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return m.Run(ctx, env)
}

func (d *Daemon) setModule(st *ModuleState, f func()) {
	d.mu.Lock()
	f()
	d.mu.Unlock()
}

func (d *Daemon) handleSession(m ipc.Message) (func(), error) {
	game := launcher.Unknown
	for _, g := range launcher.Known {
		if g.ID == m.GameID {
			game = g
		}
	}
	d.mu.Lock()
	if d.session != nil {
		d.mu.Unlock()
		return nil, fmt.Errorf("a %s session is already running", d.session.Game.Name)
	}
	d.session = &Session{Game: game, PID: m.PID, Started: time.Now()}
	d.mu.Unlock()

	d.Log.Info("game session started", "game", game.ID, "pid", m.PID)
	d.Bus.Set("session.active", 1)
	d.Router.SetGame(game.ID)
	return func() {
		d.mu.Lock()
		d.session = nil
		d.mu.Unlock()
		d.Bus.Set("session.active", 0)
		d.Router.SetGame("")
		d.Log.Info("game session ended", "game", game.ID)
	}, nil
}
