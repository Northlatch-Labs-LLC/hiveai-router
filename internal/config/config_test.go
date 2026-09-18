package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func setHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(EnvHome, dir)
	return dir
}

func TestLoadMissingYieldsDefaults(t *testing.T) {
	setHome(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != DefaultPort || cfg.Server.Bind != "127.0.0.1" {
		t.Fatalf("server defaults wrong: %+v", cfg.Server)
	}
	if cfg.Policy.MaxRetries != 4 || cfg.Policy.CooldownSeconds != 30 {
		t.Fatalf("policy defaults wrong: %+v", cfg.Policy)
	}
	if len(cfg.Providers) != 0 || len(cfg.Keys) != 0 {
		t.Fatal("fresh config must be empty")
	}
}

func TestCorruptJSONIsFatal(t *testing.T) {
	dir := setHome(t)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"providers": `), 0o600)
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "valid JSON") {
		t.Fatalf("corrupt file must fail loudly: %v", err)
	}
}

func validCfg() Config {
	c := Default()
	c.Providers["nvidia"] = Provider{
		BaseURL: "https://integrate.api.nvidia.com/v1",
		Accounts: []Account{{Name: "main", APIKey: "nvapi-1"}},
		Models:  []string{"z-ai/glm-5.3-flash"},
	}
	c.Providers["backup"] = Provider{
		BaseURL:  "http://127.0.0.1:9/v1",
		Accounts: []Account{{APIKey: "bk"}},
	}
	c.Routing["z-ai/glm-5.3-flash"] = []string{"nvidia", "backup"}
	c.Keys["sk-hiveai-test-1"] = ClientKey{Name: "hive office", AllowModels: []string{"z-ai/glm-5.3-flash"}}
	return c
}

func TestRoundTripAndFileMode(t *testing.T) {
	dir := setHome(t)
	cfg := validCfg()
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Keys) != 1 || len(loaded.Providers) != 2 {
		t.Fatalf("round trip lost data: %+v", loaded)
	}
	if loaded.Routing["z-ai/glm-5.3-flash"][0] != "nvidia" {
		t.Fatal("routing lost")
	}
	info, _ := os.Stat(filepath.Join(dir, "config.json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %o", info.Mode().Perm())
	}
	hinfo, _ := os.Stat(dir)
	if hinfo.Mode().Perm() != 0o700 {
		t.Fatalf("home mode = %o", hinfo.Mode().Perm())
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"non-loopback bind", func(c *Config) { c.Server.Bind = "0.0.0.0" }, "allow_remote"},
		{"bad provider name", func(c *Config) { c.Providers["Bad Name"] = c.Providers["nvidia"] }, "lowercase"},
		{"bad base_url", func(c *Config) {
			p := c.Providers["nvidia"]
			p.BaseURL = "ftp://x"
			c.Providers["nvidia"] = p
		}, "http(s)"},
		{"no accounts", func(c *Config) {
			p := c.Providers["nvidia"]
			p.Accounts = []Account{{APIKey: "x", Disabled: true}}
			c.Providers["nvidia"] = p
		}, "no enabled accounts"},
		{"account missing key", func(c *Config) {
			p := c.Providers["nvidia"]
			p.Accounts = []Account{{Name: "empty"}}
			c.Providers["nvidia"] = p
		}, "api_key or api_key_file"},
		{"routing unknown provider", func(c *Config) {
			c.Routing["some-model"] = []string{"ghost"}
		}, "unknown provider"},
		{"bad model in routing", func(c *Config) {
			c.Routing["bad model!"] = []string{"nvidia"}
		}, "not a valid model id"},
		{"bad model in allowlist", func(c *Config) {
			p := c.Providers["nvidia"]
			p.Models = []string{"no spaces allowed"}
			c.Providers["nvidia"] = p
		}, "invalid model id"},
		{"port out of range", func(c *Config) { c.Server.Port = 99999 }, "out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validCfg()
			tc.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestEnvOverrides(t *testing.T) {
	setHome(t)
	t.Setenv(EnvPort, "9999")
	t.Setenv(EnvBind, "127.0.0.2")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 9999 {
		t.Fatal("HIVEAI_PORT ignored")
	}
	if cfg.Server.Bind != "127.0.0.2" {
		t.Fatal("HIVEAI_BIND ignored")
	}
	// 127.0.0.2 is still loopback, so validation passes.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("loopback bind rejected: %v", err)
	}
}

func TestAccountKeyFileResolution(t *testing.T) {
	dir := setHome(t)
	keyFile := filepath.Join(dir, "k")
	os.WriteFile(keyFile, []byte(" file-key-7 \n"), 0o600)
	a := Account{APIKeyFile: keyFile}
	k, err := a.ResolveAPIKey()
	if err != nil || k != "file-key-7" {
		t.Fatalf("key = %q err = %v", k, err)
	}
	a2 := Account{APIKeyFile: filepath.Join(dir, "missing")}
	if _, err := a2.ResolveAPIKey(); err == nil {
		t.Fatal("missing key file must fail")
	}
}

func TestManagerUpdateAndClone(t *testing.T) {
	dir := setHome(t)
	vc := validCfg()
	vc.Save()
	m, err := NewManager(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Update(func(c *Config) error {
		c.Keys["sk-hiveai-live-2"] = ClientKey{Name: "second client"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(m.Get().Keys) != 2 {
		t.Fatal("update lost keys")
	}
	// Snapshot mutation must not leak.
	snap := m.Get()
	snap.Providers["nvidia"].Accounts[0].APIKey = "leaked"
	if m.Get().Providers["nvidia"].Accounts[0].APIKey == "leaked" {
		t.Fatal("clone leaked")
	}
	// Invalid update aborts without writing.
	if err := m.Update(func(c *Config) error {
		c.Providers["oops"] = Provider{BaseURL: "not a url", Accounts: []Account{{APIKey: "x"}}}
		return nil
	}); err == nil {
		t.Fatal("invalid update must fail")
	}
	if _, ok := m.Get().Providers["oops"]; ok {
		t.Fatal("invalid update persisted")
	}
}

func TestManagerConcurrentUpdates(t *testing.T) {
	dir := setHome(t)
	vc := validCfg()
	vc.Save()
	m, _ := NewManager(filepath.Join(dir, "config.json"))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m.Update(func(c *Config) error {
				c.Routing["model-x"] = []string{"nvidia"}
				return nil
			})
		}(i)
	}
	wg.Wait()
	if m.Get().Routing["model-x"][0] != "nvidia" {
		t.Fatal("concurrent update lost writes")
	}
}

func TestLoopbackForms(t *testing.T) {
	for _, ok := range []string{"", "127.0.0.1", "localhost", "::1", "[::1]:20129"} {
		c := Default()
		c.Server.Bind = ok
		if err := c.Validate(); err != nil {
			t.Fatalf("bind %q should pass: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0", ":20129", "10.0.0.4"} {
		c := Default()
		c.Server.Bind = bad
		if err := c.Validate(); err == nil {
			t.Fatalf("bind %q should be rejected", bad)
		}
	}
}
