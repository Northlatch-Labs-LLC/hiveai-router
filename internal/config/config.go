// Package config owns HiveAI Router's settings file and the model
// for everything it routes: providers with pooled accounts, client
// keys, and the router policy.
//
// The shape mirrors what a multi-LLM gateway needs to make money:
// every client request arrives with a HiveAI key, and every upstream
// call goes out through a provider account. Keys meter usage; the
// gateway is the billing authority.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/weir-social/hiveai-router/internal/fsutil"
)

// SchemaVersion of the config file this build understands.
const SchemaVersion = 1

// Env keys, documented in README.
const (
	EnvHome  = "HIVEAI_HOME"
	EnvPort  = "HIVEAI_PORT"
	EnvBind  = "HIVEAI_BIND"
	EnvToken = "HIVEAI_TOKEN"
)

// DefaultPort serves the OpenAI-compatible API.
const DefaultPort = 20129

// Config is the persisted router settings.
type Config struct {
	SchemaVersion int `json:"schema_version"`

	Server ServerConfig `json:"server"`

	// Providers is the upstream pool set, keyed by provider name.
	// Each provider may hold several accounts; the router rotates
	// across them and can fall back provider-to-provider.
	Providers map[string]Provider `json:"providers"`

	// Routing maps model names (as clients request them) to the
	// ordered provider preference list for that model: the 3-tier
	// fallback chain. Models not listed route by exact match against
	// a provider's Models allowlist.
	Routing map[string][]string `json:"routing"`

	// Keys are the credentials clients present. The router is the
	// billing authority: every key meters its own usage.
	Keys map[string]ClientKey `json:"keys"`

	// Policy caps behavior globally.
	Policy Policy `json:"policy"`
}

// ServerConfig controls the listener.
type ServerConfig struct {
	Port int    `json:"port"`
	Bind string `json:"bind"`
	// AllowRemote permits non-loopback binds; deliberate operator
	// action, never a UI toggle.
	AllowRemote bool `json:"allow_remote"`
}

// Provider is one upstream: an OpenAI-compatible endpoint plus the
// accounts used to reach it.
type Provider struct {
	// BaseURL of the OpenAI-compatible upstream. A trailing /v1 is
	// appended automatically when missing.
	BaseURL string `json:"base_url"`

	// Accounts are the credentials pool for this provider. Requests
	// rotate round-robin across healthy accounts.
	Accounts []Account `json:"accounts"`

	// Models is the allowlist this provider serves. Empty means the
	// provider accepts any model name verbatim.
	Models []string `json:"models,omitempty"`

	// Disabled providers are skipped by routing entirely.
	Disabled bool `json:"disabled,omitempty"`
}

// Account is one credential for a provider.
type Account struct {
	// Name labels the account in logs and the usage ledger.
	Name string `json:"name,omitempty"`
	// APIKey is sent as `Authorization: Bearer <key>`.
	APIKey string `json:"api_key"`
	// APIKeyFile reads the key from a file instead (trimmed).
	APIKeyFile string `json:"api_key_file,omitempty"`
	// Disabled accounts are skipped.
	Disabled bool `json:"disabled,omitempty"`
}

// ClientKey is one client's credential and routing scope.
type ClientKey struct {
	// Name labels the key in the dashboard/ledger.
	Name string `json:"name,omitempty"`
	// AllowModels restricts which models the key may request.
	// Empty = any routed model.
	AllowModels []string `json:"allow_models,omitempty"`
	// Disabled keys stop authenticating immediately.
	Disabled bool `json:"disabled,omitempty"`
	// CreatedAt for display.
	CreatedAt string `json:"created_at,omitempty"`
}

// Policy guards the router itself.
type Policy struct {
	// MaxRetries bounds provider-account attempts per request
	// across the whole fallback chain. Default 4.
	MaxRetries int `json:"max_retries,omitempty"`
	// CooldownSeconds marks a failing account unhealthy for this
	// long before it is tried again. Default 30.
	CooldownSeconds int `json:"cooldown_seconds,omitempty"`
	// IdleShutdownSeconds is unused in v0.1 (reserved).
}

// Default returns fresh-install settings.
func Default() Config {
	return Config{
		SchemaVersion: SchemaVersion,
		Server:        ServerConfig{Port: DefaultPort, Bind: "127.0.0.1"},
		Providers:     map[string]Provider{},
		Routing:       map[string][]string{},
		Keys:          map[string]ClientKey{},
		Policy:        Policy{MaxRetries: 4, CooldownSeconds: 30},
	}
}

// Home returns the state directory (HIVEAI_HOME or ~/.hiveai).
func Home() (string, error) {
	if v := strings.TrimSpace(os.Getenv(EnvHome)); v != "" {
		return filepath.Clean(v), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: resolve user home: %w", err)
	}
	return filepath.Join(userHome, ".hiveai"), nil
}

// Path is the config file location.
func Path() (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "config.json"), nil
}

// Load reads config from the effective path; a missing file yields
// defaults, corrupt or invalid files are hard errors naming the file.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	return LoadFrom(path)
}

