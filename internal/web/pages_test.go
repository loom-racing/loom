package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loom-racing/loom/internal/config"
	"github.com/loom-racing/loom/internal/daemon"
)

// startLoom runs a daemon with the example plugin as module `name`.
func startLoom(t *testing.T, name string) (d *daemon.Daemon, base, bin string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	bin = filepath.Join(dir, "loom-example-under-test")
	if out, err := exec.Command("go", "build", "-o", bin, "../../examples/plugin").CombinedOutput(); err != nil {
		t.Fatalf("build example plugin: %v\n%s", err, out)
	}
	cfg, err := config.Parse(`
[web]
listen = "127.0.0.1:0"
[[plugin]]
path = "`+bin+`"
[[module]]
type = "example.shift_light"
name = "`+name+`"
[[module]]
type = "example.shift_light"
name = "off"
enabled = false
`, filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	d, err = daemon.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	d.Socket, d.PluginDirs = filepath.Join(dir, "loom.sock"), []string{t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, Handler) }()
	srv := httptest.NewServer(Handler(d))
	t.Cleanup(func() {
		srv.Close()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "loom-page-*")); len(left) > 0 {
			t.Errorf("page sockets left behind: %v", left)
		}
	})
	waitFor(t, "page", func() bool { return socketOf(d, name) != "" })
	return d, srv.URL, bin
}

func socketOf(d *daemon.Daemon, name string) string {
	for _, m := range d.Modules() {
		if m.Name == name {
			return m.PageSocket
		}
	}
	return ""
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestModulePage(t *testing.T) {
	d, base, _ := startLoom(t, "shift")

	res, body := get(t, base+"/m/shift/")
	if res.StatusCode != 200 || res.Header.Get("Loom-Layout") != "" {
		t.Fatalf("status %d, headers %v", res.StatusCode, res.Header)
	}
	for _, want := range []string{"<title>loom</title>", `href="/m/shift/" class="nav-link nav-active"`, "The light is"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if _, body := get(t, base+"/"); !strings.Contains(body, `href="/m/shift/"`) {
		t.Error("dashboard menu lacks the module's page")
	}

	// Anything without the layout header is passed through, and POST works.
	if _, body := get(t, base+"/m/shift/state"); strings.TrimSpace(body) != `{"on":false,"test":false}` {
		t.Fatalf("state = %q", body)
	}
	if res, err := http.Post(base+"/m/shift/test?on=1", "", nil); err != nil || res.StatusCode != 204 {
		t.Fatalf("post: %v %v", res, err)
	}
	waitFor(t, "light on", func() bool { u, _ := d.Bus.Get("example.shift_light"); return u.Value == 1 })

	// The page is behind the same checks as the rest of the UI.
	req, _ := http.NewRequest("GET", base+"/m/shift/", nil)
	req.Host = "evil.example"
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host got %d", res.StatusCode)
	}
	req, _ = http.NewRequest("POST", base+"/m/shift/test?on=0", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site POST got %d", res.StatusCode)
	}

	if res, _ := get(t, base+"/m/nothing/"); res.StatusCode != 404 {
		t.Errorf("unknown module got %d", res.StatusCode)
	}
	if res, body := get(t, base+"/m/off/"); res.StatusCode != 503 || !strings.Contains(body, "disabled") {
		t.Errorf("disabled module got %d", res.StatusCode)
	}
}

func TestModulePageOddName(t *testing.T) {
	_, base, _ := startLoom(t, "my rig/left 50%")
	_, body := get(t, base+"/")
	const link = "/m/my%20rig%2Fleft%2050%25/"
	if !strings.Contains(body, link) {
		t.Fatalf("menu lacks %s", link)
	}
	if res, body := get(t, base+link+"state"); res.StatusCode != 200 || !strings.Contains(body, `"on"`) {
		t.Fatalf("got %d %q", res.StatusCode, body)
	}
}

func TestModulePageSurvivesCrash(t *testing.T) {
	d, base, bin := startLoom(t, "shift")
	before := socketOf(d, "shift")
	if out, err := exec.Command("pkill", "-9", "-f", bin).CombinedOutput(); err != nil {
		t.Fatalf("pkill: %v %s", err, out)
	}
	waitFor(t, "crash", func() bool { return socketOf(d, "shift") == "" })
	res, body := get(t, base+"/m/shift/")
	if res.StatusCode != 503 || res.Header.Get("Loom-Page-Unavailable") == "" ||
		!strings.Contains(body, "restarting it") || !strings.Contains(body, `href="/m/shift/"`) {
		t.Fatalf("while down: %d %s", res.StatusCode, body)
	}
	waitFor(t, "restart", func() bool { return socketOf(d, "shift") != "" })
	if res, _ := get(t, base+"/m/shift/"); res.StatusCode != 200 {
		t.Fatalf("after restart: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Dir(before)); !os.IsNotExist(err) {
		t.Errorf("crashed plugin's socket directory remains: %v", err)
	}
}
