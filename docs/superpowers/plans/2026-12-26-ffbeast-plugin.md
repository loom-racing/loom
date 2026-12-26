# FFBeast wheel plugin Implementation Plan

> **For agentic workers:** use superpowers:executing-plans to implement this plan task by task.

**Goal:** Configure and test the FFBeast wheel from a page in loom.

**Architecture:** Plugin modules register an `http.Handler`; the SDK serves it on a private
unix socket and loom proxies `/m/<module>/` to it. The wheel plugin is a new repo with a
table-driven HID protocol, an evdev force tester and one page.

**Tech Stack:** Go 1.27, go-plugin/gRPC, html + Alpine.js, hidraw, evdev. No cgo.

**Spec:** `docs/superpowers/specs/2026-12-26-ffbeast-plugin-design.md`

## Global Constraints

- The plugin registers its own handler or mux: `h.ServePage(sdk.Page{Title, Handler})`.
- Presets are picked by hand and hold Effects settings only.
- Never read feature report 0x25 (licence). No DFU, no activation.
- Test strength default 10%, cap 30%. Push up to 2 s, other tests up to 15 s, 1.5 s lease.
- Writes only on RC.26.1.x unless confirmed.
- Real wheel without the user present: reads, plus changing and restoring spring strength.
  No forces, motor changes, saves or reboots.
- Protocol changes are additive; existing plugins keep working.

## Review Focus

- Module name with spaces or a slash: its page still opens (web test).
- Plugin crashes while its page is open: loom shows a status page, then recovers (web test).
- Wheel unplugged during a write or test: clear error, no hang (wheel test).
- Preset edited by hand with an out-of-range value: rejected before any write (preset test).
- A second tab keeps a test alive after its own tab closed: must not happen (tester test).

### Task 1: SDK and protocol (loom)

**Files:** `sdk/pluginpb/plugin.proto`, `sdk/page.go`, `sdk/server.go`, `sdk/sdktest/sdktest.go`, `internal/plugin/module.go`, `internal/module/module.go`

**Produces:** `sdk.Page{Title string; Handler http.Handler}`, `Host.ServePage(Page) error`,
`sdk.UseLayout(http.ResponseWriter)`, `sdk.LayoutHeader = "Loom-Layout"`, `sdk.ErrUnsupported`,
`(*sdktest.Host).Page() http.Handler`, `module.Env.ServePage func(title, socket string)`;
proto `Start.pages = 4`, `ModuleMessage.serve_page = 7 {request, title, socket}`.

- [ ] Test: a host without `pages` gets `ErrUnsupported`; a module's page answers over its socket; the socket directory is 0700 and gone after the module stops.
- [ ] Implement, regenerate protobuf, `go test ./...`

### Task 2: loom's page proxy

**Files:** `internal/daemon/{daemon,runtime}.go`, `internal/web/pages.go`, `internal/web/pages_test.go`, `internal/web/templates/{layout,module}.html`, `internal/web/styles/input.css`, `examples/plugin/*`, `README.md`

**Produces:** `ModuleState.PageTitle, PageSocket string`; route `/m/{module}/`.

- [ ] Test with a real daemon and the example plugin: layout wrapping, raw JSON passthrough, streaming, prefix stripping, menu entry, foreign Host rejected, odd module names, crash then recovery.
- [ ] Implement, regenerate CSS, `go test ./...`

### Task 3: wheel protocol and device (`~/Projekty/loom-plugin-ffbeast`)

**Files:** `internal/protocol`, `internal/device`

**Produces:** `protocol.Fields []Field`, `Lookup(key)`, `Decode(reports) (Settings, error)`,
`EncodeSetting(Field, index, value) ([]byte, error)`, `Command(byte) []byte`,
`ParseState([]byte) (State, bool)`; `Settings` is `map[string][]int`.

- [ ] Test against the reports captured from the wheel: 900°, power 50, CPR 32000, 15 pole pairs, pins 1-4 buttons; limits; exact bytes for motion range and signed directions.
- [ ] Implement.

### Task 4: tester and presets

**Files:** `internal/ffb`, `internal/presets`

- [ ] Test: effect struct bytes, cap, lengths, lease expiry, wrong id doesn't renew; preset round trip, odd names, out-of-range rejection.
- [ ] Implement.

### Task 5: module and page

**Files:** `main.go`, `wheel.go`, `page.go`, `static/`, `flake.nix`, `README.md`

- [ ] Test with a fake wheel: read-back, rejected value, undo, motor lock, firmware gate, session blocks tests, a settings change stops a test, unplugging, reconnecting.
- [ ] Implement the page and look at it in a browser.

### Task 6: check on the real wheel, then docs and template

- [ ] Run loom with the plugin: read all settings, live angle; change and restore spring strength.
- [ ] Update `loom-plugin-template` with a small page.
- [ ] Forces, motor changes and save/reboot: with the user.
