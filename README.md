# loom

A modular sim-rig hub for Linux. It reads live telemetry from games, routes it over a
signal bus to real car hardware (CAN, USB), and turns DIY CAN controllers into virtual
joysticks. Configuration happens in a local web UI.

Status:
- Milestone 1 (core, BeamNG, Steam wrapper, signal monitor) is done.
- Milestone 2 (SocketCAN, RX8 cluster encoder, CAN workbench) is done in software and
  still needs checking on the real cluster.
- Milestone 3 (CAN controllers, calibration, virtual joystick) is done in software and
  still needs checking with real controllers.
- Milestone 4 (routing, per-game profiles, config editing with live reload, Nix
  modules) is done.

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

As a user service: the package ships `lib/systemd/user/loom.service`, or use the Nix
modules (below).

BeamNG: Options → Other → Protocols → OutGauge, IP `127.0.0.1`, port `4444`.

Config lives in `~/.config/loom/config.toml`. Run `loom default-config` to get a starting
point, or edit it on the Config page: saving validates every module, keeps the previous
file as `config.toml.bak` and restarts CAN ports and modules in place, without ending
the game session. (`web.listen` changes need a restart.)

### NixOS / Home Manager

```nix
# flake inputs: loom.url = "github:loom-racing/loom";

# NixOS: CAN adapter setup, /dev/uinput access, and the daemon as a user service.
imports = [ inputs.loom.nixosModules.default ];
services.loom = {
  enable = true;
  users = [ "me" ];        # may create virtual joysticks
  can.virtual = true;      # vcan0 for development
  # can.bitrate = 500000; userService = true;
};

# Or only the user service through Home Manager (set userService = false above):
imports = [ inputs.loom.homeManagerModules.default ];
services.loom.enable = true;
# services.loom.settings = { ... };   # Nix-managed config.toml; the Config page goes read-only
```

## Routing

Routes are derived signals: each publishes `to` from an expression over other signals,
for example `cluster.speed_kmh = car.speed * 3.6` or `cluster.shift_light = car.rpm > 7000`.
Expressions support arithmetic, comparisons (1/0), `a ? b : c`, `abs min max round`,
`clamp(v, lo, hi)` and `map_range(v, in_lo, in_hi, out_lo, out_hi)`. A route can read
other routes (loops are rejected) and can be smoothed.

Routes live in profiles (`~/.config/loom/profiles/*.toml`, edited on the Routing page).
The `base` profile always applies. A game profile (`beamng`, `ac`) is added while that
game's session runs and overrides base routes with the same `to`. Edits apply
immediately.

## CAN

```toml
[[can]]
name = "rig"
interface = "can0"        # or vcan0, or "virtual:dev" (in-process, no setup)
```

Interfaces that don't exist yet are retried every second, so the adapter can be plugged
in at any time. The NixOS module (`services.loom`) creates `vcan0` and sets the
adapter's bitrate when it's plugged in.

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

## Controllers

DIY pedals, shifter and handbrake: CAN frames → `can.decoder` → `input.<axis>.raw` →
`input.calibrate` → `input.<axis>` (0..1) → `uinput.joystick` → games.

- **Protocol.** `loom can-def diy` prints the suggested firmware format: raw readings,
  little-endian, low IDs (0x080–0x082), fixed send rates. Any other layout works with
  your own definition file.
- **Calibration** (Calibration page): learn range, invert, deadzones, response curve
  and smoothing. Changes apply live and are saved to `~/.config/loom/calibration.toml`.
- **Fail-safe.** An axis whose raw value stops updating for 100 ms drops to 0. The
  joystick returns any signal silent for its `timeout` to neutral, so a dead shifter
  releases its gear button.
- **Virtual joystick.** Appears to games as a USB joystick (pid.codes test VID/PID
  1209:0001). Creating it needs write access to `/dev/uinput`; `hardware.uinput.enable`
  in the NixOS module provides it. You can also simulate controllers from the CAN
  workbench: send pedal frames periodically and watch the Calibration page move.

The UI only answers on localhost and rejects cross-site requests, so a web page can't
send frames to your car parts.

## Architecture

- `internal/bus`: the signal bus. Named numeric signals (`car.rpm`, `car.speed` in m/s,
  °C, 0..1 for pedals; booleans are 0/1). Modules only publish or subscribe.
- `internal/module`: the module contract (`Run(ctx, Env)`) and type registry. Built-in
  modules register in `init()`, and the daemon builds them from `[[module]]` config.
  `Env` gives access to the bus, the shared CAN ports and calibrations.
- `internal/can`: shared, self-reconnecting CAN ports (SocketCAN and in-process virtual
  buses). `internal/can/codec` holds the frame definitions and the encoder/decoder modules.
- `internal/workbench`: sniffer, senders, sweeps, marks and recorder.
- `internal/calib`: the axis calibration store and math. `internal/input` holds the
  `input.calibrate` module.
- `internal/uinput`: virtual input devices via `/dev/uinput` and the
  `uinput.joystick` module.
- `internal/route`: route expressions (expr-lang), profiles and the router that
  evaluates them.
- `internal/daemon`: supervises modules (restarts them with backoff, recovers from
  panics), reloads the config-built runtime (CAN ports, workbench, modules) in place,
  tracks game sessions and switches route profiles.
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
LOOM_TEST_UINPUT=1 go test ./internal/uinput   # creates a real virtual joystick
go generate ./internal/web      # rebuild static/app.css after template changes
go run ./cmd/outgauge-sim       # fake BeamNG telemetry, no game needed
```
