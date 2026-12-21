package sdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	"github.com/loom-racing/loom/sdk/pluginpb"
)

// ProtocolVersion is bumped on incompatible changes to the wire protocol.
const ProtocolVersion = 1

// Handshake identifies loom plugins. Exported for loom's host side.
var Handshake = goplugin.HandshakeConfig{
	ProtocolVersion:  ProtocolVersion,
	MagicCookieKey:   "LOOM_PLUGIN",
	MagicCookieValue: "a7c3e1f0-loom-sim-rig-plugin",
}

// PluginKey is the name the plugin is dispensed under.
const PluginKey = "loom"

// GRPCPlugin adapts Plugin to go-plugin. Exported for loom's host side;
// plugin authors call Serve instead.
type GRPCPlugin struct {
	goplugin.NetRPCUnsupportedPlugin
	Impl *Plugin
}

func (p *GRPCPlugin) GRPCServer(_ *goplugin.GRPCBroker, s *grpc.Server) error {
	pluginpb.RegisterPluginServer(s, &server{p: p.Impl})
	return nil
}

func (p *GRPCPlugin) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return pluginpb.NewPluginClient(c), nil
}

var typeName = regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_]+)+$`)

// Validate checks the plugin description.
func (p *Plugin) Validate() error {
	if p.Name == "" {
		return errors.New("plugin has no name")
	}
	if len(p.Modules) == 0 {
		return errors.New("plugin provides no module types")
	}
	seen := map[string]bool{}
	for _, m := range p.Modules {
		if !typeName.MatchString(m.Name) {
			return fmt.Errorf("module type %q: use lowercase dotted names like vendor.device", m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("module type %q declared twice", m.Name)
		}
		if m.New == nil {
			return fmt.Errorf("module type %q has no New function", m.Name)
		}
		seen[m.Name] = true
	}
	return nil
}

// Serve runs the plugin; call it from main. Started by hand (not by loom)
// it prints a hint and exits.
func Serve(p Plugin) {
	if err := p.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "loom plugin:", err)
		os.Exit(1)
	}
	if os.Getenv(Handshake.MagicCookieKey) != Handshake.MagicCookieValue {
		fmt.Fprintf(os.Stderr, "%s %s is a loom plugin; it provides module types:\n", p.Name, p.Version)
		for _, m := range p.Modules {
			fmt.Fprintf(os.Stderr, "  %-24s %s\n", m.Name, m.Description)
		}
		fmt.Fprintln(os.Stderr, "Install it into ~/.local/share/loom/plugins or add it to config.toml as [[plugin]] path = \"...\".")
		os.Exit(1)
	}
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: Handshake,
		Plugins:         goplugin.PluginSet{PluginKey: &GRPCPlugin{Impl: &p}},
		GRPCServer:      goplugin.DefaultGRPCServer,
		Logger:          hclog.New(&hclog.LoggerOptions{Level: hclog.Error, Output: os.Stderr}),
	})
}

// Decoder returns a DecodeFunc for a TOML options document that rejects
// unknown keys. Exported for sdktest.
func Decoder(optionsTOML string) DecodeFunc {
	return func(v any) error {
		md, err := toml.Decode(optionsTOML, v)
		if err != nil {
			return fmt.Errorf("options: %w", err)
		}
		if und := md.Undecoded(); len(und) > 0 {
			keys := make([]string, len(und))
			for i, k := range und {
				keys[i] = k.String()
			}
			return fmt.Errorf("unknown option(s): %s", strings.Join(keys, ", "))
		}
		return nil
	}
}

func (p *Plugin) lookup(name string) (ModuleType, error) {
	for _, m := range p.Modules {
		if m.Name == name {
			return m, nil
		}
	}
	return ModuleType{}, fmt.Errorf("plugin %s has no module type %q", p.Name, name)
}

func (p *Plugin) build(typ, options string) (Module, error) {
	mt, err := p.lookup(typ)
	if err != nil {
		return nil, err
	}
	return mt.New(Decoder(options))
}
