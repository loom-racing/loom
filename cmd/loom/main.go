// Command loom is a modular sim-rig telemetry and I/O hub.
//
//	loom daemon [-config path]            run the hub (systemd user service)
//	loom run [-config path] -- %command%  Steam launch-option wrapper
//	loom default-config                   print the built-in config
//	loom modules [-config path]           list module types, including plugins
//	loom can-def <name>                   print a built-in CAN frame definition
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/loom-racing/loom/internal/can/codec"
	"github.com/loom-racing/loom/internal/config"
	"github.com/loom-racing/loom/internal/daemon"
	"github.com/loom-racing/loom/internal/ipc"
	"github.com/loom-racing/loom/internal/launcher"
	"github.com/loom-racing/loom/internal/module"
	"github.com/loom-racing/loom/internal/plugin"
	"github.com/loom-racing/loom/internal/web"

	// Built-in modules register themselves.
	_ "github.com/loom-racing/loom/internal/games/beamng"
	_ "github.com/loom-racing/loom/internal/input"
	_ "github.com/loom-racing/loom/internal/uinput"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})).With("app", "loom")
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "daemon":
		os.Exit(runDaemon(args, log))
	case "run":
		os.Exit(runGame(args, log))
	case "default-config":
		fmt.Print(config.DefaultTOML())
	case "can-def":
		os.Exit(printDef(args))
	case "modules":
		os.Exit(listModules(args, log))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "loom: unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	os.Stderr.WriteString(`usage:
  loom daemon [-config path]            run the hub
  loom run [-config path] -- %command%  Steam launch-option wrapper
  loom default-config                   print the built-in config
  loom modules [-config path]           list module types, including plugins
  loom can-def <name>                   print a built-in CAN frame definition
`)
}

func runDaemon(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file (default $XDG_CONFIG_HOME/loom/config.toml)")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("config", "err", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := daemon.New(cfg, log)
	if err != nil {
		log.Error("daemon", "err", err)
		return 1
	}
	if err := d.Run(ctx, web.Handler); err != nil {
		log.Error("daemon", "err", err)
		return 1
	}
	return 0
}

func runGame(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file for the embedded daemon")
	fs.Parse(args) // stops at "--"; everything after is the game command

	socket := ipc.SocketPath()
	return launcher.Run(fs.Args(), launcher.Options{
		Socket: socket,
		Log:    log,
		StartDaemon: func(ctx context.Context) (func(), error) {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return nil, err
			}
			d, err := daemon.New(cfg, log)
			if err != nil {
				return nil, err
			}
			d.Socket = socket
			ctx, cancel := context.WithCancel(ctx)
			errc := make(chan error, 1)
			go func() { errc <- d.Run(ctx, web.Handler) }()
			select {
			case <-d.Ready():
				return func() { cancel(); <-errc }, nil
			case err := <-errc:
				cancel()
				return nil, err
			}
		},
	})
}

func listModules(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("modules", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file (for [[plugin]] entries)")
	fs.Parse(args)
	for _, t := range module.Types() {
		fmt.Printf("%-24s %s\n", t.Name, t.Description)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("config", "err", err)
		return 1
	}
	var explicit []string
	for _, p := range cfg.Plugins {
		explicit = append(explicit, p.Path)
	}
	quiet := slog.New(slog.DiscardHandler)
	for _, in := range plugin.NewCatalog(quiet).Load(plugin.Find(plugin.Dirs(), explicit)) {
		if in.Err != "" {
			fmt.Printf("\nplugin %s: %s\n", in.Path, in.Err)
			continue
		}
		fmt.Printf("\nplugin %s %s (%s)\n", in.Name, in.Version, in.Path)
		for _, t := range in.Types {
			fmt.Printf("%-24s %s\n", t.Name, t.Description)
		}
	}
	return 0
}

func printDef(args []string) int {
	if len(args) != 1 {
		fmt.Fprintf(os.Stderr, "usage: loom can-def <name>\nbuilt-in: %v\n", codec.BuiltinDefinitions())
		return 2
	}
	data, err := codec.BuiltinDefinitionText(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print(data)
	return 0
}
