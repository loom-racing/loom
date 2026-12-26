// Package sdk is the public API for loom plugins: separate programs that
// add module types to loom, so device-specific code (a car seat, a
// dashboard, a motion rig) can live in its own repository.
//
// A plugin is an executable that calls Serve from main:
//
//	func main() {
//		sdk.Serve(sdk.Plugin{
//			Name: "audi-seat", Version: "0.1.0",
//			Modules: []sdk.ModuleType{{
//				Name:        "audi.seat",
//				Description: "Audi comfort seat over CAN",
//				New: func(decode sdk.DecodeFunc) (sdk.Module, error) {
//					opts := options{Port: "rig"}
//					if err := decode(&opts); err != nil {
//						return nil, err
//					}
//					return &seat{opts: opts}, nil
//				},
//			}},
//		})
//	}
//
// loom runs one plugin process per module instance and talks to it over
// gRPC (hashicorp/go-plugin). Install the binary into
// ~/.local/share/loom/plugins, or list it in config.toml:
//
//	[[plugin]]
//	path = "/path/to/loom-audi-seat"
//
// then use its module types in [[module]] sections like built-in ones.
// See sdk/sdktest for testing modules without loom.
package sdk

import (
	"context"
	"log/slog"
	"time"
)

// Module is one configured instance of a module type. Run is called once
// per process and should block until ctx is cancelled. Returning an error
// (or nil early) makes loom restart the module with backoff.
type Module interface {
	Run(ctx context.Context, host Host) error
}

// DecodeFunc decodes the module's [module.options] table into v (a pointer
// to a struct with `toml` tags). Options missing from config leave fields
// untouched, so pre-fill defaults; unknown options are an error.
type DecodeFunc func(v any) error

// ModuleType describes a module type and constructs instances. New should
// only parse and validate options: it is also called to check a config
// before it is saved, without running anything.
type ModuleType struct {
	Name        string // dotted, e.g. "audi.seat"
	Description string
	New         func(decode DecodeFunc) (Module, error)
}

// Plugin is what a plugin binary serves.
type Plugin struct {
	Name    string
	Version string
	Modules []ModuleType
}

// Host is the module's connection to loom.
type Host interface {
	// Name is the module instance name from config.
	Name() string
	// Log writes to loom's log, tagged with the module name.
	Log() *slog.Logger

	// Publish sets signals on loom's signal bus. Zero times mean now.
	Publish(signals ...Signal) error
	// Set publishes a single signal.
	Set(name string, value float64) error
	// Subscribe receives signals matching glob patterns ("car.*",
	// "input.throttle"). The current values arrive first, then changes in
	// batches. A subscriber that falls behind loses batches rather than
	// slowing loom down.
	Subscribe(patterns ...string) (*Subscription, error)

	// CAN accesses a CAN port by its name from loom's [[can]] config.
	CAN(port string) CANPort

	// ServePage adds a page to loom's UI at /m/<module name>/, served by the
	// module's own handler until the module stops. Call it once, from Run.
	// It returns ErrUnsupported on a loom without page support.
	ServePage(p Page) error
}

// CANPort sends and receives frames on one CAN port.
type CANPort interface {
	// Send transmits frames in order. It fails if the port doesn't exist or
	// is down (e.g. the adapter is unplugged).
	Send(frames ...Frame) error
	// Subscribe receives frames matching any of the filters (none = all).
	Subscribe(opts FrameOptions) (*FrameSubscription, error)
}

// Signal is a named value on loom's signal bus. Conventions: SI units
// (m/s, °C, bar), 0..1 for pedals and fractions, 0/1 for booleans.
type Signal struct {
	Name  string
	Value float64
	Time  time.Time
}

// Frame is a classic CAN frame.
type Frame struct {
	ID       uint32 // 11-bit, or 29-bit when Extended
	Extended bool
	RTR      bool
	Data     []byte // 0..8 bytes
	Time     time.Time
	TX       bool // received frames only: an echo of a frame sent from this machine
}

// Filter matches frames whose ID & Mask == ID & Mask. Mask 0 matches all.
type Filter struct {
	ID       uint32
	Mask     uint32
	Extended bool
}

// ExactID matches a single standard (11-bit) ID.
func ExactID(id uint32) Filter { return Filter{ID: id, Mask: 0x7FF} }

// FrameOptions selects frames for a CAN subscription.
type FrameOptions struct {
	Filters   []Filter // none = every frame
	IncludeTX bool     // also deliver frames sent from this machine
}

// Subscription delivers signal batches until closed or the module stops.
type Subscription struct {
	C     <-chan []Signal
	close func()
}

// Close stops the subscription and closes C.
func (s *Subscription) Close() { s.close() }

// FrameSubscription delivers CAN frames until closed or the module stops.
type FrameSubscription struct {
	C     <-chan []Frame
	close func()
}

// Close stops the subscription and closes C.
func (s *FrameSubscription) Close() { s.close() }

// NewSubscription and NewFrameSubscription let Host implementations (such
// as sdktest) build subscriptions.
func NewSubscription(c <-chan []Signal, close func()) *Subscription {
	return &Subscription{C: c, close: close}
}

func NewFrameSubscription(c <-chan []Frame, close func()) *FrameSubscription {
	return &FrameSubscription{C: c, close: close}
}

// Matches reports whether f passes the filter.
func (f Filter) Matches(fr Frame) bool {
	return f.Extended == fr.Extended && fr.ID&f.Mask == f.ID&f.Mask
}
