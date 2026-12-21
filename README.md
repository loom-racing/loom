# loom

A modular sim-rig hub for Linux. It reads live telemetry from games, routes it over a
signal bus to real car hardware (CAN, USB), and turns DIY CAN controllers into virtual
joysticks. Configuration happens in a local web UI.

Status: milestone 1 is done (core, BeamNG telemetry, Steam wrapper, signal monitor UI).

## Using it

```sh
nix build                       # or: nix develop, then go build ./cmd/loom
loom daemon                     # run the hub; UI on http://127.0.0.1:8420
```

Steam launch options (per game):

```
/path/to/loom run -- %command%
```

The wrapper detects the game (via `SteamAppId` or the exe name), tells the daemon a
session started, runs the game and passes its exit code back. If no daemon is running,
it starts one for the length of the session. If loom fails for any reason, the game
still starts.

As a user service: the package ships `lib/systemd/user/loom.service`.

BeamNG: Options → Other → Protocols → OutGauge, IP `127.0.0.1`, port `4444`.

Config lives in `~/.config/loom/config.toml`. Run `loom default-config` to get a starting point.

## Architecture

- `internal/bus`: the signal bus. Named numeric signals (`car.rpm`, `car.speed` in m/s,
  °C, 0..1 for pedals; booleans are 0/1). Modules only publish or subscribe.
- `internal/module`: the module contract (`Run(ctx, Env)`) and type registry.
  Built-in modules register in `init()`, and the daemon builds them from `[[module]]` config.
- `internal/daemon`: supervises modules (restarts them with backoff, recovers from panics),
  tracks game sessions and serves the UI.
- `internal/ipc`: wrapper ↔ daemon over `$XDG_RUNTIME_DIR/loom.sock`. A session is a
  held-open connection, so a crashed wrapper still ends it.
- `internal/launcher`: game detection and the child process runner.
- `internal/games/*`: game telemetry sources.
- `internal/web`: html/template + htmx + Alpine, with Tailwind compiled ahead of time
  and live values over SSE.

## Development

```sh
nix develop
go test -race ./...
go generate ./internal/web      # rebuild static/app.css after template changes
go run ./cmd/outgauge-sim       # fake BeamNG telemetry, no game needed
```
