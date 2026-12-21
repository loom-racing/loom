package launcher

import "testing"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"steam app id", map[string]string{"SteamAppId": "244210"}, []string{"whatever"}, "ac"},
		{"proton argv", nil, []string{
			"/home/u/.steam/steamapps/common/Proton 9.0/proton", "waitforexitandrun",
			"/home/u/.steam/steamapps/common/assettocorsa/AssettoCorsa.exe"}, "ac"},
		{"windows path, case", nil, []string{`Z:\Games\BeamNG\Bin64\beamng.drive.x64.exe`}, "beamng"},
		{"native beamng", nil, []string{"/opt/beamng/BinLinux/BeamNG.drive.x64"}, "beamng"},
		{"unknown app id falls back to argv", map[string]string{"SteamAppId": "1"}, []string{"/x/acs.exe"}, "ac"},
		{"nothing", nil, []string{"/usr/bin/true"}, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Detect(env(c.env), c.args).ID; got != c.want {
				t.Fatalf("Detect = %q, want %q", got, c.want)
			}
		})
	}
}
