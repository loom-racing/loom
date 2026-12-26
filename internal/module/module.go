// Package module defines the contract between loom's core and its modules
// (game sources, CAN/USB/uinput sinks, transforms, devices) and a registry of
// module types. Built-in modules register themselves in init(); the daemon
// instantiates them from config.
//
// Modules only talk to the rest of the system through the bus.
package module

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/calib"
	"github.com/loom-racing/loom/internal/can"
)

// Env is what a running module gets from the core.
type Env struct {
	Name  string // instance name from config
	Bus   *bus.Bus
	Log   *slog.Logger
	CAN   *can.Hub     // shared CAN ports, by name from [[can]] config
	Calib *calib.Store // axis calibrations, edited from the UI

	// ServePage shows the HTTP server on a unix socket as the module's page,
	// until the module stops. Nil when there is no UI.
	ServePage func(title, socket string)
}

// Module is a running unit. Run blocks until ctx is cancelled or the module
// fails; returning nil after cancellation is a clean stop.
type Module interface {
	Run(ctx context.Context, env Env) error
}

// DecodeFunc decodes the module's [module.options] table into v.
type DecodeFunc func(v any) error

// Factory builds a module from its options.
type Factory func(decode DecodeFunc) (Module, error)

// Type describes a registered module type.
type Type struct {
	Name        string // e.g. "beamng.outgauge"
	Description string
	New         Factory
}

var (
	mu    sync.RWMutex
	types = map[string]Type{}
)

// Register adds a module type. It panics on duplicates: that is a
// programming error caught at startup.
func Register(t Type) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := types[t.Name]; dup {
		panic("module: duplicate type " + t.Name)
	}
	types[t.Name] = t
}

// Lookup returns a registered type.
func Lookup(name string) (Type, error) {
	mu.RLock()
	defer mu.RUnlock()
	t, ok := types[name]
	if !ok {
		return Type{}, fmt.Errorf("unknown module type %q", name)
	}
	return t, nil
}

// Types lists registered types sorted by name.
func Types() []Type {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Type, 0, len(types))
	for _, t := range types {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
