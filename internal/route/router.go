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
	Stale   []string `json:"stale"`   // inputs older than max_age_ms
	Pending *float64 `json:"pending"` // new value waiting for settle_ms
}

type live struct {
	route    Route
	compiled *Compiled
	value    float64 // last published value
	hasValue bool
	lastTime time.Time
	err      string
	missing  []string
	stale    []string

	// settle_ms: the candidate value, since when it has held, and when it
	// will have settled (zero when nothing is waiting).
	cand      float64
	candSince time.Time
	hasCand   bool
	due       time.Time
}

func ms(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }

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
	now := time.Now()
	out := make([]Status, 0, len(r.routes))
	for _, l := range r.routes {
		s := Status{Route: l.route, Error: l.err, Missing: l.missing, Stale: l.stale}
		if l.compiled != nil {
			s.Deps = l.compiled.Deps
			// A dead input triggers no evaluation, so check ages now.
			if l.route.MaxAgeMs > 0 && len(l.missing) == 0 {
				s.Stale = nil
				for _, d := range l.compiled.Deps {
					if u, ok := r.bus.Get(d); ok && now.Sub(u.Time) > ms(l.route.MaxAgeMs) {
						s.Stale = append(s.Stale, d)
					}
				}
			}
		}
		if l.hasValue {
			v := l.value
			s.Value = &v
		}
		if !l.due.IsZero() {
			v := l.cand
			s.Pending = &v
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].To < out[j].To })
	return out
}

// Run evaluates routes until ctx is cancelled.
func (r *Router) Run(ctx context.Context) {
	changed := r.profiles.Watch()
	settle := time.NewTimer(time.Hour)
	defer settle.Stop()
	for {
		sub := r.load()
		reload := false
		for !reload {
			// Wake for the next route waiting on settle_ms, if any.
			var settleC <-chan time.Time
			if due := r.nextDue(); !due.IsZero() {
				settle.Reset(time.Until(due))
				settleC = settle.C
			}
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
			case <-settleC:
				r.onDue(time.Now())
			}
			if !settle.Stop() {
				select {
				case <-settle.C:
				default:
				}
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
	r.evaluate(routes, time.Now(), true)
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
	r.evaluateFrom(hit)
}

// onDue re-evaluates the routes whose settle time has passed.
func (r *Router) onDue(now time.Time) {
	r.mu.Lock()
	hit := map[*live]bool{}
	for _, l := range r.routes {
		if !l.due.IsZero() && !l.due.After(now) {
			hit[l] = true
		}
	}
	r.evaluateFrom(hit)
}

// nextDue returns the earliest settle deadline (zero if none).
func (r *Router) nextDue() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var next time.Time
	for _, l := range r.routes {
		if !l.due.IsZero() && (next.IsZero() || l.due.Before(next)) {
			next = l.due
		}
	}
	return next
}

// evaluateFrom evaluates the hit routes and everything downstream of them,
// in order. Called with r.mu held; releases it.
func (r *Router) evaluateFrom(hit map[*live]bool) {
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
	r.evaluate(todo, time.Now(), false)
}

// evaluate computes routes (given in dependency order) and publishes their
// outputs. Outputs computed earlier in the same pass are visible to later
// routes immediately.
//
// reload is the first pass after loading a profile: everything is computed
// from stored values, so outputs are stamped with their newest input's time
// instead of now. A route whose inputs all went quiet then stays stale
// downstream, instead of a profile or game switch reviving a dead
// controller's last value.
func (r *Router) evaluate(routes []*live, now time.Time, reload bool) {
	var out []bus.Update
	fresh := map[string]bus.Update{}
	r.mu.Lock()
	for _, l := range routes {
		if l.compiled == nil {
			continue
		}
		l.due = time.Time{}
		vals := make([]float64, len(l.compiled.Deps))
		l.missing = l.missing[:0]
		l.stale = l.stale[:0]
		var newest time.Time
		for i, d := range l.compiled.Deps {
			u, ok := fresh[d]
			if !ok {
				u, ok = r.bus.Get(d)
			}
			if !ok {
				l.missing = append(l.missing, d)
				continue
			}
			if l.route.MaxAgeMs > 0 && now.Sub(u.Time) > ms(l.route.MaxAgeMs) {
				l.stale = append(l.stale, d)
				continue
			}
			vals[i] = u.Value
			if u.Time.After(newest) {
				newest = u.Time
			}
		}
		if len(l.missing) > 0 || len(l.stale) > 0 {
			continue // wait until every input exists and is recent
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
		if l.route.SettleMs > 0 && !l.settled(v, now) {
			continue // the previous value stays on the bus, unrefreshed
		}
		l.value, l.hasValue, l.lastTime = v, true, now
		stamp := now
		if reload && !newest.IsZero() {
			stamp = newest
		}
		u := bus.Update{Name: l.route.To, Value: v, Time: stamp}
		fresh[l.route.To] = u
		out = append(out, u)
	}
	r.mu.Unlock()
	r.bus.Publish(out...)
}

// settled reports whether v may be published under settle_ms: it equals
// the published value, or has held for the settle time. Otherwise it
// records when v will have settled.
func (l *live) settled(v float64, now time.Time) bool {
	if !l.hasCand || v != l.cand {
		l.cand, l.candSince, l.hasCand = v, now, true
	}
	if l.hasValue && v == l.value {
		return true
	}
	if due := l.candSince.Add(ms(l.route.SettleMs)); now.Before(due) {
		l.due = due
		return false
	}
	return true
}
