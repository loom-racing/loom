// Package config loads loom's TOML configuration.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

//go:embed default.toml
var defaultTOML string

// DefaultTOML is the built-in configuration, used when no file exists.
func DefaultTOML() string { return defaultTOML }

type Config struct {
	Web     Web       `toml:"web"`
	CAN     []CANPort `toml:"can"`
	Modules []Module  `toml:"module"`
	Plugins []Plugin  `toml:"plugin"`

	meta toml.MetaData
	Path string `toml:"-"` // file it was loaded from, "" for built-in
}

// CANPort names a CAN interface that modules and the workbench share.
type CANPort struct {
	Name      string `toml:"name"`
	Interface string `toml:"interface"` // can0, vcan0, or virtual:<name>
}

// Plugin is a plugin binary outside the plugins directory
// (~/.local/share/loom/plugins is searched automatically).
type Plugin struct {
	Path string `toml:"path"` // absolute, or relative to the config file; ~/ expands
}

type Web struct {
	Listen string `toml:"listen"`
}

type Module struct {
	Type    string         `toml:"type"`
	Name    string         `toml:"name"`
	Enabled *bool          `toml:"enabled"`
	Options toml.Primitive `toml:"options"`
}

// IsEnabled defaults to true when "enabled" is not set.
func (m Module) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// DecodeOptions decodes a module's options table into v. Missing options
// leave v untouched, so callers pre-fill defaults.
func (c *Config) DecodeOptions(m Module, v any) error {
	return c.meta.PrimitiveDecode(m.Options, v)
}

// DefaultPath is $XDG_CONFIG_HOME/loom/config.toml.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "loom", "config.toml"), nil
}

// Load reads path; if path is "" the default path is used, and if that file
// does not exist the built-in default config is returned.
func Load(path string) (*Config, error) {
	explicit := path != ""
	if !explicit {
		p, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		path = p
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !explicit {
		return Parse(defaultTOML, "")
	}
	if err != nil {
		return nil, err
	}
	return Parse(string(data), path)
}

// Parse parses TOML text and validates it.
func Parse(text, path string) (*Config, error) {
	var c Config
	meta, err := toml.Decode(text, &c)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", displayPath(path), err)
	}
	c.meta = meta
	c.Path = path
	if c.Web.Listen == "" {
		c.Web.Listen = "127.0.0.1:8420"
	}
	ports := map[string]bool{}
	for i, p := range c.CAN {
		if p.Name == "" || p.Interface == "" {
			return nil, fmt.Errorf("config %s: [[can]] #%d needs name and interface", displayPath(path), i+1)
		}
		if ports[p.Name] {
			return nil, fmt.Errorf("config %s: duplicate CAN port %q", displayPath(path), p.Name)
		}
		ports[p.Name] = true
	}
	for i := range c.Plugins {
		p := &c.Plugins[i]
		if p.Path == "" {
			return nil, fmt.Errorf("config %s: [[plugin]] #%d needs a path", displayPath(path), i+1)
		}
		if rest, ok := strings.CutPrefix(p.Path, "~/"); ok {
			if home, err := os.UserHomeDir(); err == nil {
				p.Path = filepath.Join(home, rest)
			}
		} else if !filepath.IsAbs(p.Path) && path != "" {
			p.Path = filepath.Join(filepath.Dir(path), p.Path)
		}
	}
	seen := map[string]bool{}
	for i := range c.Modules {
		m := &c.Modules[i]
		if m.Type == "" {
			return nil, fmt.Errorf("config %s: module #%d has no type", displayPath(path), i+1)
		}
		if m.Name == "" {
			m.Name = m.Type
		}
		if seen[m.Name] {
			return nil, fmt.Errorf("config %s: duplicate module name %q", displayPath(path), m.Name)
		}
		seen[m.Name] = true
	}
	return &c, nil
}

func displayPath(p string) string {
	if p == "" {
		return "(built-in)"
	}
	return p
}
