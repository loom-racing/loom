package route

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// Route is one derived signal.
type Route struct {
	To          string  `toml:"to" json:"to"`
	Expr        string  `toml:"expr" json:"expr"`
	SmoothingMs float64 `toml:"smoothing_ms,omitempty" json:"smoothing_ms"`
	// SettleMs publishes a new value only once it has held this long, so
	// combinations that pass through briefly (switches mid-shift) are
	// never published. The previous value is not refreshed meanwhile.
	SettleMs float64 `toml:"settle_ms,omitempty" json:"settle_ms"`
	// MaxAgeMs treats an input that hasn't updated for this long as
	// missing: the route stops publishing, so a dead controller can't be
	// kept looking alive by its other inputs.
	MaxAgeMs float64 `toml:"max_age_ms,omitempty" json:"max_age_ms"`
	Disabled bool    `toml:"disabled,omitempty" json:"disabled"`
	Comment  string  `toml:"comment,omitempty" json:"comment"`
}

// BaseProfile applies to every session; game profiles (named after the
// game id: beamng, ac) override base routes with the same `to`.
const BaseProfile = "base"

var signalName = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z0-9_]+)+$`)

func (r Route) validate() error {
	if !signalName.MatchString(r.To) {
		return fmt.Errorf("%q is not a signal name (lowercase, dot-separated, e.g. cluster.speed)", r.To)
	}
	if r.SmoothingMs < 0 || r.SmoothingMs > 10000 {
		return errors.New("smoothing must be 0..10000 ms")
	}
	if r.SettleMs < 0 || r.SettleMs > 10000 {
		return errors.New("settle time must be 0..10000 ms")
	}
	if r.MaxAgeMs < 0 || r.MaxAgeMs > 600000 {
		return errors.New("max age must be 0..600000 ms")
	}
	_, err := Compile(r.Expr)
	return err
}

// ValidateSet checks a list of routes: each compiles, outputs are unique,
// and no route depends on itself through other routes.
func ValidateSet(routes []Route) error {
	var errs []error
	byTo := map[string]*Compiled{}
	for _, r := range routes {
		if err := r.validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.To, err))
			continue
		}
		if _, dup := byTo[r.To]; dup {
			errs = append(errs, fmt.Errorf("%s: defined twice", r.To))
			continue
		}
		if r.Disabled {
			continue
		}
		c, _ := Compile(r.Expr)
		byTo[r.To] = c
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return findCycle(byTo)
}

func findCycle(byTo map[string]*Compiled) error {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		c, ok := byTo[name]
		if !ok {
			return nil // a source signal, not a route
		}
		switch state[name] {
		case visiting:
			return fmt.Errorf("routes form a loop: %s", strings.Join(append(path, name), " -> "))
		case done:
			return nil
		}
		state[name] = visiting
		for _, d := range c.Deps {
			if err := visit(d, append(path, name)); err != nil {
				return err
			}
		}
		state[name] = done
		return nil
	}
	names := make([]string, 0, len(byTo))
	for n := range byTo {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := visit(n, nil); err != nil {
			return err
		}
	}
	return nil
}

// Merge returns the base routes overridden (by `to`) and extended by the
// game profile's routes.
func Merge(base, game []Route) []Route {
	out := slices.Clone(base)
	for _, g := range game {
		if i := slices.IndexFunc(out, func(r Route) bool { return r.To == g.To }); i >= 0 {
			out[i] = g
		} else {
			out = append(out, g)
		}
	}
	return out
}

// Profiles stores route profiles as TOML files in a directory
// (profiles/<name>.toml next to the config), written by the Routing page.
type Profiles struct {
	dir string

	mu       sync.RWMutex
	profiles map[string][]Route
	watch    []chan struct{}
}

type profileFile struct {
	Routes []Route `toml:"route"`
}

var profileName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// OpenProfiles loads every *.toml in dir (missing dir = no profiles).
func OpenProfiles(dir string) (*Profiles, error) {
	p := &Profiles{dir: dir, profiles: map[string][]Route{}}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".toml")
		if !ok || e.IsDir() || !profileName.MatchString(name) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var f profileFile
		if _, err := toml.Decode(string(data), &f); err != nil {
			return nil, fmt.Errorf("profile %s: %w", e.Name(), err)
		}
		if err := ValidateSet(f.Routes); err != nil {
			return nil, fmt.Errorf("profile %s: %w", e.Name(), err)
		}
		p.profiles[name] = f.Routes
	}
	return p, nil
}

// Get returns a profile's routes (nil if it doesn't exist).
func (p *Profiles) Get(name string) []Route {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.profiles[name])
}

// Names lists existing profiles, base first.
func (p *Profiles) Names() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []string
	for n := range p.profiles {
		if n != BaseProfile {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return append([]string{BaseProfile}, out...)
}

// Active returns the merged routes for a game ("" = no game running).
func (p *Profiles) Active(game string) []Route {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if game == "" || game == BaseProfile {
		return slices.Clone(p.profiles[BaseProfile])
	}
	return Merge(p.profiles[BaseProfile], p.profiles[game])
}

// Set validates and saves a profile. The merged result with the base
// profile (or, for base, with every game profile) must be valid too, so a
// change can't create a loop that only appears in combination.
func (p *Profiles) Set(name string, routes []Route) error {
	if !profileName.MatchString(name) {
		return fmt.Errorf("bad profile name %q", name)
	}
	if err := ValidateSet(routes); err != nil {
		return err
	}
	p.mu.Lock()
	next := map[string][]Route{}
	for k, v := range p.profiles {
		next[k] = v
	}
	next[name] = routes
	for game := range next {
		if game == BaseProfile {
			continue
		}
		if err := ValidateSet(Merge(next[BaseProfile], next[game])); err != nil {
			p.mu.Unlock()
			return fmt.Errorf("combined with profile %s: %w", game, err)
		}
	}
	p.profiles = next
	err := p.save(name, routes)
	watch := slices.Clone(p.watch)
	p.mu.Unlock()
	for _, c := range watch {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	return err
}

// Watch returns a channel that receives after every change.
func (p *Profiles) Watch() <-chan struct{} {
	c := make(chan struct{}, 1)
	p.mu.Lock()
	p.watch = append(p.watch, c)
	p.mu.Unlock()
	return c
}

func (p *Profiles) save(name string, routes []Route) error {
	if p.dir == "" {
		return nil
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# loom route profile %q, written by the Routing page.\n", name)
	if name == BaseProfile {
		buf.WriteString("# Base routes apply to every session; game profiles override them by `to`.\n")
	}
	buf.WriteString("\n")
	if err := toml.NewEncoder(&buf).Encode(profileFile{Routes: routes}); err != nil {
		return err
	}
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(p.dir, name+".toml")
	if err := os.WriteFile(path+".tmp", buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
