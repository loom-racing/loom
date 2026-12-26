package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/config"
	"github.com/loom-racing/loom/internal/module"
	"github.com/loom-racing/loom/internal/plugin"
	"github.com/loom-racing/loom/internal/workbench"
)

// runtime is everything built from config.toml: CAN ports, the workbench
// and modules. A config reload stops the old runtime and starts a new one;
// the bus, calibrations, routes, web UI and game session stay up.
type runtime struct {
	cfg     *config.Config
	plugins []plugin.Info
	can     *can.Hub
	wb      *workbench.Workbench
	modules []*ModuleState

	cancel context.CancelFunc
	wg     sync.WaitGroup
	done   chan struct{} // closed once stopped
}

type builtModule struct {
	cfg config.Module
	mod module.Module
}

// loadPlugins describes the plugins in the plugin directory and config and
// returns the module types they provide. A configured plugin that can't be
// loaded, or a type clash, is an error; a broken plugin that was only found
// in the directory is just reported.
func (d *Daemon) loadPlugins(cfg *config.Config) ([]plugin.Info, map[string]module.Type, error) {
	var explicit []string
	for _, p := range cfg.Plugins {
		explicit = append(explicit, p.Path)
	}
	infos := d.catalog.Load(plugin.Find(d.PluginDirs, explicit))
	types, errs := plugin.Types(infos, d.Log)
	for _, in := range infos {
		if in.Err != "" && slices.ContainsFunc(explicit, func(p string) bool { return sameFile(p, in.Path) }) {
			errs = append(errs, fmt.Errorf("plugin %s: %s", in.Path, in.Err))
		}
	}
	return infos, types, errors.Join(errs...)
}

func sameFile(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	return err1 == nil && err2 == nil && aa == bb
}

// buildModules constructs every enabled module. Constructors only parse and
// validate options, so this doubles as a dry run for config validation.
// Plugin modules start a short-lived plugin process to check options.
func (d *Daemon) buildModules(cfg *config.Config) ([]builtModule, []plugin.Info, error) {
	var out []builtModule
	infos, ptypes, perr := d.loadPlugins(cfg)
	var errs []error
	if perr != nil {
		errs = append(errs, perr)
	}
	for _, mc := range cfg.Modules {
		if !mc.IsEnabled() {
			out = append(out, builtModule{cfg: mc})
			continue
		}
		typ, err := module.Lookup(mc.Type)
		if pt, ok := ptypes[mc.Type]; ok && err != nil {
			typ, err = pt, nil
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("module %q: %w", mc.Name, err))
			continue
		}
		m, err := typ.New(func(v any) error { return cfg.DecodeOptions(mc, v) })
		if err != nil {
			errs = append(errs, fmt.Errorf("module %q: %w", mc.Name, err))
			continue
		}
		out = append(out, builtModule{cfg: mc, mod: m})
	}
	return out, infos, errors.Join(errs...)
}

func (d *Daemon) startRuntime(parent context.Context, cfg *config.Config) (*runtime, error) {
	mods, infos, err := d.buildModules(cfg)
	if err != nil {
		return nil, err
	}
	hub := can.NewHub()
	for _, p := range cfg.CAN {
		hub.Add(can.NewPort(p.Name, p.Interface, d.Log))
	}
	ctx, cancel := context.WithCancel(parent)
	rt := &runtime{
		cfg: cfg, plugins: infos, can: hub, cancel: cancel, done: make(chan struct{}),
		wb: workbench.New(hub, d.Log, workbench.DefaultCaptureDir()),
	}
	rt.wg.Go(func() { hub.Run(ctx) })
	rt.wg.Go(func() { rt.wb.Run(ctx) })
	for _, bm := range mods {
		st := &ModuleState{Name: bm.cfg.Name, Type: bm.cfg.Type, Enabled: bm.mod != nil}
		rt.modules = append(rt.modules, st)
		if bm.mod == nil {
			continue
		}
		env := module.Env{
			Name: bm.cfg.Name, Bus: d.Bus, CAN: hub, Calib: d.Calib,
			Log: d.Log.With("module", bm.cfg.Name),
			ServePage: func(title, socket string) {
				d.setModule(st, func() { st.PageTitle, st.PageSocket = title, socket })
			},
		}
		rt.wg.Go(func() { d.supervise(ctx, bm.mod, env, st) })
	}
	return rt, nil
}

// stop cancels everything and waits until modules have released their
// resources (CAN sockets, UDP ports, uinput devices).
func (rt *runtime) stop() {
	rt.cancel()
	rt.wg.Wait()
	close(rt.done)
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
			st.PageSocket = ""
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
