// Package launcher implements `loom run -- %command%`: detect which game
// Steam is starting, tell the daemon, run the game and pass its exit code on.
package launcher

import (
	"path/filepath"
	"strings"
)

// Game is a known game.
type Game struct {
	ID         string // stable id used in config and signals, e.g. "beamng"
	Name       string
	SteamAppID string
	Exes       []string // executable basenames, matched case-insensitively
}

var Known = []Game{
	{ID: "ac", Name: "Assetto Corsa", SteamAppID: "244210",
		Exes: []string{"acs.exe", "acs_x86.exe", "AssettoCorsa.exe"}},
	{ID: "beamng", Name: "BeamNG.drive", SteamAppID: "284160",
		Exes: []string{"BeamNG.drive.x64.exe", "BeamNG.drive.exe", "BinLinux/BeamNG.drive.x64"}},
}

// Unknown is reported for commands we can't identify; the daemon still sees
// the session start/stop.
var Unknown = Game{ID: "unknown", Name: "Unknown game"}

// Detect identifies the game from Steam's environment (SteamAppId, which
// Steam sets for %command%) and falls back to executable names in argv
// (Proton passes the Windows exe path as an argument).
func Detect(getenv func(string) string, args []string) Game {
	for _, key := range []string{"SteamAppId", "SteamGameId", "STEAM_COMPAT_APP_ID"} {
		if id := getenv(key); id != "" {
			for _, g := range Known {
				if g.SteamAppID == id {
					return g
				}
			}
		}
	}
	for _, arg := range args {
		norm := strings.ToLower(filepath.ToSlash(strings.ReplaceAll(arg, `\`, "/")))
		for _, g := range Known {
			for _, exe := range g.Exes {
				e := strings.ToLower(exe)
				if norm == e || strings.HasSuffix(norm, "/"+e) {
					return g
				}
			}
		}
	}
	return Unknown
}
