// Package upstream is the router's outbound side: one OpenAI-
// compatible provider connection. The router proxies bytes with the
// highest fidelity possible — request bodies pass through untouched,
// streaming responses are forwarded frame-for-frame — while a
// non-blocking tap watches the stream to capture token usage for the
// billing ledger.
package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Client talks to one provider account.
type Client struct {
	name    string
	baseURL string
	apiKey  string
	http    *http.Client
}

// New builds a client for one provider account. name is used in
// classified errors and the ledger.
func New(name, baseURL, apiKey string, timeoutSeconds int) *Client {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Client{
		name:    name,
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:  strings.TrimSpace(apiKey),
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
				ResponseHeaderTimeout: timeout,
			},
			// No overall Timeout: streamed completions may legitimately
			// run long; the caller's context bounds the request.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return nil
			},
		},
	}
}

// Name identifies the provider in errors and ledger rows.
func (c *Client) Name() string { return c.name }

// ErrKind classifies upstream failures so the router can decide
// failover: retryable errors move to the next account/provider,
// others surface to the client.
type ErrKind string

const (
	ErrKindUnreachable  ErrKind = "unreachable"   // dial/timeout — retryable
	ErrKindRateLimited  ErrKind = "rate_limited"  // 429 — retryable
	ErrKindServerError  ErrKind = "server_error"  // 5xx — retryable
	ErrKindUnauthorized ErrKind = "unauthorized" // 401/403 — not retryable
	ErrKindBadRequest   ErrKind = "bad_request"   // 4xx else — not retryable
)

// Error is a classified upstream failure.
type Error struct {
	Kind    ErrKind
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("upstream %s: %s (%d)", e.Kind, e.Message, e.Status)
}

// Retryable reports whether the router should try the next account
// or provider after this error.
func (e *Error) Retryable() bool {
	switch e.Kind {
	case ErrKindUnreachable, ErrKindRateLimited, ErrKindServerError:
		return true
	}
	return false
}

// Classify converts any error into *Error (unknowns are treated as
// retryable reachability failures, matching gateway failover intent).
func Classify(err error) *Error {
	var ue *Error
	if errors.As(err, &ue) {
		return ue
	}
	return &Error{Kind: ErrKindUnreachable, Message: err.Error()}
}

// ChatResult is a successful upstream response ready to proxy.
type ChatResult struct {
	Status      int
	ContentType string
	// Body must be fully read and closed by the caller; it is wrapped
	// in a usage tap that feeds the ledger.
	Body io.ReadCloser
	// UsageOf is consulted after Body is drained.
	tap *UsageTap
}

// Usage returns the token usage observed on the streamed body. Call
// after the body has been fully consumed.
func (r ChatResult) Usage() Usage {
	if r.tap == nil {
		return Usage{}
	}
	return r.tap.Usage()
}

// Usage is the OpenAI usage fragment.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// ChatStream issues a chat completion (the request body is the
// client's JSON, passed through byte-for-byte) and returns the
// upstream response for proxying. Non-2xx statuses are returned as
// classified *Error with the upstream message included.
func (c *Client) ChatStream(ctx context.Context, body []byte) (ChatResult, error) {
	endpoint := joinEndpoint(c.baseURL, "/chat/completions")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, &Error{Kind: ErrKindBadRequest, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return ChatResult{}, classifyTransport(err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
		res.Body.Close()
		kind := ErrKindBadRequest
		switch {
		case res.StatusCode == 429:
			kind = ErrKindRateLimited
		case res.StatusCode == 401 || res.StatusCode == 403:
			kind = ErrKindUnauthorized
		case res.StatusCode >= 500:
			kind = ErrKindServerError
		}
		return ChatResult{}, &Error{
			Kind: kind, Status: res.StatusCode,
			Message: strings.TrimSpace(string(msg)),
		}
	}
	tap := NewUsageTap(res.Body)
	return ChatResult{
		Status:      res.StatusCode,
		ContentType: res.Header.Get("Content-Type"),
		Body:        tap,
		tap:         tap,
	}, nil
}

// ListModels fetches the provider's model catalog.
func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinEndpoint(c.baseURL, "/models"), nil)
	if err != nil {
		return nil, &Error{Kind: ErrKindBadRequest, Message: err.Error()}
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, classifyTransport(err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &Error{Kind: ErrKindBadRequest, Status: res.StatusCode, Message: "models fetch failed"}
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&out); err != nil {
		return nil, &Error{Kind: ErrKindBadRequest, Message: "models response not valid JSON"}
	}
	seen := map[string]bool{}
	models := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	return models, nil
}

// joinEndpoint appends /v1 when the base URL omits it (the same
// convention Hive's client uses, documented in the README).
func joinEndpoint(base, path string) string {
	pathPart, query := base, ""
	if i := strings.IndexByte(base, '?'); i >= 0 {
		pathPart, query = base[:i], base[i:]
	}
	pathPart = strings.TrimRight(pathPart, "/")
	if !strings.HasSuffix(pathPart, "/v1") && !strings.Contains(pathPart, "/v1/") {
		pathPart += "/v1"
	}
	return pathPart + path + query
}

func classifyTransport(err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &Error{Kind: ErrKindUnreachable, Message: "upstream did not answer in time"}
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return &Error{Kind: ErrKindUnreachable, Message: "upstream did not answer in time"}
	}
	return &Error{Kind: ErrKindUnreachable, Message: err.Error()}
}

// usageTap wraps the upstream body: it forwards every byte untouched
// while parsing SSE data frames enough to latch the last usage
// object. Never blocks the stream: parsing happens on the bytes as
// they flow through.
type UsageTap struct {
	src    io.ReadCloser
	usage  Usage
	line   []byte
	inLine bool
}

func NewUsageTap(src io.ReadCloser) *UsageTap {
	return &UsageTap{src: src, line: make([]byte, 0, 4096)}
}

func (t *UsageTap) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		t.scan(p[:n])
	}
	if errors.Is(err, io.EOF) {
		// Flush any trailing partial line for usage.
		t.scan([]byte("\n"))
	}
	return n, err
}

func (t *UsageTap) Close() error { return t.src.Close() }

// scan incrementally consumes flowed bytes looking for the usage
// fragment in SSE data frames. It only latches; it never mutates.
func (t *UsageTap) scan(chunk []byte) {
	for _, b := range chunk {
		if b == '\n' {
			t.handleLine(t.line)
			t.line = t.line[:0]
			continue
		}
		if len(t.line) < 1<<20 { // cap pathological frame sizes
			t.line = append(t.line, b)
		}
	}
}

func (t *UsageTap) handleLine(line []byte) {
	s := strings.TrimSpace(string(line))
	if strings.HasPrefix(s, "data:") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "data:"))
	}
	if s == "" || s == "[DONE]" {
		return
	}
	// Fast pre-check before JSON work. Covers both SSE data frames and
	// plain non-streaming JSON bodies (which arrive as one line).
	if !strings.Contains(s, "usage") {
		return
	}
	var frame struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(s), &frame) == nil && frame.Usage != nil {
		t.usage.PromptTokens = frame.Usage.PromptTokens
		t.usage.CompletionTokens = frame.Usage.CompletionTokens
	}
}

// Usage returns the latched values.
func (t *UsageTap) Usage() Usage { return t.usage }

var _ io.ReadCloser = (*UsageTap)(nil)

// BufferedScanner is exported for tests that need deterministic SSE
// feeding.
func BufferedScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 2<<20)
	return sc
}
