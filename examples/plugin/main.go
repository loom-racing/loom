// Command loom-example is an example loom plugin. Copy it into a new
// repository to start your own (a seat, a dashboard, a wind fan...).
//
//	go build -o ~/.local/share/loom/plugins/loom-example ./examples/plugin
//
// Config:
//
//	[[module]]
//	type = "example.shift_light"
//	[module.options]
//	threshold = 6500
//	port = "rig"      # optional: also drive a CAN shift light
package main

import "github.com/loom-racing/loom/sdk"

func main() {
	sdk.Serve(sdk.Plugin{
		Name:    "example",
		Version: "0.1.0",
		Modules: []sdk.ModuleType{{
			Name:        "example.shift_light",
			Description: "Shift light from engine rpm, optionally over CAN",
			New:         newShiftLight,
		}},
	})
}
