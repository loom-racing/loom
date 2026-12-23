package route

import (
	"context"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/bus"
)

func TestCompileAndEval(t *testing.T) {
	cases := []struct {
		src  string
		deps []string
		in   []float64
		want float64
	}{
		{"car.speed * 3.6", []string{"car.speed"}, []float64{10}, 36},
		{"car.rpm > 7000", []string{"car.rpm"}, []float64{7200}, 1},
		{"input.throttle.raw / 4095 + input.throttle.raw", []string{"input.throttle.raw"}, []float64{4095}, 4096},
		{"clamp(car.gear, 0, 6)", []string{"car.gear"}, []float64{-1}, 0},
		{"map_range(car.rpm, 6000, 8000, 0, 1)", []string{"car.rpm"}, []float64{7000}, 0.5},
		{"car.light.abs == 1 || car.light.tc == 1 ? 1 : 0", []string{"car.light.abs", "car.light.tc"}, []float64{0, 1}, 1},
		{"max(a.b, c.d)", []string{"a.b", "c.d"}, []float64{3, 4}, 4},
		// The README's shifter example.
		{"shifter.digital == 5 ? 1 : shifter.digital == 6 ? 2 : shifter.digital == 9 ? -1 : 0", []string{"shifter.digital"}, []float64{6}, 2},
		{"42", nil, nil, 42},
	}
	for _, c := range cases {
		comp, err := Compile(c.src)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if !slices.Equal(comp.Deps, c.deps) {
			t.Errorf("%s: deps %v, want %v", c.src, comp.Deps, c.deps)
		}
		got, err := comp.Eval(c.in)
		if err != nil || math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s = %v, %v; want %v", c.src, got, err, c.want)
		}
	}
}

func TestCompileErrorsUseSignalNames(t *testing.T) {
	for _, src := range []string{"", "car.speed *", `"unterminated`, `car.speed + "x"`, "nope(car.rpm)"} {
		_, err := Compile(src)
		if err == nil {
			t.Errorf("%q compiled", src)
			continue
		}
		if strings.Contains(err.Error(), "s0") {
			t.Errorf("%q: error leaks placeholder: %v", src, err)
		}
	}
	// Strings are not mistaken for signals.
	if c, err := Compile(`car.gear == -1 ? 1 : 0`); err != nil || len(c.Deps) != 1 {
		t.Fatalf("ternary: %v %v", c, err)
	}
	c, err := Compile(`1 / car.speed`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Eval([]float64{0}); err == nil {
		t.Fatal("division by zero (Inf) not reported")
	}
}

func TestValidateSet(t *testing.T) {
	ok := []Route{{To: "a.x", Expr: "car.rpm"}, {To: "a.y", Expr: "a.x * 2"}}
	if err := ValidateSet(ok); err != nil {
		t.Fatal(err)
	}
	bad := map[string][]Route{
		"loop":      {{To: "a.x", Expr: "a.y"}, {To: "a.y", Expr: "a.x + 1"}},
		"self":      {{To: "a.x", Expr: "a.x + 1"}},
		"duplicate": {{To: "a.x", Expr: "1"}, {To: "a.x", Expr: "2"}},
		"bad name":  {{To: "Speed", Expr: "1"}},
		"bad expr":  {{To: "a.x", Expr: "car.rpm +"}},
	}
	for name, rs := range bad {
		if err := ValidateSet(rs); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A loop through a disabled route is fine.
	if err := ValidateSet([]Route{{To: "a.x", Expr: "a.y"}, {To: "a.y", Expr: "a.x", Disabled: true}}); err != nil {
		t.Fatalf("disabled route still checked for loops: %v", err)
	}
}

func TestProfilesMergeAndPersist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profiles")
	p, err := OpenProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Set(BaseProfile, []Route{{To: "cluster.speed", Expr: "car.speed"}, {To: "cluster.temp", Expr: "car.water_temp"}}); err != nil {
		t.Fatal(err)
	}
	if err := p.Set("ac", []Route{{To: "cluster.temp", Expr: "car.water_temp - 10"}, {To: "ac.extra", Expr: "1"}}); err != nil {
		t.Fatal(err)
	}
	active := p.Active("ac")
	if len(active) != 3 || active[1].Expr != "car.water_temp - 10" {
		t.Fatalf("merged %+v", active)
	}
	if got := p.Active(""); len(got) != 2 {
		t.Fatalf("base only %+v", got)
	}
	// A base change that loops with a game profile is refused.
	if err := p.Set(BaseProfile, []Route{{To: "car.water_temp", Expr: "cluster.temp"}}); err == nil {
		t.Fatal("cross-profile loop accepted")
	}

	p2, err := OpenProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p2.Names(), []string{"base", "ac"}) || len(p2.Active("ac")) != 3 {
		t.Fatalf("reloaded %v %+v", p2.Names(), p2.Active("ac"))
	}
	if err := p.Set("../x", nil); err == nil {
		t.Fatal("path traversal in profile name accepted")
	}
}

