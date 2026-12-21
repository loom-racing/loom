# loom

A modular sim-rig hub for Linux. It reads live telemetry from games, routes it over a
signal bus to real car hardware (CAN, USB), and turns DIY CAN controllers into virtual
joysticks. Configuration happens in a local web UI.

Status:
- Milestone 1 (core, BeamNG, Steam wrapper, signal monitor) is done.
- Milestone 2 (SocketCAN, RX8 cluster encoder, CAN workbench) is done in software and
  still needs checking on the real cluster.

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

## CAN

```toml
[[can]]
name = "rig"
interface = "can0"        # or vcan0, or "virtual:dev" (in-process, no setup)
```

Interfaces that don't exist yet are retried every second, so the adapter can be plugged
in at any time. `deploy/nixos/loom-can.nix` creates `vcan0` and sets the adapter's
bitrate when it's plugged in.

**Cluster.** The `can.encoder` module sends bus signals as periodic frames using a TOML
frame definition. The RX8 one is built in (`definition = "rx8"`). To adjust scales or
bits, run `loom can-def rx8 > rx8.toml`, edit the file and point `definition` at it.
Values marked CALIBRATE in that file are guesses that need checking on the real cluster.

**Workbench** (`/can` in the UI), for reverse engineering things like the seat:
- **Sniffer**: one row per ID. Bytes that changed recently are highlighted.
  *Set baseline*, then press a button on the module: anything that differs from the
  baseline is marked, and new IDs are tagged.
- **Send**: send a frame once, or periodically (keepalives, wake-up messages). Clicking
  a sniffer row loads it into the sender.
- **Sweep**: brute-force an ID range, optionally sweeping one data byte (`XX`), with a
  rate limit. *Stop all senders* stops everything at once.
- **Mark** (key `M`): when something happens, saves the frames sent in the 2 seconds
  before it.
- **Record**: candump-format captures in `~/.local/state/loom/captures`, which
  `canplayer` and SavvyCAN can read.

The UI only answers on localhost and rejects cross-site requests, so a web page can't
send frames to your car parts.

## Architecture

- `internal/bus`: the signal bus. Named numeric signals (`car.rpm`, `car.speed` in m/s,
  °C, 0..1 for pedals; booleans are 0/1). Modules only publish or subscribe.
- `internal/module`: the module contract (`Run(ctx, Env)`) and type registry. Built-in
  modules register in `init()`, and the daemon builds them from `[[module]]` config.
  `Env` gives access to the bus and the shared CAN ports.
- `internal/can`: shared, self-reconnecting CAN ports (SocketCAN and in-process virtual
  buses). `internal/can/encoder` holds the frame definitions and the encoder module.
- `internal/workbench`: sniffer, senders, sweeps, marks and recorder.
- `internal/daemon`: supervises modules (restarts them with backoff, recovers from
  panics), tracks game sessions and serves the UI.
- `internal/ipc`: wrapper ↔ daemon over `$XDG_RUNTIME_DIR/loom.sock`. A session is a
  held-open connection, so a crashed wrapper still ends it.
- `internal/launcher`: game detection and the child process runner.
- `internal/games/*`: game telemetry sources.
- `internal/web`: html/template + htmx + Alpine, with Tailwind compiled ahead of time
  and live values over SSE.

## Development

```sh
nix develop
go test -race ./...             # the SocketCAN test runs only if vcan0 exists
go generate ./internal/web      # rebuild static/app.css after template changes
go run ./cmd/outgauge-sim       # fake BeamNG telemetry, no game needed
```
