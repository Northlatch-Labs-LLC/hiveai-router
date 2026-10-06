// Package catalog aggregates the live model list across all
// providers. /v1/models used to echo the static config allowlists;
// now it asks each provider what it actually serves (with a short
// cache) and falls back to the allowlists whenever an upstream is
// unreachable — the catalog never goes dark because one provider
// had a bad minute.
package catalog

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/weir-social/hiveai-router/internal/config"
	"github.com/weir-social/hiveai-router/internal/upstream"
)

// CacheTTL bounds how stale the aggregated list may be.
const CacheTTL = 60 * time.Second

// ProviderStatus is the per-provider result of the last refresh —
// shown on the admin dashboard.
type ProviderStatus struct {
	Models    int    `json:"models"`
	Live      bool   `json:"live"`
	LastError string `json:"last_error,omitempty"`
	FetchedAt string `json:"fetched_at,omitempty"`
}

// Catalog aggregates provider catalogs behind a TTL cache.
type Catalog struct {
	Cfg *config.Manager

	mu      sync.Mutex
	models  []string
	status  map[string]ProviderStatus
	fetched time.Time
}

// New builds an empty catalog.
func New(cfg *config.Manager) *Catalog {
	return &Catalog{Cfg: cfg, status: map[string]ProviderStatus{}}
}

// Models returns the aggregated catalog, refreshing when the cache
// expired. The result always contains the static routing entries;
// live provider lists are intersected with their allowlists when
// one is configured.
func (c *Catalog) Models(ctx context.Context) []string {
	c.mu.Lock()
	if time.Since(c.fetched) < CacheTTL && c.models != nil {
		out := c.models
		c.mu.Unlock()
		return out
	}
	c.mu.Unlock()

	models, status := c.refresh(ctx)

	c.mu.Lock()
	c.models = models
	c.status = status
	c.fetched = time.Now()
	c.mu.Unlock()
	return models
}

// Status returns the last refresh result per provider.
func (c *Catalog) Status() map[string]ProviderStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]ProviderStatus, len(c.status))
	for k, v := range c.status {
		out[k] = v
	}
	return out
}

// FetchedAt reports the last successful refresh time.
func (c *Catalog) FetchedAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetched
}

func (c *Catalog) refresh(ctx context.Context) ([]string, map[string]ProviderStatus) {
	cfg := c.Cfg.Get()
	seen := map[string]bool{}
	models := make([]string, 0, 64)
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		status = map[string]ProviderStatus{}
	)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for pname, p := range cfg.Providers {
		pname, p := pname, p
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.Disabled {
				return
			}
			live, err := c.fetchProvider(ctx, p)
			mu.Lock()
			defer mu.Unlock()
			st := ProviderStatus{Models: len(live), Live: err == nil, FetchedAt: time.Now().UTC().Format(time.RFC3339)}
			if err != nil {
				st.LastError = err.Error()
			}
			status[pname] = st
			for _, m := range live {
				add(m)
			}
		}()
	}
	wg.Wait()

	// Routing entries are served regardless of upstream listing.
	for m := range cfg.Routing {
		add(m)
	}
	sort.Strings(models)
	return models, status
}

// fetchProvider lists one provider's models through its first
// working account, intersected with the config allowlist when set.
// Unreachable providers contribute their allowlist instead.
func (c *Catalog) fetchProvider(ctx context.Context, p config.Provider) ([]string, error) {
	var (
		list []string
		err  error
	)
	for _, a := range p.Accounts {
		if a.Disabled {
			continue
		}
		key, kerr := a.ResolveAPIKey()
		if kerr != nil {
			err = kerr
			continue
		}
		client := upstream.New(p.Name, p.BaseURL, key, 15)
		list, err = client.ListModels(ctx)
		if err == nil {
			break
		}
	}
	if err != nil {
		// Offline fallback: the allowlist is the provider's catalog.
		return append([]string(nil), p.Models...), err
	}
	if len(p.Models) == 0 {
		return list, nil
	}
	allow := map[string]bool{}
	for _, m := range p.Models {
		allow[m] = true
	}
	out := make([]string, 0, len(p.Models))
	for _, m := range list {
		if allow[m] {
			out = append(out, m)
		}
	}
	return out, nil
}
