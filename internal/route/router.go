package route

import (
	"context"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/loom-racing/loom/internal/bus"
)

// Status is a route's live state for the UI.
type Status struct {
	Route
	Deps    []string `json:"deps"`
	Value   *float64 `json:"value"`
	Error   string   `json:"error"`
	Missing []string `json:"missing"` // inputs that don't exist yet
}

type live struct {
	route    Route
	compiled *Compiled
	value    float64
	hasValue bool
	lastTime time.Time
	err      string
	missing  []string
}

// Router evaluates the active profile's routes whenever an input changes
// and publishes the results. It is a core service: profiles and the game
// can change at any time without restarting anything.
type Router struct {
	bus      *bus.Bus
	profiles *Profiles
	log      *slog.Logger

	mu     sync.Mutex
	game   string
	routes []*live // dependency order
	byTo   map[string]*live
	byDep  map[string][]*live
	gameCh chan struct{}
}

func NewRouter(b *bus.Bus, p *Profiles, log *slog.Logger) *Router {
	return &Router{bus: b, profiles: p, log: log.With("component", "router"), gameCh: make(chan struct{}, 1)}
}

// SetGame switches to a game's profile ("" = base only).
func (r *Router) SetGame(game string) {
	r.mu.Lock()
	r.game = game
	r.mu.Unlock()
	select {
	case r.gameCh <- struct{}{}:
	default:
	}
}

// Game returns the active game profile name ("" = base only).
func (r *Router) Game() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.game
}

// Status returns every active route's state, sorted by output.
func (r *Router) Status() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Status, 0, len(r.routes))
	for _, l := range r.routes {
		s := Status{Route: l.route, Error: l.err, Missing: l.missing}
		if l.compiled != nil {
			s.Deps = l.compiled.Deps
		}
		if l.hasValue {
			v := l.value
			s.Value = &v
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].To < out[j].To })
	return out
}

// Run evaluates routes until ctx is cancelled.
func (r *Router) Run(ctx context.Context) {
	changed := r.profiles.Watch()
	for {
		sub := r.load()
		reload := false
		for !reload {
			var batch []bus.Update
			var subC <-chan []bus.Update
			if sub != nil {
				subC = sub.C
			}
			select {
			case <-ctx.Done():
				if sub != nil {
					sub.Close()
				}
				return
			case <-changed:
				reload = true
			case <-r.gameCh:
				reload = true
			case batch = <-subC:
				r.onUpdates(batch)
			}
		}
		if sub != nil {
			sub.Close()
		}
	}
}

// load compiles the active routes in dependency order, subscribes to their
// external inputs and evaluates everything once from current values.
func (r *Router) load() *bus.Sub {
	r.mu.Lock()
	game := r.game
	r.mu.Unlock()
	active := r.profiles.Active(game)

	byTo := map[string]*live{}
	var unordered []*live
	for _, rt := range active {
		if rt.Disabled {
			continue
		}
		l := &live{route: rt}
		if c, err := Compile(rt.Expr); err != nil {
			l.err = err.Error() // shouldn't happen: profiles are validated
		} else {
			l.compiled = c
		}
		byTo[rt.To] = l
		unordered = append(unordered, l)
	}
	routes := topoSort(unordered, byTo)

	byDep := map[string][]*live{}
	external := map[string]bool{}
	for _, l := range routes {
		if l.compiled == nil {
			continue
		}
		for _, d := range l.compiled.Deps {
			byDep[d] = append(byDep[d], l)
			if byTo[d] == nil {
				external[d] = true
			}
		}
	}
	r.mu.Lock()
	r.routes, r.byDep, r.byTo = routes, byDep, byTo
	r.mu.Unlock()
	r.log.Info("routes loaded", "profile", profileLabel(game), "routes", len(routes))

	// Subscribe first so no input change between now and the first
	// evaluation is lost. Route outputs are propagated inside evaluate.
	var sub *bus.Sub
	if len(external) > 0 {
		names := make([]string, 0, len(external))
		for d := range external {
			names = append(names, d)
		}
		sub = r.bus.Subscribe(1024, names...)
	}
	r.evaluate(routes, time.Now())
	return sub
}

// topoSort orders routes so every route comes after the routes it reads.
// Profiles are validated loop-free, so this always succeeds.
func topoSort(routes []*live, byTo map[string]*live) []*live {
	var out []*live
	done := map[*live]bool{}
	var visit func(l *live)
	visit = func(l *live) {
		if done[l] {
			return
		}
		done[l] = true
		if l.compiled != nil {
			for _, d := range l.compiled.Deps {
				if dep := byTo[d]; dep != nil {
					visit(dep)
				}
			}
		}
		out = append(out, l)
	}
	for _, l := range routes {
		visit(l)
	}
	return out
}

func profileLabel(game string) string {
	if game == "" {
		return BaseProfile
	}
	return BaseProfile + "+" + game
}

func (r *Router) onUpdates(batch []bus.Update) {
	r.mu.Lock()
	hit := map[*live]bool{}
	for _, u := range batch {
		for _, l := range r.byDep[u.Name] {
			hit[l] = true
		}
	}
	// Evaluate the hit routes and everything downstream of them, in order.
	var todo []*live
	for _, l := range r.routes {
		if hit[l] {
			todo = append(todo, l)
			for _, d := range r.byDep[l.route.To] {
				hit[d] = true // later in r.routes, so picked up below
			}
		}
	}
	r.mu.Unlock()
	r.evaluate(todo, time.Now())
}

// evaluate computes routes (given in dependency order) and publishes their
// outputs. Outputs computed earlier in the same pass are visible to later
// routes immediately.
func (r *Router) evaluate(routes []*live, now time.Time) {
	var out []bus.Update
	fresh := map[string]float64{}
	r.mu.Lock()
	for _, l := range routes {
		if l.compiled == nil {
			continue
		}
		vals := make([]float64, len(l.compiled.Deps))
		l.missing = l.missing[:0]
		for i, d := range l.compiled.Deps {
			if v, ok := fresh[d]; ok {
				vals[i] = v
				continue
			}
			u, ok := r.bus.Get(d)
			if !ok {
				l.missing = append(l.missing, d)
				continue
			}
			vals[i] = u.Value
		}
		if len(l.missing) > 0 {
			continue // wait until every input exists
		}
		v, err := l.compiled.Eval(vals)
		if err != nil {
			l.err = err.Error()
			continue
		}
		l.err = ""
		if l.route.SmoothingMs > 0 && l.hasValue {
			dt := now.Sub(l.lastTime).Seconds()
			alpha := 1 - math.Exp(-dt/(l.route.SmoothingMs/1000))
			v = l.value + alpha*(v-l.value)
		}
		l.value, l.hasValue, l.lastTime = v, true, now
		fresh[l.route.To] = v
		out = append(out, bus.Update{Name: l.route.To, Value: v, Time: now})
	}
	r.mu.Unlock()
	r.bus.Publish(out...)
}
