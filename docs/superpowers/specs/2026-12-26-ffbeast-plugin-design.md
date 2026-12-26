# FFBeast wheel plugin and plugin pages

Status: approved 2026-12-26

## Why

The FFBeast wheel can only be configured with a Windows app, and feeling a change
means starting a game. Loom should do both from its own UI on Linux.

## Goals

- Configure the wheel from a page in loom: everything on the Windows app's Effects,
  Periphery and Controller tabs.
- Feel a change right away, with test forces that take the same path as a game's.
- Let any loom plugin add a page by registering a normal Go `http.Handler`.

## Not included

- Licence activation and firmware flashing (DFU mode). The licence report, which holds
  the device's key, is never read, logged or shown.
- Switching presets when a game starts. Presets are chosen by hand, but are stored so
  this can be added later.
- Flight controls, or more than one wheel per module.

## What would make this a failure

- The wheel moves hard or keeps pushing when nobody expects it.
- The page shows a value that isn't what the wheel is using.
- A broken plugin page breaks loom's own pages.

## Approaches

- **A. The plugin serves its own page through loom (chosen).** Fits a dial, a graph, a
  pin grid and test buttons. Each plugin writes its own page, using loom's styles.
- **B. The plugin declares settings and loom draws a form.** Less work per plugin, but
  the live and test parts would need special support in loom.
- **Browser talks to the wheel (WebHID).** Rejected: Chromium-based browsers only, and
  it bypasses loom.

Decided by Michał: A, the plugin registers its own handler or mux, presets are picked by
hand. Everything else below is a proposal.

## Part 1: pages for plugins (loom repo)

A module registers its handler from `Run`:

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /{$}", w.page)
mux.HandleFunc("POST /settings", w.set)
mux.Handle("GET /static/", http.FileServerFS(static))
err := h.ServePage(sdk.Page{Title: "Wheel", Handler: mux})
```

- **Address:** `/m/<module name>/`. Loom strips this prefix, so the mux sees `/`. It is
  also sent as `X-Forwarded-Prefix`. Pages use relative links.
- **Transport:** the SDK serves the handler on a unix socket in a private directory
  (mode 0700) and tells loom its path. Loom forwards requests with
  `httputil.ReverseProxy`, so streaming works and other languages can do the same.
- **Layout:** a response with the header `Loom-Layout: page` (set by `sdk.UseLayout(w)`)
  is placed inside loom's normal page with the menu. Anything else, such as JSON,
  scripts or partial HTML, passes through unchanged.
- **Menu:** a "Devices" group lists the pages of configured modules. While a module is
  stopped or restarting, its page shows that and the last error, then reloads when
  the module is back.
- **Security:** plugin pages sit behind loom's existing localhost and cross-origin
  checks. Plugins are trusted programs; their scripts run on the same origin as loom.
- **Styles:** the shared classes (`card`, `btn`, `input`, ...) become a documented part
  of the SDK and are always compiled in. Other styling is the plugin's own CSS.
- **Compatibility:** protocol changes only add fields. Loom announces page support in
  `Start`. On an older loom, `ServePage` returns `sdk.ErrUnsupported`. Existing plugins
  keep working unchanged.
- **Tests and docs:** `sdktest.Host` can call a module's page. The example plugin,
  README and `loom-plugin-template` get a small page.

## Part 2: the plugin (new repo, `loom-plugin-ffbeast`)

Module type `ffbeast.wheel`, written in Go without cgo.

| Part | Does |
|---|---|
| `protocol` | encodes and decodes reports, no I/O |
| `device` | finds the wheel (045b:59d7), reads, writes, reconnects |
| `ffb` | test forces through evdev |
| `presets` | stores presets |
| `page` | handler, templates, JavaScript |

**Protocol.** Follows FFBeast's published C++ API plus the fields added in RC.26.1.1
(dynamic dampening), as documented by the MIT-licensed WebHID port. Vendor HID interface:
settings are read as feature reports 0x21, 0x22, 0xA1 and 0xA2, and written one field at
a time in report 0xA3. FFBeast's own files have no licence, so none are copied.

**The wheel's values are the truth.** After every write the plugin reads the settings back
and shows what the wheel reports. A value it didn't accept is marked as rejected.

**Firmware versions.** Settings can be changed on RC.26.1.x. On any other version the page
is read-only until the user confirms, because layouts may differ.

**Unplugged wheel.** The page says so and reconnects by itself. The module keeps running.

**Signals.** `wheel.connected`, `wheel.angle` (degrees) and `wheel.torque` (-1..1), at most
100 times a second. The page gets live values, settings and buttons from the plugin's own stream.

### Page

```
Wheel   ● connected   RC.26.1.1        Preset [ Drift v ] [Load] [Save as] [Delete]
┌ Live ───────────────┐ ┌ Test forces ─────────────────────────────────────────────┐
│   dial  -7.6°       │ │ Strength [===------] 10%                                 │
│   torque graph      │ │ [Push left] [Push right] [Spring] [Vibration] [Damping]  │
│   [Reset center]    │ │ [            STOP            ]                           │
└─────────────────────┘ └──────────────────────────────────────────────────────────┘
[ Effects ] [ Inputs ] [ Motor ]
  Rotation 900°   Total strength 100%   Spring 0%   Damping 5%   Soft stop ...