// LoadFrom is Load against an explicit path (tests, HIVEAI_HOME).
func LoadFrom(path string) (*Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// fresh install
	case err != nil:
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	default:
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("config: %s is not valid JSON: %w", path, err)
		}
	}
	if err := cfg.applyDefaults(); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	if err := cfg.applyEnv(); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() error {
	if c.SchemaVersion == 0 {
		c.SchemaVersion = SchemaVersion
	}
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema version %d not supported (this build understands %d)", c.SchemaVersion, SchemaVersion)
	}
	if c.Server.Port == 0 {
		c.Server.Port = DefaultPort
	}
	if c.Server.Bind == "" {
		c.Server.Bind = "127.0.0.1"
	}
	if c.Providers == nil {
		c.Providers = map[string]Provider{}
	}
	if c.Routing == nil {
		c.Routing = map[string][]string{}
	}
	if c.Keys == nil {
		c.Keys = map[string]ClientKey{}
	}
	if c.Policy.MaxRetries <= 0 {
		c.Policy.MaxRetries = 4
	}
	if c.Policy.CooldownSeconds <= 0 {
		c.Policy.CooldownSeconds = 30
	}
	return nil
}

func (c *Config) applyEnv() error {
	if v := strings.TrimSpace(os.Getenv(EnvPort)); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 && n < 65536 {
			c.Server.Port = n
		}
	}
	if v := strings.TrimSpace(os.Getenv(EnvBind)); v != "" {
		c.Server.Bind = v
	}
	if v := strings.TrimSpace(os.Getenv("HIVEAI_ALLOW_REMOTE")); v == "1" || strings.EqualFold(v, "true") {
		c.Server.AllowRemote = true
	}
	return nil
}

var (
	providerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	modelNameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
)

// Validate reports configuration mistakes in plain language.
func (c *Config) Validate() error {
	if !isLoopback(c.Server.Bind) && !c.Server.AllowRemote {
		return fmt.Errorf("server.bind %q is not loopback; set server.allow_remote=true only if you intend to expose the router", c.Server.Bind)
	}
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port %d out of range", c.Server.Port)
	}
	for name, p := range c.Providers {
		if !providerNameRE.MatchString(name) {
			return fmt.Errorf("provider %q: name must be lowercase letters, digits, dashes", name)
		}
		u, err := url.Parse(strings.TrimSpace(p.BaseURL))
		if err != nil || u.Scheme == "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("provider %q: base_url must be an http(s) URL", name)
		}
		live := 0
		for i, a := range p.Accounts {
			if a.Disabled {
				continue
			}
			if a.APIKey == "" && a.APIKeyFile == "" {
				return fmt.Errorf("provider %q account %d: api_key or api_key_file required", name, i)
			}
			live++
		}
		if live == 0 && !p.Disabled {
			return fmt.Errorf("provider %q: enabled but has no enabled accounts", name)
		}
		for _, m := range p.Models {
			if !modelNameRE.MatchString(m) {
				return fmt.Errorf("provider %q: invalid model id %q", name, m)
			}
		}
	}
	for model, chain := range c.Routing {
		if !modelNameRE.MatchString(model) {
			return fmt.Errorf("routing model %q is not a valid model id", model)
		}
		for _, pname := range chain {
			if _, ok := c.Providers[pname]; !ok {
				return fmt.Errorf("routing model %q references unknown provider %q", model, pname)
			}
		}
	}
	return nil
}

// ResolveAPIKey returns the effective bearer token for an account,
// reading api_key_file when set.
func (a Account) ResolveAPIKey() (string, error) {
	if a.APIKey != "" {
		return a.APIKey, nil
	}
	if a.APIKeyFile != "" {
		raw, err := os.ReadFile(a.APIKeyFile)
		if err != nil {
			return "", fmt.Errorf("read api_key_file %s: %w", a.APIKeyFile, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

// Save persists to Path() with 0600 via atomic write.
func (c *Config) Save() error {
	path, err := Path()
	if err != nil {
		return err
	}
	return c.SaveTo(path)
}

// SaveTo persists to an explicit path.
func (c *Config) SaveTo(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	home, err := Home()
	if err != nil {
		return err
	}
	if err := fsutil.EnsureDir(home, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return fmt.Errorf("config: secure state dir %s: %w", home, err)
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode: %w", err)
	}
	return fsutil.WriteFileAtomic(filepath.Dir(path), filepath.Base(path), raw, 0o600)
}

// Manager is the process-wide config owner with atomic updates.
type Manager struct {
	mu   sync.RWMutex
	cfg  Config
	path string
}

// NewManager loads the config once and writes through to path.
func NewManager(path string) (*Manager, error) {
	cfg, err := LoadFrom(path)
	if err != nil {
		return nil, err
	}
	return &Manager{cfg: *cfg, path: path}, nil
}

// Get returns a deep copy.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneConfig(m.cfg)
}

// Update applies fn and persists atomically; validation gates the
// write. fn must not retain the config past return.
func (m *Manager) Update(fn func(*Config) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := cloneConfig(m.cfg)
	if err := fn(&next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	if err := next.SaveTo(m.path); err != nil {
		return err
	}
	m.cfg = next
	return nil
}

func cloneConfig(c Config) Config {
	out := c
	out.Providers = make(map[string]Provider, len(c.Providers))
	for k, v := range c.Providers {
		v.Accounts = append([]Account(nil), v.Accounts...)
		v.Models = append([]string(nil), v.Models...)
		out.Providers[k] = v
	}
	out.Routing = make(map[string][]string, len(c.Routing))
	for k, v := range c.Routing {
		out.Routing[k] = append([]string(nil), v...)
	}
	out.Keys = make(map[string]ClientKey, len(c.Keys))
	for k, v := range c.Keys {
		v.AllowModels = append([]string(nil), v.AllowModels...)
		out.Keys[k] = v
	}
	return out
}

func isLoopback(bind string) bool {
	host := strings.TrimSpace(bind)
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false // ":port" binds all interfaces
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
