# loom

A modular sim-rig hub for Linux. It reads live telemetry from games, routes it over a
signal bus to real car hardware (CAN, USB), and turns DIY CAN controllers into virtual
joysticks. Configuration happens in a local web UI.

Status:
- Milestone 1 (core, BeamNG, Steam wrapper, signal monitor) is done.
- Milestone 2 (SocketCAN, RX8 cluster encoder, CAN workbench) is done and works with the
  real cluster.
- Milestone 3 (CAN controllers, calibration, virtual joystick) is done in software and
  still needs checking with real controllers.
- Milestone 4 (routing, per-game profiles, config editing with live reload, Nix
  modules) is done.
- Milestone 5 (plugin SDK) is done.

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
other routes (loops are rejected) and can be smoothed. Two more options per route:

- **Settle** (`settle_ms`): a new value is published only once it has held this long.
  For switch combinations that pass through other values mid-change, like a shifter
  whose cams briefly show another gear's pattern. Smoothing would average them instead.
- **Max age** (`max_age_ms`): the route stops publishing while any input is older than
  this, so a route mixing two controllers can't keep a dead one's last value alive. Its
  output then goes quiet and the calibration and joystick timeouts take over.

When a profile reloads (an edit, or a game starting or stopping), outputs keep their
inputs' age, so a reload can't revive a dead controller either.

Routes live in profiles (`~/.config/loom/profiles/*.toml`, edited on the Routing page).
The `base` profile always applies. A game profile (`beamng`, `ac`) is added while that
game's session runs and overrides base routes with the same `to`. Edits apply
immediately.

## Plugins

Device-specific code can live in its own repository as a plugin: a separate program
built with the public `github.com/loom-racing/loom/sdk` package. A plugin adds module
types that you use in `[[module]]` sections like built-in ones. Each module instance
runs in its own plugin process (hashicorp/go-plugin over gRPC). A crashing plugin only
takes down its module, which restarts with backoff.

```go
func main() {
	sdk.Serve(sdk.Plugin{Name: "audi-seat", Version: "0.1.0", Modules: []sdk.ModuleType{{
		Name: "audi.seat", Description: "Audi comfort seat over CAN",
		New: func(decode sdk.DecodeFunc) (sdk.Module, error) {
			opts := options{Port: "rig"} // defaults
			if err := decode(&opts); err != nil { // [module.options]; unknown keys are errors
				return nil, err
			}
			return &seat{opts}, nil
		},
	}}})
}

func (s *seat) Run(ctx context.Context, h sdk.Host) error {
	sub, _ := h.Subscribe("car.speed")                       // bus signals in
	frames, _ := h.CAN(s.opts.Port).Subscribe(sdk.FrameOptions{
		Filters: []sdk.Filter{sdk.ExactID(0x5C1)}})          // CAN frames in
	// ... h.Set("seat.position", v), h.CAN(port).Send(frame), h.Log().Info(...)
}
```

**Pages.** A module can add a page to loom's UI by registering its own handler, usually a
mux, from `Run`. It appears under Devices in the menu, at `/m/<module name>/`:

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
	sdk.UseLayout(w) // place this HTML inside loom's page; omit it to send a response as is
	io.WriteString(w, `<h1 class="page-title">Seat</h1><div class="card">...</div>`)
})
mux.HandleFunc("POST /move", s.move)
err := h.ServePage(sdk.Page{Title: "Seat", Handler: mux}) // sdk.ErrUnsupported on an older loom
```

loom removes the prefix, so use relative links (`fetch("move")`). Streaming works. The
classes listed at `sdk.UseLayout` match loom's look, and Alpine.js and htmx are loaded.
Plugins are trusted programs: their pages can do anything loom's own pages can. While a
module restarts, loom shows its last error in place of the page.

- `examples/plugin` is a complete, tested plugin (shift light from rpm, over CAN too, with
  a page).
  Copy it to start a new repository.
- `sdk/sdktest` is an in-memory host for unit tests: inject signals and frames, then
  check what the module published and sent.
- Install: put the executable in `~/.local/share/loom/plugins`, or add
  `[[plugin]] path = "..."` to the config. With Nix, use
  `services.loom.plugins = [ pkg ];` in either module. `loom modules` and the Config page
  list plugins and their types. Option errors are reported when the config is saved.
- Other languages: the protocol is `sdk/pluginpb/plugin.proto` with a go-plugin
  handshake (`LOOM_PLUGIN` cookie, protocol version 1).

## CAN

```toml
[[can]]
name = "rig"
interface = "can0"        # or vcan0, or "virtual:dev" (in-process, no setup)
```

Interfaces that don't exist yet are retried every second, so the adapter can be plugged
in at any time. The NixOS module (`services.loom`) creates `vcan0` and sets the
adapter's bitrate when it's plugged in.

With adapters on two buses at different bitrates (the RX8 at 500 kbit/s, the Audi seat
on 100 kbit/s fault-tolerant comfort CAN), name them by USB serial number so each
comes up with its own name and bitrate, whatever order they are plugged in:

```nix
# udevadm info -a /sys/class/net/can0 | grep serial
services.loom.can.adapters = {
  rig.serial = "...";                               # can.bitrate (500 kbit/s)
  seat = { serial = "..."; bitrate = 100000; };
};
```

Then use `interface = "rig"` and `interface = "seat"` in the `[[can]]` sections.

**Cluster.** The `can.encoder` module sends bus signals as periodic frames using a TOML
frame definition. The RX8 one is built in (`definition = "rx8"`). To adjust scales or
bits, run `loom can-def rx8 > rx8.toml`, edit the file and point `definition` at it.
Values marked CALIBRATE in that file are guesses that need checking on the real cluster.

**RX8 cluster wiring.** Pins starting with 1 are on the small connector, pins starting
with 2 on the large one.

| Pin | Connect to |
|---|---|
| 1C | +12 V (battery) |
| 1G | +12 V (ignition), required as well as 1C |
| 1E | ground, shared with the CAN adapter |
| 1J | CAN-H |
| 1L | CAN-L |
| 2K | ground: turns the airbag light off (it is hardwired, not on CAN) |

Pin layout, as drawn in Mazda's wiring diagram (checked against a real connector), with
the latch on top:

```
Small connector (1)              Large connector (2)

     ┌─── latch ────┐                    ┌─────── latch ────────┐
