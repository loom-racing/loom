// Package daemon wires loom together: it builds the runtime (CAN ports,
// workbench, modules) from config and supervises it, reloads it when the
// config changes, tracks game sessions announced over IPC and serves the
// web UI.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/calib"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/config"
	"github.com/loom-racing/loom/internal/ipc"
	"github.com/loom-racing/loom/internal/launcher"
	"github.com/loom-racing/loom/internal/plugin"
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

	// The module's own page (see sdk.Page). The title stays while the
	// module restarts; the socket is only set while the page is served.
	PageTitle  string
	PageSocket string
}

// Session is the currently running game, if any.
type Session struct {
	Game    launcher.Game
	PID     int
	Started time.Time
}

// Daemon holds the long-lived parts of loom. Everything built from the
// config file lives in the runtime and is replaced on reload.
type Daemon struct {
	Bus      *bus.Bus
	Calib    *calib.Store
	Profiles *route.Profiles
	Router   *route.Router
	Log      *slog.Logger
	Socket   string
	// PluginDirs are searched for plugin executables (see plugin.Dirs).
	PluginDirs []string

	catalog *plugin.Catalog

	ready    chan struct{}
	runCtx   context.Context
	reloadMu sync.Mutex

	mu      sync.Mutex
	initial *config.Config
	rt      *runtime
	session *Session
}

func New(cfg *config.Config, log *slog.Logger) (*Daemon, error) {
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
		Bus: b, Calib: store, Profiles: profiles, Log: log, Socket: ipc.SocketPath(),
		Router:     route.NewRouter(b, profiles, log),
		PluginDirs: plugin.Dirs(), catalog: plugin.NewCatalog(log),
		initial: cfg,
		ready:   make(chan struct{}),
	}, nil
}

// Ready is closed once the daemon accepts sessions and UI connections.
func (d *Daemon) Ready() <-chan struct{} { return d.ready }

func (d *Daemon) current() *runtime {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rt
}

// Config returns the active configuration.
func (d *Daemon) Config() *config.Config {
	if rt := d.current(); rt != nil {
		return rt.cfg
	}
	return d.initial
}

// CAN returns the active CAN ports.
func (d *Daemon) CAN() *can.Hub {
	if rt := d.current(); rt != nil {
		return rt.can
	}
	return can.NewHub()
}

// Workbench returns the active CAN workbench and a channel closed when it
// is replaced by a reload (streams bound to it should end then).
func (d *Daemon) Workbench() (*workbench.Workbench, <-chan struct{}) {
	if rt := d.current(); rt != nil {
		return rt.wb, rt.done
	}
	return workbench.New(can.NewHub(), d.Log, ""), nil
}

// Plugins describes the plugins found for the active config.
func (d *Daemon) Plugins() []plugin.Info {
	if rt := d.current(); rt != nil {
		return rt.plugins
	}
	return nil
}

// Modules returns a copy of the module states.
func (d *Daemon) Modules() []ModuleState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rt == nil {
		return nil
	}
	out := make([]ModuleState, len(d.rt.modules))
	for i, m := range d.rt.modules {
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

	httpLn, err := net.Listen("tcp", d.initial.Web.Listen)
	if err != nil {
		return fmt.Errorf("web UI: %w", err)
	}
	defer httpLn.Close()
	srv := &http.Server{Handler: handler(d), ReadHeaderTimeout: 5 * time.Second}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.runCtx = ctx

	rt, err := d.startRuntime(ctx, d.initial)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.rt = rt
	d.mu.Unlock()

	var wg sync.WaitGroup
	wg.Go(func() { d.Router.Run(ctx) })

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
	d.reloadMu.Lock() // let a reload in progress finish
	d.current().stop()
	d.reloadMu.Unlock()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

// ConfigText returns the config file's content and path; for the built-in
// config it returns the defaults and the path a save would create.
func (d *Daemon) ConfigText() (text, path string, err error) {
	cfg := d.Config()
	if cfg.Path == "" {
		p, err := config.DefaultPath()
		return config.DefaultTOML(), p, err
	}
	data, err := os.ReadFile(cfg.Path)
	return string(data), cfg.Path, err
}

// ConfigManaged reports whether the config file is a symlink into the Nix
// store (written by the Home Manager module); the UI then only shows it.
func (d *Daemon) ConfigManaged() bool {
	path := d.Config().Path
	if path == "" {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := filepath.EvalSymlinks(path)
	return err == nil && strings.HasPrefix(target, "/nix/store/")
}

// ValidateConfig parses text and dry-runs every module constructor.
func (d *Daemon) ValidateConfig(text string) (*config.Config, []string, error) {
	_, path, err := d.ConfigText()
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Parse(text, path)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := d.buildModules(cfg); err != nil {
		return nil, nil, err
	}
	var warnings []string
	if cfg.Web.Listen != d.initial.Web.Listen {
		warnings = append(warnings, "web.listen changes take effect after restarting loom")
	}
	return cfg, warnings, nil
}

// ApplyConfig validates text, saves it (keeping a .bak of the previous
// file) and swaps the runtime: CAN ports, workbench and modules restart with
// the new config. Senders running in the workbench are stopped.
func (d *Daemon) ApplyConfig(text string) ([]string, error) {
	if d.ConfigManaged() {
		return nil, errors.New("config is managed by Nix (services.loom.settings); change it there")
	}
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	if d.runCtx == nil || d.runCtx.Err() != nil {
		return nil, errors.New("daemon is not running")
	}
	cfg, warnings, err := d.ValidateConfig(text)
	if err != nil {
		return nil, err
	}
	if err := writeConfig(cfg.Path, text); err != nil {
		return nil, err
	}

	old := d.current()
	old.stop()
	rt, err := d.startRuntime(d.runCtx, cfg)
	if err != nil {
		// Validated above, so this is unexpected: keep running the old config.
		d.Log.Error("reload failed, restoring previous config", "err", err)
		rt, _ = d.startRuntime(d.runCtx, old.cfg)
	}
	d.mu.Lock()
	d.rt = rt
	d.mu.Unlock()
	d.Log.Info("config reloaded", "path", cfg.Path, "modules", len(cfg.Modules), "can", len(cfg.CAN))
	return warnings, err
}

func writeConfig(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".bak", old, 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path+".tmp", []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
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
