// Package httpapi is HiveAI Router's public surface: an OpenAI-
// compatible API clients (including Hive itself) talk to. Requests
// authenticate with a HiveAI key, get routed upstream with bounded
// failover, and every completed request is billed to its key in the
// ledger.
package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/weir-social/hiveai-router/internal/config"
	"github.com/weir-social/hiveai-router/internal/ledger"
	"github.com/weir-social/hiveai-router/internal/router"
	"github.com/weir-social/hiveai-router/internal/upstream"
)

// Server wires config, router and ledger behind the HTTP surface.
type Server struct {
	Cfg *config.Manager
	Rt  *router.Router
	Led *ledger.Ledger

	mu          sync.Mutex
	authFails   int
	failWindowStart time.Time
}

// maxBody bounds client request bodies (streaming chat requests can
// carry large contexts, but not unbounded ones).
const maxBody = 32 << 20

// Handler builds the API mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/usage", s.handleUsage)
	return s.recover(mux)
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeError(w, http.StatusInternalServerError, "internal error", "server_error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// bearerKey extracts the Authorization bearer token.
func bearerKey(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// auth enforces a valid, enabled client key with access to the
// requested model (empty model = skip allowlist). Failed attempts
// are rate-limited process-wide.
func (s *Server) auth(r *http.Request, model string) (string, error) {
	key := bearerKey(r)
	if key == "" {
		return "", fmt.Errorf("missing API key")
	}
	if !s.allowAttempt() {
		return "", errRateLimited
	}
	if err := s.Rt.AuthorizeKey(key, model); err != nil {
		s.recordFail()
		return "", err
	}
	return key, nil
}

var errRateLimited = rateLimited{}

type rateLimited struct{}

func (rateLimited) Error() string { return "too many failed attempts; wait a minute" }

// allowAttempt reports whether an auth attempt may proceed: 20
// failures per rolling minute locks the gate.
func (s *Server) allowAttempt() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.Sub(s.failWindowStart) > time.Minute {
		s.failWindowStart = now
		s.authFails = 0
	}
	return s.authFails < 20
}

func (s *Server) recordFail() {
	s.mu.Lock()
	s.authFails++
	s.mu.Unlock()
}

func writeError(w http.ResponseWriter, status int, msg, kind string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": kind},
	})
}

// handleHealth is unauthenticated liveness.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"ok":true}`)
}

// handleChat is the core: parse the model, authorize the key, then
// walk the fallback chain streaming the first healthy upstream's
// response through byte-for-byte.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST only", "invalid_request")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request")
		return
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || strings.TrimSpace(probe.Model) == "" {
		writeError(w, http.StatusBadRequest, "request must include a model", "invalid_request")
		return
	}
	model := strings.TrimSpace(probe.Model)

	key, err := s.auth(r, model)
	if err != nil {
		status := http.StatusUnauthorized
		if err == errRateLimited {
			status = http.StatusTooManyRequests
		}
		writeError(w, status, err.Error(), "auth_error")
		return
	}

	targets := s.Rt.Candidates(model, 0)
	if len(targets) == 0 {
		writeError(w, http.StatusBadGateway, "no upstream is configured for model "+model, "routing_error")
		return
	}

	cfg := s.Cfg.Get()
	var lastErr string
	for _, tgt := range targets {
		p := cfg.Providers[tgt.Provider]
		apiKey, kerr := tgt.Account.ResolveAPIKey()
		if kerr != nil {
			lastErr = fmt.Sprintf("%s/%s: %v", tgt.Provider, tgt.Account.Name, kerr)
			continue
		}
		client := upstream.New(tgt.Provider, p.BaseURL, apiKey, 0)
		res, cerr := client.ChatStream(r.Context(), raw)
		if cerr != nil {
			ue := upstream.Classify(cerr)
			lastErr = fmt.Sprintf("%s/%s: %s", tgt.Provider, tgt.Account.Name, ue.Message)
			if ue.Retryable() {
				s.Rt.MarkFailure(tgt.Provider, tgt.Account.Name)
				continue
			}
			// Upstream rejected the request outright (bad key, bad
			// request): cool this account, try the rest, and fall out
			// with the last error if none work.
			s.Rt.MarkFailure(tgt.Provider, tgt.Account.Name)
			continue
		}

		// Success: stream through, bill after the body drains.
		s.Rt.MarkSuccess(tgt.Provider, tgt.Account.Name)
		s.Rt.Bump(tgt.Provider)
		w.Header().Set("Content-Type", res.ContentType)
		w.WriteHeader(res.Status)
		flusher, canFlush := w.(http.Flusher)
		buf := make([]byte, 32<<10)
		for {
			n, rerr := res.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					res.Body.Close()
					return // client went away; usage not billed
				}
				if canFlush {
					flusher.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		res.Body.Close()
		s.Led.Append(ledger.Record{
			Key:              ledger.MaskKey(key),
			KeyName:          s.Cfg.Get().Keys[strings.TrimSpace(key)].Name,
			Model:            model,
			Provider:         tgt.Provider,
			Account:          tgt.Account.Name,
			PromptTokens:     res.Usage().PromptTokens,
			CompletionTokens: res.Usage().CompletionTokens,
			Status:           res.Status,
		})
		return
	}
	writeError(w, http.StatusBadGateway, "all upstreams failed — last error: "+lastErr, "upstream_error")
}

// handleModels lists the router's aggregated catalog.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, err := s.auth(r, ""); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error(), "auth_error")
		return
	}
	models := s.Rt.RoutedModels()
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{"id": m, "object": "model"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// handleUsage serves the billing summary. It is gated behind the
// operator token from HIVEAI_TOKEN (never a client key — clients
// never see each other's spend).
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	admin := strings.TrimSpace(os.Getenv(config.EnvToken))
	if admin == "" {
		writeError(w, http.StatusNotFound, "not found", "invalid_request")
		return
	}
	got := bearerKey(r)
	if subtle.ConstantTimeCompare([]byte(got), []byte(admin)) != 1 {
		writeError(w, http.StatusUnauthorized, "operator token required", "auth_error")
		return
	}
	recs, err := s.Led.Read(10000)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "server_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ledger.Summarize(recs))
}
