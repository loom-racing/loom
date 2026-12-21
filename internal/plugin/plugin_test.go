package plugin

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/loom-racing/loom/internal/bus"
	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/module"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// examplePlugin builds examples/plugin once per test run.
func examplePlugin(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "loom-plugin-test")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "loom-example")
		out, err := exec.Command("go", "build", "-o", binPath, "../../examples/plugin").CombinedOutput()
		if err != nil {
			buildErr = err
			t.Log(string(out))
		}
	})
	if buildErr != nil {
		t.Fatalf("build example plugin: %v", buildErr)
	}
	return binPath
}

func testLog(t *testing.T) *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func decoder(t *testing.T, text string) module.DecodeFunc {
	var raw struct{ Options toml.Primitive }
	md, err := toml.Decode("[options]\n"+text, &raw)
	if err != nil {
		t.Fatal(err)
	}
	return func(v any) error { return md.PrimitiveDecode(raw.Options, v) }
}

func TestCatalogAndTypes(t *testing.T) {
	bin := examplePlugin(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "not-a-plugin"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("x"), 0o644)

	c := NewCatalog(testLog(t))
	paths := Find([]string{dir}, []string{bin})
	if len(paths) != 2 {
		t.Fatalf("found %v", paths)
	}
	infos := c.Load(paths)
	if infos[0].Name != "example" || len(infos[0].Types) != 1 || infos[0].Types[0].Name != "example.shift_light" {
		t.Fatalf("describe: %+v", infos[0])
	}
	if infos[1].Err == "" {
		t.Fatalf("shell script accepted as plugin: %+v", infos[1])
	}

	// Cached: no process start the second time.
	start := time.Now()
	c.Load([]string{bin})
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Errorf("cached describe took %v", d)
	}

	types, errs := Types(infos, testLog(t))
	if len(errs) != 0 || types["example.shift_light"].New == nil {
		t.Fatalf("types %v errs %v", types, errs)
	}
	// Options are checked by the plugin itself.
	if _, err := types["example.shift_light"].New(decoder(t, "threshold = -5")); err == nil || !strings.Contains(err.Error(), "threshold") {
		t.Fatalf("bad options: %v", err)
	}
	if _, err := types["example.shift_light"].New(decoder(t, "treshold = 5")); err == nil || !strings.Contains(err.Error(), "unknown option") {
		t.Fatalf("typo in options: %v", err)
	}
}

func TestRemoteModule(t *testing.T) {
	bin := examplePlugin(t)
	log := testLog(t)
	types, _ := Types(NewCatalog(log).Load([]string{bin}), log)
	m, err := types["example.shift_light"].New(decoder(t, "threshold = 6500\nport = \"rig\"\nbutton_id = 0x100\n"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := bus.New()
	hub := can.NewHub()
	port := can.NewPort("rig", "virtual:plugin-test", log)
	hub.Add(port)
	go hub.Run(ctx)
	other := can.NewPort("other", "virtual:plugin-test", log) // another node on the bus
	go other.Run(ctx)
	sniff := other.Subscribe(256, func(f can.Frame) bool { return f.ID == 0x3F0 })

	b.Set("car.rpm", 7000) // before the module starts: delivered as initial value
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, module.Env{Name: "shift", Bus: b, CAN: hub, Log: log}) }()

	waitBus := func(name string, want float64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if u, ok := b.Get(name); ok && u.Value == want {
				return
			}
			if time.Now().After(deadline) {
				u, _ := b.Get(name)
				t.Fatalf("%s = %v, want %v", name, u.Value, want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitBus("example.shift_light", 1)

	// CAN out: the light state arrives on the other node.
	deadline := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case f := <-sniff.C:
			got = f.Len == 1 && f.Data[0] == 1
		case <-deadline:
			t.Fatal("no 0x3F0 frame with state 1")
		}
	}

	// CAN in: a button frame from the other node becomes a signal.
	for i := 0; i < 50; i++ { // the plugin subscribes asynchronously; retry
		other.Send(can.Frame{ID: 0x100, Len: 1, Data: [8]byte{4}})
		if u, ok := b.Get("example.button"); ok && u.Value == 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitBus("example.button", 4)

	b.Set("car.rpm", 3000)
	waitBus("example.shift_light", 0)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("module did not stop")
	}
}

func TestRemoteModuleCrash(t *testing.T) {
	bin := examplePlugin(t)
	log := testLog(t)
	types, _ := Types(NewCatalog(log).Load([]string{bin}), log)
	m, err := types["example.shift_light"].New(decoder(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	done := make(chan error, 1)
	go func() {
		done <- m.Run(context.Background(), module.Env{Name: "shift", Bus: b, CAN: can.NewHub(), Log: log})
	}()

	// Wait for the process, then kill it the hard way.
	var pid string
	deadline := time.Now().Add(5 * time.Second)
	for pid == "" && time.Now().Before(deadline) {
		out, _ := exec.Command("pgrep", "-f", "-n", bin).Output()
		pid = strings.TrimSpace(string(out))
		time.Sleep(10 * time.Millisecond)
	}
	if pid == "" {
		t.Fatal("plugin process not found")
	}
	exec.Command("kill", "-9", pid).Run()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("crash reported as clean stop")
		}
		t.Log("crash error:", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the plugin died")
	}
}

func TestFindFollowsSymlinksAndPluginPath(t *testing.T) {
	store, user := t.TempDir(), t.TempDir()
	bin := filepath.Join(store, "loom-thing")
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	os.Symlink(bin, filepath.Join(user, "loom-thing")) // how Nix installs it
	os.Mkdir(filepath.Join(user, "subdir"), 0o755)
	if got := Find([]string{user}, nil); len(got) != 1 || got[0] != filepath.Join(user, "loom-thing") {
		t.Fatalf("Find = %v", got)
	}

	t.Setenv("XDG_DATA_HOME", user)
	t.Setenv("LOOM_PLUGIN_PATH", store+":"+"/nonexistent")
	dirs := Dirs()
	if len(dirs) != 3 || dirs[0] != filepath.Join(user, "loom", "plugins") || dirs[1] != store {
		t.Fatalf("Dirs = %v", dirs)
	}
}
