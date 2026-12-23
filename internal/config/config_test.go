package config

import "testing"

func TestDefaultConfigParses(t *testing.T) {
	c, err := Parse(DefaultTOML(), "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Web.Listen != "127.0.0.1:8420" || len(c.Modules) != 6 || len(c.CAN) != 1 {
		t.Fatalf("unexpected default config: %+v", c)
	}
	var opts struct{ Listen string }
	if err := c.DecodeOptions(c.Modules[0], &opts); err != nil {
		t.Fatal(err)
	}
	if opts.Listen != "127.0.0.1:4444" {
		t.Fatalf("options = %+v", opts)
	}
}

func TestModuleDefaultsAndValidation(t *testing.T) {
	c, err := Parse(`
[[module]]
type = "a"
enabled = false
[[module]]
type = "b"
`, "x.toml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Modules[0].Name != "a" || c.Modules[0].IsEnabled() || !c.Modules[1].IsEnabled() {
		t.Fatalf("modules = %+v", c.Modules)
	}

	if _, err := Parse("[[module]]\nname=\"x\"\n", ""); err == nil {
		t.Fatal("module without type accepted")
	}
	if _, err := Parse("[[module]]\ntype=\"a\"\n[[module]]\ntype=\"a\"\n", ""); err == nil {
		t.Fatal("duplicate module name accepted")
	}
}

func TestModuleWithoutOptionsKeepsDefaults(t *testing.T) {
	c, err := Parse("[[module]]\ntype = \"a\"\n", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := struct{ Listen string }{Listen: "default"}
	if err := c.DecodeOptions(c.Modules[0], &opts); err != nil {
		t.Fatal(err)
	}
	if opts.Listen != "default" {
		t.Fatalf("Listen = %q, want default kept", opts.Listen)
	}
}

// Every module in the default config must build with its options.
func TestDefaultModulesDecode(t *testing.T) {
	c, err := Parse(DefaultTOML(), "")
	if err != nil {
		t.Fatal(err)
	}
	var j struct {
		Axis   []map[string]any `toml:"axis"`
		Button []map[string]any `toml:"button"`
	}
	if err := c.DecodeOptions(c.Modules[5], &j); err != nil {
		t.Fatal(err)
	}
	if len(j.Axis) != 4 || len(j.Button) != 11 {
		t.Fatalf("joystick options %+v", j)
	}
}

func TestPluginPaths(t *testing.T) {
	t.Setenv("HOME", "/home/someone")
	c, err := Parse("[[plugin]]\npath = \"bin/loom-a\"\n[[plugin]]\npath = \"~/loom-b\"\n[[plugin]]\npath = \"/opt/loom-c\"\n", "/etc/loom/config.toml")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/etc/loom/bin/loom-a", "/home/someone/loom-b", "/opt/loom-c"}
	for i, p := range c.Plugins {
		if p.Path != want[i] {
			t.Errorf("plugin %d: %s, want %s", i, p.Path, want[i])
		}
	}
	if _, err := Parse("[[plugin]]\n", ""); err == nil {
		t.Error("plugin without path accepted")
	}
}
