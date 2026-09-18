package router

import (
	"path/filepath"
	"testing"

	"github.com/weir-social/hiveai-router/internal/config"
)

func newRouter(t *testing.T, mutate func(*config.Config)) (*Router, *config.Manager) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.EnvHome, dir)
	base := func() *config.Config {
		c := config.Default()
		c.Providers["tier1"] = config.Provider{
			BaseURL:  "http://127.0.0.1:1/v1",
			Accounts: []config.Account{{Name: "a1", APIKey: "k1"}, {Name: "a2", APIKey: "k2"}},
			Models:   []string{"model-a"},
		}
		c.Providers["tier2"] = config.Provider{
			BaseURL:  "http://127.0.0.1:2/v1",
			Accounts: []config.Account{{Name: "b1", APIKey: "k3"}},
			Models:   []string{"model-a", "model-b"},
		}
		c.Providers["wildcard"] = config.Provider{
			BaseURL:  "http://127.0.0.1:3/v1",
			Accounts: []config.Account{{Name: "w1", APIKey: "k4"}},
		}
		c.Routing["model-a"] = []string{"tier1", "tier2"}
		c.Keys["sk-live-1"] = config.ClientKey{Name: "hive", AllowModels: []string{"model-a"}}
		c.Keys["sk-live-2"] = config.ClientKey{Name: "anything goes"}
		c.Keys["sk-live-3"] = config.ClientKey{Name: "off", Disabled: true}
		return &c
	}
	cfg := base()
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.Save(); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	m, err := config.NewManager(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	return New(m), m
}

func targets(rs []Target) string {
	out := ""
	for _, t := range rs {
		out += t.Provider + "/" + t.Account.Name + " "
	}
	return out
}

func TestCandidatesFollowRoutingChain(t *testing.T) {
	r, _ := newRouter(t, nil)
	got := r.Candidates("model-a", 10)
	want := "tier1/a1 tier1/a2 tier2/b1 "
	if targets(got) != want {
		t.Fatalf("candidates = %q, want %q", targets(got), want)
	}
}

func TestCandidatesByAllowlistAndWildcard(t *testing.T) {
	r, _ := newRouter(t, nil)
	// model-b: not in routing; allowlist match tier2, then wildcard.
	got := targets(r.Candidates("model-b", 10))
	if got != "tier2/b1 wildcard/w1 " {
		t.Fatalf("model-b = %q", got)
	}
	// unknown model: only the wildcard provider.
	if got := targets(r.Candidates("model-z", 10)); got != "wildcard/w1 " {
		t.Fatalf("model-z = %q", got)
	}
}

func TestRoundRobinRotation(t *testing.T) {
	r, _ := newRouter(t, nil)
	first := targets(r.Candidates("model-a", 10))
	r.Bump("tier1")
	second := targets(r.Candidates("model-a", 10))
	if first == second {
		t.Fatalf("rotation did not change order: %q", first)
	}
	if second != "tier1/a2 tier1/a1 tier2/b1 " {
		t.Fatalf("rotated = %q", second)
	}
}

func TestCooldownSinksThenRecovers(t *testing.T) {
	r, _ := newRouter(t, nil)
	r.MarkFailure("tier1", "a1")
	got := targets(r.Candidates("model-a", 10))
	// a1 is cooling: it sinks below a2 but stays available as the last
	// resort within the provider; tier2 follows.
	if got != "tier1/a2 tier1/a1 tier2/b1 " {
		t.Fatalf("cooldown order = %q", got)
	}
	// MarkSuccess clears the cooldown and the order restores.
	r.MarkSuccess("tier1", "a1")
	if got := targets(r.Candidates("model-a", 10)); got != "tier1/a1 tier1/a2 tier2/b1 " {
		t.Fatalf("after success = %q", got)
	}
}

func TestCooldownWholeProvider(t *testing.T) {
	r, _ := newRouter(t, nil)
	r.MarkFailure("tier1", "")
	// Both accounts cooling: they keep rotation order but remain
	// available — the router never runs out of candidates — then
	// tier2.
	if got := targets(r.Candidates("model-a", 10)); got != "tier1/a1 tier1/a2 tier2/b1 " {
		t.Fatalf("provider cooldown = %q", got)
	}
}

func TestDisabledSkipped(t *testing.T) {
	r, m := newRouter(t, nil)
	// model-a has an explicit chain [tier1, tier2]: disabled members
	// drop out, the rest of the chain still serves.
	m.Update(func(c *config.Config) error {
		p := c.Providers["tier1"]
		p.Disabled = true
		c.Providers["tier1"] = p
		return nil
	})
	if got := targets(r.Candidates("model-a", 10)); got != "tier2/b1 " {
		t.Fatalf("chain after disable = %q", got)
	}
	// Every chain member disabled: an explicit chain is authoritative,
	// so the model has no candidates at all.
	m.Update(func(c *config.Config) error {
		p := c.Providers["tier2"]
		p.Disabled = true
		c.Providers["tier2"] = p
		return nil
	})
	if got := r.Candidates("model-a", 10); len(got) != 0 {
		t.Fatalf("fully disabled chain must yield no candidates, got %q", targets(got))
	}
	// A model WITHOUT a routing chain still falls to allowlist+wildcard.
	if got := targets(r.Candidates("model-z", 10)); got != "wildcard/w1 " {
		t.Fatalf("wildcard = %q", got)
	}
}

func TestMaxRetriesCap(t *testing.T) {
	r, _ := newRouter(t, nil)
	if got := len(r.Candidates("model-a", 2)); got != 2 {
		t.Fatalf("cap = %d", got)
	}
	// Default policy cap 4, but model-a has 3 live candidates — the
	// cap bounds attempts, availability bounds reality.
	if got := len(r.Candidates("model-a", 0)); got != 3 {
		t.Fatalf("default policy cap = %d", got)
	}
}

func TestAuthorizeKey(t *testing.T) {
	r, _ := newRouter(t, nil)
	if err := r.AuthorizeKey("sk-live-1", "model-a"); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
	if err := r.AuthorizeKey("sk-live-1", "model-b"); err == nil {
		t.Fatal("allowlist must block model-b")
	}
	if err := r.AuthorizeKey("sk-live-2", "model-b"); err != nil {
		t.Fatalf("unrestricted key rejected: %v", err)
	}
	if err := r.AuthorizeKey("sk-live-3", "model-a"); err == nil {
		t.Fatal("disabled key accepted")
	}
	if err := r.AuthorizeKey("bogus", "model-a"); err == nil {
		t.Fatal("unknown key accepted")
	}
	// Empty model skips the allowlist (model listing path).
	if err := r.AuthorizeKey("sk-live-1", ""); err != nil {
		t.Fatalf("listing rejected: %v", err)
	}
}

func TestRoutedModels(t *testing.T) {
	r, _ := newRouter(t, nil)
	got := r.RoutedModels()
	// model-a (routing + allowlists), model-b (allowlist): both, sorted.
	if len(got) != 2 || got[0] != "model-a" || got[1] != "model-b" {
		t.Fatalf("routed models = %v", got)
	}
}

func TestConfigEditsApplyWithoutRestart(t *testing.T) {
	r, m := newRouter(t, nil)
	m.Update(func(c *config.Config) error {
		c.Routing["model-a"] = []string{"tier2", "tier1"}
		return nil
	})
	if got := targets(r.Candidates("model-a", 10)); got != "tier2/b1 tier1/a1 tier1/a2 " {
		t.Fatalf("chain edit not live: %q", got)
	}
}
