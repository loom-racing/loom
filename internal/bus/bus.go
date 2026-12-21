// Package bus is loom's signal bus: a registry of named numeric signals.
//
// Modules never call each other. Sources Publish values, sinks and the UI
// Subscribe to name patterns. The bus keeps the latest value of every signal
// so late subscribers (and the UI) can take a Snapshot.
//
// Signal naming: dot-separated lowercase paths, SI units unless the name says
// otherwise (car.speed is m/s, car.water_temp is °C, car.rpm is rpm,
// car.throttle is 0..1). Booleans are published as 0 or 1.
package bus

import (
	"path"
	"sort"
	"sync"
	"time"
)

// Update is one value of one signal.
type Update struct {
	Name  string    `json:"name"`
	Value float64   `json:"value"`
	Time  time.Time `json:"-"`
}

// Bus is safe for concurrent use.
type Bus struct {
	mu     sync.RWMutex
	values map[string]Update
	subs   map[*Sub]struct{}
}

func New() *Bus {
	return &Bus{values: map[string]Update{}, subs: map[*Sub]struct{}{}}
}

// Sub receives batches of updates matching its patterns on C.
// If the subscriber is too slow, batches are dropped (Dropped counts them);
// a subscriber that needs every value should use a big enough buffer or
// re-read Snapshot.
type Sub struct {
	C        chan []Update
	patterns []string
	bus      *Bus

	mu      sync.Mutex
	dropped uint64
}

// Publish stores the updates and fans them out to subscribers.
// Updates with a zero Time get the current time.
func (b *Bus) Publish(us ...Update) {
	if len(us) == 0 {
		return
	}
	now := time.Now()
	for i := range us {
		if us[i].Time.IsZero() {
			us[i].Time = now
		}
	}

	b.mu.Lock()
	for _, u := range us {
		b.values[u.Name] = u
	}
	subs := make([]*Sub, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()

	for _, s := range subs {
		var batch []Update
		for _, u := range us {
			if s.matches(u.Name) {
				batch = append(batch, u)
			}
		}
		if len(batch) == 0 {
			continue
		}
		select {
		case s.C <- batch:
		default:
			s.mu.Lock()
			s.dropped++
			s.mu.Unlock()
		}
	}
}

// Set is a shorthand to publish a single value.
func (b *Bus) Set(name string, v float64) { b.Publish(Update{Name: name, Value: v}) }

// Get returns the latest value of a signal.
func (b *Bus) Get(name string) (Update, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	u, ok := b.values[name]
	return u, ok
}

// Snapshot returns the latest value of every signal matching the patterns
// (all signals if none are given), sorted by name.
func (b *Bus) Snapshot(patterns ...string) []Update {
	b.mu.RLock()
	out := make([]Update, 0, len(b.values))
	for name, u := range b.values {
		if len(patterns) == 0 || matchAny(patterns, name) {
			out = append(out, u)
		}
	}
	b.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Subscribe registers a subscriber for the given glob patterns
// (path.Match syntax with '.' treated as a normal character, so "car.*"
// matches "car.rpm"; "*" alone or no patterns match everything).
func (b *Bus) Subscribe(buf int, patterns ...string) *Sub {
	if buf < 1 {
		buf = 1
	}
	s := &Sub{C: make(chan []Update, buf), patterns: patterns, bus: b}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Close unregisters the subscriber. C is not closed, so a concurrent
// Publish can never panic; just stop reading from it.
func (s *Sub) Close() {
	s.bus.mu.Lock()
	delete(s.bus.subs, s)
	s.bus.mu.Unlock()
}

// Dropped returns how many batches were dropped for this subscriber.
func (s *Sub) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

func (s *Sub) matches(name string) bool {
	return len(s.patterns) == 0 || matchAny(s.patterns, name)
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if p == "*" || p == name {
			return true
		}
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}
