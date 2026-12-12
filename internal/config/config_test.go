package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func valid() *Configuration {
	c := Default()
	c.TokenID = "abc"
	c.Token = strings.Repeat("x", 64)
	return c
}

func TestDefaultsValidate(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}
}

func TestValidateCatchesMistakes(t *testing.T) {
	cases := map[string]func(c *Configuration){
		"short token":      func(c *Configuration) { c.Token = "short" },
		"api port in pool": func(c *Configuration) { c.API.Port = c.Ports.Start + 1 },
		"inverted pool":    func(c *Configuration) { c.Ports.Start, c.Ports.End = 2000, 1000 },
		"bad quota mode":   func(c *Configuration) { c.System.QuotaMode = "zfs" },
		"bad trusted ip":   func(c *Configuration) { c.API.TrustedIPs = []string{"nope"} },
		"unknown engine":   func(c *Configuration) { c.Engines["oracle"] = EngineSpec{Enabled: true, Image: "x"} },
		"no engines enabled": func(c *Configuration) {
			for k, v := range c.Engines {
				v.Enabled = false
				c.Engines[k] = v
			}
		},
	}
	for name, mutate := range cases {
		c := valid()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

func TestResolveImage(t *testing.T) {
	c := valid()
	if img, err := c.ResolveImage(EngineRedis, ""); err != nil || img != c.Engines[EngineRedis].Image {
		t.Fatalf("default image: %q, %v", img, err)
	}
	allowed := c.Engines[EngineRedis].Allowed[0]
	if img, err := c.ResolveImage(EngineRedis, allowed); err != nil || img != allowed {
		t.Fatalf("allowed image: %q, %v", img, err)
	}
	if _, err := c.ResolveImage(EngineRedis, "evil/redis:latest"); err == nil {
		t.Fatal("an image outside the allow list must be refused")
	}
	spec := c.Engines[EngineMongoDB]
	spec.Enabled = false
	c.Engines[EngineMongoDB] = spec
	if _, err := c.ResolveImage(EngineMongoDB, ""); err == nil {
		t.Fatal("a disabled engine must be refused")
	}
}

func TestClampLimits(t *testing.T) {
	c := valid()
	c.Limits.Max = Limits{CPU: 400, Memory: 4096, Disk: 20480, Pids: 1024}
	l, err := c.ClampLimits(Limits{Memory: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if l.CPU != c.Limits.Default.CPU || l.Disk != c.Limits.Default.Disk || l.Memory != 1024 {
		t.Fatalf("defaults not applied: %+v", l)
	}
	if _, err := c.ClampLimits(Limits{Memory: 8192}); err == nil {
		t.Fatal("memory above the maximum must be refused")
	}
	if _, err := c.ClampLimits(Limits{CPU: -1}); err == nil {
		t.Fatal("negative limits must be refused")
	}
}

func TestWriteAndLoadRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yml")
	c := valid()
	c.Ports.PublicHost = "db.example.com"
	if err := c.Write(p); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config must be owner-only, got %v", st.Mode().Perm())
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.PublicHost() != "db.example.com" || got.Token != c.Token {
		t.Fatalf("round trip lost values: %+v", got.Ports)
	}
}
