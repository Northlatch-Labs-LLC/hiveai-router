// Package router is HiveAI Router's core: it turns a requested model
// into an ordered list of upstream attempts (provider accounts in
// fallback order, rotated round-robin within each provider), tracks
// account health cooldowns, and authorizes client keys.
package router

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/weir-social/hiveai-router/internal/config"
)

// Target is one upstream attempt candidate.
type Target struct {
	Provider string
	Account  config.Account
}

// Router owns routing state: health cooldowns and per-provider
// rotation counters. It reads config through the manager so config
// edits apply to the next request without restart.
type Router struct {
	Cfg *config.Manager

	mu       sync.Mutex
	cooldown map[string]time.Time // "provider/account" → healthy again at
	rr       map[string]uint64    // provider → rotation counter
}

// New builds a router over the config manager.
func New(cfg *config.Manager) *Router {
	return &Router{
		Cfg:      cfg,
		cooldown: map[string]time.Time{},
		rr:       map[string]uint64{},
	}
}

// Candidates returns the ordered attempt list for a model: the
// routing chain first (if defined), then any provider whose model
// allowlist contains it. Within a provider, enabled accounts rotate
// round-robin and unhealthy (cooling) accounts sink to the end; if
// every account is cooling, the freshest cooldown is still offered
// (a router must never run out of places to try). The list is capped
// at maxRetries attempts.
func (r *Router) Candidates(model string, maxRetries int) []Target {
	cfg := r.Cfg.Get()
	if maxRetries <= 0 {
		maxRetries = cfg.Policy.MaxRetries
		if maxRetries <= 0 {
			maxRetries = 4
		}
	}

	ordered := chainFor(cfg, model)

	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	var out []Target
	for _, pname := range ordered {
		p := cfg.Providers[pname]
		if p.Disabled {
			continue
		}
		accounts := rotate(p.Accounts, int(r.rr[pname]%1000000))
		var fresh, cooling []Target
		for _, a := range accounts {
			if a.Disabled {
				continue
			}
			t := Target{Provider: pname, Account: a}
			if until, ok := r.cooldown[pname+"/"+a.Name]; ok && now.Before(until) {
				cooling = append(cooling, t)
			} else {
				fresh = append(fresh, t)
			}
		}
		out = append(out, fresh...)
		out = append(out, cooling...)
	}
	if len(out) > maxRetries {
		out = out[:maxRetries]
	}
	return out
}

// chainFor resolves the provider order for a model: the explicit
// routing chain when present; otherwise providers whose Models list
// contains it; a provider with an empty Models list accepts any
// model, so it is appended as a wildcard tier.
func chainFor(cfg config.Config, model string) []string {
	if chain, ok := cfg.Routing[model]; ok && len(chain) > 0 {
		return chain
	}
	seen := map[string]bool{}
	var explicit, wildcard []string
	for name, p := range cfg.Providers {
		if p.Disabled {
			continue
		}
		if len(p.Models) == 0 {
			wildcard = append(wildcard, name)
			continue
		}
		for _, m := range p.Models {
			if m == model && !seen[name] {
				seen[name] = true
				explicit = append(explicit, name)
				break
			}
		}
	}
	sortStrings(explicit)
	sortStrings(wildcard)
	return append(explicit, wildcard...)
}

// rotate reorders accounts starting at offset, keeping relative
// order (round-robin without state mutation at selection time).
func rotate(accounts []config.Account, offset int) []config.Account {
	if len(accounts) == 0 {
		return accounts
	}
	off := offset % len(accounts)
	if off < 0 {
		off += len(accounts)
	}
	out := make([]config.Account, 0, len(accounts))
	out = append(out, accounts[off:]...)
	out = append(out, accounts[:off]...)
	return out
}

// MarkFailure puts an account on cooldown. An empty account name
// cools the whole provider.
func (r *Router) MarkFailure(provider, account string) {
	cfg := r.Cfg.Get()
	cooldown := time.Duration(cfg.Policy.CooldownSeconds) * time.Second
	r.mu.Lock()
	defer r.mu.Unlock()
	if account == "" {
		for _, a := range cfg.Providers[provider].Accounts {
			r.cooldown[provider+"/"+a.Name] = time.Now().Add(cooldown)
		}
		return
	}
	r.cooldown[provider+"/"+account] = time.Now().Add(cooldown)
}

// MarkSuccess clears an account's cooldown.
func (r *Router) MarkSuccess(provider, account string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cooldown, provider+"/"+account)
}

// Bump rotates the next round-robin start for a provider so the next
// request prefers the next account (spreads load across the pool).
func (r *Router) Bump(provider string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rr[provider]++
}

// AuthorizeKey validates a client key against a requested model.
func (r *Router) AuthorizeKey(key, model string) error {
	cfg := r.Cfg.Get()
	k, ok := cfg.Keys[strings.TrimSpace(key)]
	if !ok {
		return fmt.Errorf("unknown key")
	}
	switch {
	case k.Disabled:
		return fmt.Errorf("key is disabled")
	case model == "":
		return nil // allowlist not evaluated (e.g. model listing)
	case len(k.AllowModels) == 0:
		return nil
	default:
		for _, m := range k.AllowModels {
			if m == model {
				return nil
			}
		}
		return fmt.Errorf("key is not allowed to use model %q", model)
	}
}

// RoutedModels lists every model the router can currently serve:
// routing entries plus provider allowlist entries, sorted.
func (r *Router) RoutedModels() []string {
	cfg := r.Cfg.Get()
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for m := range cfg.Routing {
		add(m)
	}
	for _, p := range cfg.Providers {
		for _, m := range p.Models {
			add(m)
		}
	}
	sortStrings(out)
	return out
}

// AccountHealth is one account's routing state for the dashboard.
type AccountHealth struct {
	Account  string `json:"account"`
	Disabled bool   `json:"disabled"`
	Cooling  bool   `json:"cooling"`
	RetryAt  string `json:"retry_at,omitempty"`
}

// HealthSnapshot reports per-provider account health (cooldowns).
func (r *Router) HealthSnapshot() map[string][]AccountHealth {
	cfg := r.Cfg.Get()
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	out := make(map[string][]AccountHealth, len(cfg.Providers))
	for name, p := range cfg.Providers {
		accounts := make([]AccountHealth, 0, len(p.Accounts))
		for _, a := range p.Accounts {
			h := AccountHealth{Account: a.Name, Disabled: a.Disabled}
			if until, ok := r.cooldown[name+"/"+a.Name]; ok && now.Before(until) {
				h.Cooling = true
				h.RetryAt = until.UTC().Format(time.RFC3339)
			}
			accounts = append(accounts, h)
		}
		out[name] = accounts
	}
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
