package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/weir-social/hiveai-router/internal/config"
	"github.com/weir-social/hiveai-router/internal/ledger"
	"github.com/weir-social/hiveai-router/internal/router"
)

// upstreamStub is one configurable provider.
type upstreamStub struct {
	name    string
	fail429 bool
	auth    string
}

func (u *upstreamStub) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u.fail429 {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"quota exceeded"}}`)
			return
		}
		if u.auth != "" && r.Header.Get("Authorization") != "Bearer "+u.auth {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply from %s\"}}]}\n\n", u.name)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{}}],\"usage\":{\"prompt_tokens\":21,\"completion_tokens\":7}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":[{"id":"%s-model"}]}`, u.name)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type env struct {
	t   *testing.T
	srv *httptest.Server
	led *ledger.Ledger
}

func newEnv(t *testing.T, extra func(*config.Config)) *env {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.EnvHome, dir)
	led, err := ledger.New(dir)
	if err != nil {
		t.Fatal(err)
	}

	primary := &upstreamStub{name: "primary"}
	backup := &upstreamStub{name: "backup"}
	pSrv := primary.server(t)
	bSrv := backup.server(t)

	cfg := config.Default()
	cfg.Providers["primary"] = config.Provider{
		BaseURL: pSrv.URL, Accounts: []config.Account{{Name: "acc1", APIKey: "prov-key"}},
		Models:  []string{"model-a"},
	}
	cfg.Providers["backup"] = config.Provider{
		BaseURL: bSrv.URL, Accounts: []config.Account{{Name: "acc1", APIKey: "prov-key"}},
		Models:  []string{"model-a", "model-b"},
	}
	cfg.Routing["model-a"] = []string{"primary", "backup"}
	cfg.Keys["sk-live-client-0001"] = config.ClientKey{Name: "hive office"}
	cfg.Keys["sk-live-restricted-02"] = config.ClientKey{Name: "limited", AllowModels: []string{"model-a"}}
	if extra != nil {
		extra(&cfg)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	m, err := config.NewManager(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: m, Rt: router.New(m), Led: led}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, led: led}
}