────────────────────────────────────────────────────────────────────────────────────
2 changes not saved to the wheel                  [Undo]  [Save and reboot wheel]
```

- **Effects:** rotation, total strength, integrated spring, static and dynamic damping,
  soft stop (strength, range, damping), game force strengths (constant, periodic,
  spring), invert constant force.
- **Inputs:** 10 pin modes, 32 button modes, SPI settings, reset button on Z0, three
  analog axes. Buttons light up when pressed.
- **Motor:** forces on/off, power limit, braking limit, encoder CPR and direction, force
  direction, pole pairs, P and I gain, current sense gain, calibration strength and
  speed, position smoothing, speed buffer, debug forces. Everything here except the power
  limit is locked until the user presses "Edit motor setup".

Changes are sent when a control is released, not while dragging. Limits match the Windows
app; the plugin checks them as well as the page. Settings that need a reboot are marked.

**Save and reboot.** Changes work immediately but are lost at power-off until saved, and
saving reboots the wheel. On startup the motor moves slightly and the current position
becomes the centre, so the page first asks the user to centre the wheel and let go.

The wheel doesn't say whether its settings are saved. The plugin counts changes against
the values it read when the wheel last connected, and Undo returns to those. If the module
restarts while there are unsaved changes, that count starts again.

With several tabs open, each one shows changes made in the others.

**Presets.** A preset holds the Effects settings only, because motor and pin settings
belong to the hardware. Loading one applies it live, without a reboot. Presets are TOML
files in `$XDG_CONFIG_HOME/loom/ffbeast/`.

### Test forces

Sent through evdev, like a game's, so game force strengths and the power limit apply.

- One test at a time. Strength starts at 10% and is limited to 30%
  (`max_test_force` in the module's options).
- A push lasts up to 2 s and other tests up to 15 s. That limit is part of the effect, so
  it ends even if the plugin crashes.
- A test stops on STOP, Escape, leaving or hiding the page, 1.5 s without contact from
  the page, a settings change, or the module stopping.
- Tests refuse to start when a loom game session is running or forces are off.
  Loom already publishes `session.active` for this. It only knows games started through
  loom, so the page also says to close any other game first.

## Checking it

- Unit tests for encoding, using reports captured from the real wheel, and for limits,
  presets and test timeouts, using a fake wheel.
- Loom tests for forwarding, layout, streaming, restarts and older plugins.
- On the real wheel, automatically: reading all settings, and changing then restoring a
  harmless one (spring strength at a time when no force is active).
- On the real wheel, only with the user present and ready: test forces, power limit and
  motor changes, saving and rebooting.

## Left to the builder

Names inside packages, exact page styling, graph drawing, and the order of the work, except
that Part 1 comes first.
