// Package plugin runs out-of-process plugins built with the public sdk
// package. Each plugin binary is described once (and cached until the file
// changes); each module instance gets its own plugin process, so a crash
// only takes down that module and the daemon's supervisor restarts it.
package plugin

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"

	"github.com/loom-racing/loom/internal/module"
	"github.com/loom-racing/loom/sdk"
	pb "github.com/loom-racing/loom/sdk/pluginpb"
)

// DefaultDir is where plugins are discovered without config:
// $XDG_DATA_HOME/loom/plugins (~/.local/share/loom/plugins).
func DefaultDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "loom", "plugins")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "loom", "plugins")
}

// Dirs is DefaultDir plus the directories in LOOM_PLUGIN_PATH
// (colon-separated; the NixOS module points it at installed plugins).
func Dirs() []string {
	dirs := []string{DefaultDir()}
	for _, d := range filepath.SplitList(os.Getenv("LOOM_PLUGIN_PATH")) {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// Info describes a plugin binary.
type Info struct {
	Path    string
	Name    string
	Version string
	Types   []TypeInfo
	Err     string // set when the plugin couldn't be loaded
}

type TypeInfo struct {
	Name        string
	Description string
}

type cached struct {
	mod  time.Time
	size int64
	info Info
}

// Catalog finds plugins and remembers their descriptions.
type Catalog struct {
	log *slog.Logger

	mu    sync.Mutex
	cache map[string]cached
}

func NewCatalog(log *slog.Logger) *Catalog {
	return &Catalog{log: log.With("component", "plugins"), cache: map[string]cached{}}
}

// Find lists explicit paths plus the executables in dirs (missing dirs are
// skipped).
func Find(dirs []string, explicit []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range explicit {
		add(p)
	}
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			// Stat follows symlinks (Nix installs plugins as links).
			p := filepath.Join(dir, e.Name())
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
				add(p)
			}
		}
	}
	return out
}

// Load describes every plugin (cached by mtime and size).
func (c *Catalog) Load(paths []string) []Info {
	out := make([]Info, 0, len(paths))
	for _, p := range paths {
		out = append(out, c.describe(p))
	}
	return out
}

func (c *Catalog) describe(path string) Info {
	fi, err := os.Stat(path)
	if err != nil {
		return Info{Path: path, Err: err.Error()}
	}
	c.mu.Lock()
	if e, ok := c.cache[path]; ok && e.mod.Equal(fi.ModTime()) && e.size == fi.Size() {
		c.mu.Unlock()
		return e.info
	}
	c.mu.Unlock()

	info := Info{Path: path}
	err = withClient(context.Background(), path, c.log, func(cl pb.PluginClient) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d, err := cl.Describe(ctx, &pb.DescribeRequest{})
		if err != nil {
			return err
		}
		info.Name, info.Version = d.Name, d.Version
		for _, t := range d.Types {
			info.Types = append(info.Types, TypeInfo{Name: t.Name, Description: t.Description})
		}
		return nil
	})
	if err != nil {
		// go-plugin explains handshake failures at length; keep the first line.
		info.Err, _, _ = strings.Cut(err.Error(), "\n")
		c.log.Warn("plugin unusable", "path", path, "err", err)
	} else {
		c.log.Info("plugin loaded", "path", path, "name", info.Name, "version", info.Version, "types", len(info.Types))
	}
	c.mu.Lock()
	c.cache[path] = cached{mod: fi.ModTime(), size: fi.Size(), info: info}
	c.mu.Unlock()
	return info
}

// Types maps module type names to module.Types backed by the plugins.
// Types clashing with built-in modules or other plugins are reported in errs.
func Types(infos []Info, log *slog.Logger) (map[string]module.Type, []error) {
	out := map[string]module.Type{}
	owner := map[string]string{}
	var errs []error
	for _, in := range infos {
		if in.Err != "" {
			continue
		}
		for _, t := range in.Types {
			if _, err := module.Lookup(t.Name); err == nil {
				errs = append(errs, fmt.Errorf("plugin %s: module type %q is built in", in.Name, t.Name))
				continue
			}
			if o, dup := owner[t.Name]; dup {
				errs = append(errs, fmt.Errorf("plugin %s: module type %q also provided by %s", in.Name, t.Name, o))
				continue
			}
			owner[t.Name] = in.Path
			path, typ := in.Path, t.Name
			out[typ] = module.Type{
				Name:        typ,
				Description: t.Description + " (plugin " + in.Name + ")",
				New: func(decode module.DecodeFunc) (module.Module, error) {
					return newModule(path, typ, decode, log)
				},
			}
		}
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	return out, errs
}

// withClient starts a plugin process, runs f and stops the process.
func withClient(ctx context.Context, path string, log *slog.Logger, f func(pb.PluginClient) error) error {
	client, cl, err := start(path, log)
	if err != nil {
		return err
	}
	defer client.Kill()
	return f(cl)
}

func start(path string, log *slog.Logger) (*goplugin.Client, pb.PluginClient, error) {
	stderr := &lineWriter{log: log, path: filepath.Base(path)}
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  sdk.Handshake,
		Plugins:          goplugin.PluginSet{sdk.PluginKey: &sdk.GRPCPlugin{}},
		Cmd:              exec.Command(path),
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		StartTimeout:     10 * time.Second,
		Stderr:           stderr,
		Logger: hclog.New(&hclog.LoggerOptions{
			Name: "go-plugin", Level: hclog.Error, Output: stderr,
		}),
	})
	rpc, err := client.Client()
	if err != nil {
		client.Kill()
		return nil, nil, fmt.Errorf("start %s: %w", path, err)
	}
	raw, err := rpc.Dispense(sdk.PluginKey)
	if err != nil {
		client.Kill()
		return nil, nil, err
	}
	return client, raw.(pb.PluginClient), nil
}

// lineWriter logs a plugin's raw stderr (panics, prints) line by line.
type lineWriter struct {
	log  *slog.Logger
	path string
	mu   sync.Mutex
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			w.log.Warn("plugin stderr", "plugin", w.path, "line", line)
		}
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

var _ io.Writer = (*lineWriter)(nil)