func TestRouterEvaluatesChainsAndSwitchesProfiles(t *testing.T) {
	p, _ := OpenProfiles("")
	p.Set(BaseProfile, []Route{
		{To: "cluster.speed_kmh", Expr: "car.speed * 3.6"},
		{To: "cluster.speed_mph", Expr: "cluster.speed_kmh / 1.609344"},
	})
	p.Set("beamng", []Route{{To: "cluster.speed_kmh", Expr: "car.speed * 3.6 + 1"}})

	b := bus.New()
	r := NewRouter(b, p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	wait := func(name string, want float64) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			if u, ok := b.Get(name); ok && math.Abs(u.Value-want) < 1e-6 {
				return
			}
			if time.Now().After(deadline) {
				u, _ := b.Get(name)
				t.Fatalf("%s = %v, want %v (status %+v)", name, u.Value, want, r.Status())
			}
			time.Sleep(time.Millisecond)
		}
	}

	b.Set("car.speed", 10)
	wait("cluster.speed_kmh", 36)
	wait("cluster.speed_mph", 36/1.609344)

	r.SetGame("beamng")
	wait("cluster.speed_kmh", 37)
	wait("cluster.speed_mph", 37/1.609344)

	// Live edit of the active profile.
	p.Set("beamng", []Route{{To: "cluster.speed_kmh", Expr: "car.speed * 2"}})
	wait("cluster.speed_kmh", 20)

	r.SetGame("")
	wait("cluster.speed_kmh", 36)

	st := r.Status()
	if len(st) != 2 || st[0].To != "cluster.speed_kmh" || st[0].Value == nil {
		t.Fatalf("status %+v", st)
	}
}

func TestRouterReportsMissingInputs(t *testing.T) {
	p, _ := OpenProfiles("")
	p.Set(BaseProfile, []Route{{To: "x.y", Expr: "never.published + 1"}})
	b := bus.New()
	r := NewRouter(b, p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	time.Sleep(30 * time.Millisecond)
	st := r.Status()
	if len(st) != 1 || st[0].Value != nil || len(st[0].Missing) != 1 {
		t.Fatalf("status %+v", st)
	}
	if _, ok := b.Get("x.y"); ok {
		t.Fatal("route with missing input published")
	}
}

func startRouter(t *testing.T, routes ...Route) (*bus.Bus, *Router) {
	t.Helper()
	p, _ := OpenProfiles("")
	if err := p.Set(BaseProfile, routes); err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	r := NewRouter(b, p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.Run(ctx)
	return b, r
}

func waitValue(t *testing.T, b *bus.Bus, name string, want float64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if u, ok := b.Get(name); ok && u.Value == want {
			return
		}
		if time.Now().After(deadline) {
			u, _ := b.Get(name)
			t.Fatalf("%s = %v, want %v", name, u.Value, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A shifter whose switch combination passes through another gear mid-shift
// publishes only the gear that holds.
func TestRouterSettle(t *testing.T) {
	b, r := startRouter(t, Route{To: "shifter.gear", Expr: "board.digital", SettleMs: 60})
	b.Set("board.digital", 1)
	waitValue(t, b, "shifter.gear", 1) // first value after settling, without new input

	seen := b.Subscribe(16, "shifter.gear")
	defer seen.Close()
	b.Set("board.digital", 3) // passes through 3 for 20 ms
	time.Sleep(20 * time.Millisecond)
	if st := r.Status(); st[0].Pending == nil || *st[0].Pending != 3 {
		t.Errorf("pending %+v", st[0].Pending)
	}
	b.Set("board.digital", 2)
	start := time.Now()
	waitValue(t, b, "shifter.gear", 2)
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Errorf("published after %v, before settling", d)
	}
	for {
		select {
		case batch := <-seen.C:
			for _, u := range batch {
				if u.Value == 3 {
					t.Fatal("transient gear 3 published")
				}
			}
			continue
		default:
		}
		break
	}

	// Back to the published value: no wait.
	b.Set("board.digital", 5)
	b.Set("board.digital", 2)
	if u, _ := b.Get("shifter.gear"); u.Value != 2 {
		t.Fatalf("gear %v", u.Value)
	}
}

// A route mixing a dead and a live controller stops publishing once the dead
// one's input is older than max_age_ms.
func TestRouterMaxAge(t *testing.T) {
	b, r := startRouter(t, Route{To: "out.sum", Expr: "a.x + b.x", MaxAgeMs: 50})
	b.Set("a.x", 1)
	b.Set("b.x", 2)
	waitValue(t, b, "out.sum", 3)
	time.Sleep(70 * time.Millisecond) // a.x goes stale
	if st := r.Status(); len(st[0].Stale) != 2 {
		t.Fatalf("status before any new input: stale %v", st[0].Stale) // no evaluation needed
	}
	b.Set("b.x", 5)
	time.Sleep(20 * time.Millisecond)
	if u, _ := b.Get("out.sum"); u.Value != 3 {
		t.Fatalf("published %v from a stale input", u.Value)
	}
	st := r.Status()
	if !slices.Equal(st[0].Stale, []string{"a.x"}) {
		t.Fatalf("stale %v", st[0].Stale)
	}
	b.Set("a.x", 10)
	waitValue(t, b, "out.sum", 15)
}

// Reloading the profile recomputes from stored values; the outputs keep
// their inputs' age instead of looking fresh.
func TestRouterReloadKeepsInputAge(t *testing.T) {
	b, r := startRouter(t, Route{To: "out.x", Expr: "dead.x * 2"})
	b.Set("dead.x", 4)
	waitValue(t, b, "out.x", 8)
	old, _ := b.Get("dead.x")
	time.Sleep(30 * time.Millisecond)
	r.SetGame("beamng")
	time.Sleep(30 * time.Millisecond)
	if u, _ := b.Get("out.x"); !u.Time.Equal(old.Time) {
		t.Fatalf("reloaded output stamped %v, input %v", u.Time, old.Time)
	}
}