┌────┴──────────────┴─────┐ ┌────────────┴──────────────────────┴────────────┐
│ 1K  1I  1G  1E  1C  1A  │ │ 2W  2U  2S  2Q  2O  2M  2K  2I  2G  2E  2C  2A │
│ 1L  1J  1H  1F  1D  1B  │ │ 2X  2V  2T  2R  2P  2N  2L  2J  2H  2F  2D  2B │
└─────────────────────────┘ └────────────────────────────────────────────────┘
```

The bus runs at 500 kbit/s and needs a 120 Ω terminator at each end (about 60 Ω between
CAN-H and CAN-L with the power off).

On the real cluster:
- RPM, speed and these lights are driven over CAN and verified: battery, check engine,
  oil level, coolant level, DSC OFF, ABS, brake, power steering, cruise main and
  cruise active. Traction control (solid or flashing) only lights while DSC OFF is
  also set, so loom leaves it off. There is no overheat light.
- Coolant temperature is calibrated: the needle sits in the middle from 75 to 104 °C.
- The oil pressure needle only has "L" and "normal", and games don't report oil
  pressure, so it shows normal while the engine runs.
- The speedo is within about 1 km/h of the game.
- The fuel gauge isn't on CAN. It is most likely read from the tank sender pins.

**CAN adapter.** A CANable 2.0 works well with Elmue's
[CANable 2.5 firmware](https://github.com/Elmue/CANable-2.5-firmware-Slcan-and-Candlelight)
in candleLight mode. It uses the standard `gs_usb` driver, so no setup beyond the NixOS
module is needed. It also reports missing ACKs and bus errors, and its green LED only
blinks for frames that were acknowledged. The beta candleLight build offered for the
CANable 2.0 on canable.io hides bus errors.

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

DIY controller boards (pedals, shifter, handbrake, button boxes): board frames →
`diy.board` → generic inputs (`pedals.analog0`) → routes (`input.throttle.raw`) →
`input.calibrate` → `input.<axis>` (0..1) → `uinput.joystick` → games.

**Board protocol.** Up to 16 boards, each with a number `n` (0–15) set in its firmware.
500 kbit/s, 11-bit IDs, little-endian:

| ID | Direction | Bytes | Content | Rate |
|---|---|---|---|---|
| 0x080+n | board → loom | 2 | digital inputs 0–15: input i = bit i%8 of byte i/8 | on change + 50 Hz (heartbeat) |
| 0x090+n | board → loom | 8 | analog 0–3, signed 16-bit | 100–250 Hz |
| 0x0A0+n | board → loom | 8 | analog 4–7, signed 16-bit | 100–250 Hz |
| 0x0C0+n | loom → board | 8 | outputs 0–15 in bytes 0–1 (same bit order), rest 0 | 20 Hz |

A board skips analog frames it has no sensors for, and stops one when a sensor fails.
It turns its outputs off after 500 ms without an output frame. At 250 Hz a board uses
about 14% of a 500 kbit/s bus, so 3–4 boards share one bus comfortably next to the RX8
cluster. A board on USB shows up as its own gs_usb CAN adapter; give it its own `[[can]]`
port.

**In loom**, one `diy.board` module per board:

```toml
[[module]]
type = "diy.board"
name = "pedals"
[module.options]
number = 0             # set in the board's firmware
name = "pedals"        # signal prefix
can = "rig"
# digital_timeout = "100ms", analog_timeout = "50ms", outputs = true,
# output_period = "50ms", stale = "1s" (an output signal older than this is sent as off)
```

It publishes `pedals.analog0`–`7`, `pedals.digital0`–`15`, `pedals.digital` (all sixteen
as one integer) and `pedals.online` (1 while the digital heartbeat arrives), and sends
`pedals.output0`–`15`. Routes give them meaning, for example:

| Route | Expression | Options |
|---|---|---|
| `input.throttle.raw` | `pedals.analog0` | max age 100 ms |
| `input.shifter.gear` | `shifter.digital == 5 ? 1 : shifter.digital == 6 ? 2 : shifter.digital == 9 ? -1 : 0` | settle 30 ms |
| `shifter.output0` | `car.light.shift` | |

Any other frame layout still works with `can.decoder` and your own definition file.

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
- `sdk`, `sdk/sdktest`, `sdk/pluginpb`: the public plugin API, test host and wire
  protocol. `internal/plugin` discovers plugins and proxies their modules to the bus
  and CAN ports.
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

## Contributing

Pull requests are closed. For bugs and ideas, please [open an issue](https://github.com/loom-racing/loom/issues).

## Licence

[MIT](LICENSE). The bundled Alpine.js and htmx have their own, in
[`internal/web/static/vendor/LICENSES.txt`](internal/web/static/vendor/LICENSES.txt).