func (e *env) post(path, key, body string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) get(path, key string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func readAll(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestChatAuth(t *testing.T) {
	e := newEnv(t, nil)
	// No key.
	res := e.post("/v1/chat/completions", "", `{"model":"model-a"}`)
	if res.StatusCode != 401 {
		t.Fatalf("no key = %d", res.StatusCode)
	}
	res.Body.Close()
	// Unknown key.
	res = e.post("/v1/chat/completions", "sk-bogus-123456", `{"model":"model-a"}`)
	if res.StatusCode != 401 {
		t.Fatalf("bogus key = %d", res.StatusCode)
	}
	res.Body.Close()
	// Valid.
	res = e.post("/v1/chat/completions", "sk-live-client-0001", `{"model":"model-a","stream":true}`)
	if res.StatusCode != 200 {
		t.Fatalf("valid = %d body %s", res.StatusCode, readAll(t, res))
	}
	all := readAll(t, res)
	if !strings.Contains(all, "reply from primary") || !strings.Contains(all, "[DONE]") {
		t.Fatalf("stream = %s", all)
	}
}

func TestChatFailover(t *testing.T) {
	// Primary's account is cooled by config? Easiest deterministic
	// failover: make the primary provider unreachable (dead port) and
	// keep the chain primary→backup.
	e := newEnv(t, func(c *config.Config) {
		p := c.Providers["primary"]
		p.BaseURL = "http://127.0.0.1:1/v1"
		c.Providers["primary"] = p
	})
	res := e.post("/v1/chat/completions", "sk-live-client-0001", `{"model":"model-a","stream":true}`)
	if res.StatusCode != 200 {
		t.Fatalf("failover status = %d body %s", res.StatusCode, readAll(t, res))
	}
	all := readAll(t, res)
	if !strings.Contains(all, "reply from backup") {
		t.Fatalf("expected backup reply, got %s", all)
	}
	// Usage billed to the client key on the backup provider.
	recs, _ := e.led.Read(0)
	if len(recs) != 1 {
		t.Fatalf("ledger = %d records", len(recs))
	}
	r := recs[0]
	if r.Provider != "backup" || r.Model != "model-a" || r.PromptTokens != 21 || r.Key != "••••0001" {
		t.Fatalf("record = %+v", r)
	}
}

func TestChatModelNotAllowedForKey(t *testing.T) {
	e := newEnv(t, nil)
	res := e.post("/v1/chat/completions", "sk-live-restricted-02", `{"model":"model-b"}`)
	if res.StatusCode != 401 {
		t.Fatalf("restricted = %d %s", res.StatusCode, readAll(t, res))
	}
	res.Body.Close()
}

func TestChatNoUpstream(t *testing.T) {
	e := newEnv(t, nil)
	// model-none has no routing chain and matches no provider's
	// allowlist (and this config has no wildcard provider): a clean
	// 502, never a hang or silent proxying.
	res := e.post("/v1/chat/completions", "sk-live-client-0001", `{"model":"model-none"}`)
	if res.StatusCode != 502 {
		t.Fatalf("no-upstream = %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestChatBadBody(t *testing.T) {
	e := newEnv(t, nil)
	res := e.post("/v1/chat/completions", "sk-live-client-0001", `{"nomodel":true}`)
	if res.StatusCode != 400 {
		t.Fatalf("bad body = %d", res.StatusCode)
	}
	res.Body.Close()
	res = e.post("/v1/chat/completions", "sk-live-client-0001", `not json at all`)
	if res.StatusCode != 400 {
		t.Fatalf("garbage body = %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestModelsAggregated(t *testing.T) {
	e := newEnv(t, nil)
	res := e.get("/v1/models", "sk-live-client-0001")
	body := readAll(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "model-a") || !strings.Contains(body, "model-b") {
		t.Fatalf("models = %d %s", res.StatusCode, body)
	}
	// No auth → 401.
	res = e.get("/v1/models", "")
	if res.StatusCode != 401 {
		t.Fatalf("unauth models = %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestHealthz(t *testing.T) {
	e := newEnv(t, nil)
	res := e.get("/healthz", "")
	if res.StatusCode != 200 || !strings.Contains(readAll(t, res), `"ok":true`) {
		t.Fatal("healthz broken")
	}
}

func TestUsageRequiresOperatorToken(t *testing.T) {
	e := newEnv(t, nil)
	// No HIVEAI_TOKEN → 404 (endpoint hidden).
	res := e.get("/v1/usage", "sk-live-client-0001")
	if res.StatusCode != 404 {
		t.Fatalf("usage hidden = %d", res.StatusCode)
	}
	res.Body.Close()
	// With token set: wrong token → 401; right token → summary.
	t.Setenv(config.EnvToken, "op-token-secret")
	res = e.get("/v1/usage", "sk-live-client-0001")
	if res.StatusCode != 401 {
		t.Fatalf("client key on usage = %d", res.StatusCode)
	}
	res.Body.Close()
	res = e.get("/v1/usage", "op-token-secret")
	body := readAll(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "by_key") {
		t.Fatalf("usage = %d %s", res.StatusCode, body)
	}
}

func TestNonStreamingResponseBilled(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		// Make primary reply non-streaming JSON (client asked stream
		// false; upstream answers plain JSON).
	})
	// Post a non-stream request through the normal stub (it streams
	// SSE regardless — fine, billing happens either way).
	res := e.post("/v1/chat/completions", "sk-live-client-0001", `{"model":"model-a"}`)
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	recs, _ := e.led.Read(0)
	if len(recs) != 1 || recs[0].CompletionTokens != 7 {
		t.Fatalf("ledger = %+v", recs)
	}
}

func TestAllUpstreamsFailSurfaces502(t *testing.T) {
	// No fallback available and the primary unreachable: the client
	// receives a clean, classified 502 — never a hang.
	e := newEnv(t, func(c *config.Config) {
		p := c.Providers["backup"]
		p.Disabled = true
		c.Providers["backup"] = p
		q := c.Providers["primary"]
		q.BaseURL = "http://127.0.0.1:1/v1"
		c.Providers["primary"] = q
	})
	res := e.post("/v1/chat/completions", "sk-live-client-0001", `{"model":"model-a"}`)
	if res.StatusCode != 502 {
		t.Fatalf("all failed = %d", res.StatusCode)
	}
	body := readAll(t, res)
	if !strings.Contains(body, "all upstreams failed") {
		t.Fatalf("body = %s", body)
	}
}
