package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeUpstream is an OpenAI-compatible provider for tests.
type fakeUpstream struct {
	mu        sync.Mutex
	auth      string
	chatCalls int
	chatBody  string
	respond   func(w http.ResponseWriter, r *http.Request) // nil = default SSE
}

func (f *fakeUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = r.Header.Get("Authorization")
		f.chatCalls++
		body, _ := io.ReadAll(r.Body)
		f.chatBody = string(body)
		respond := f.respond
		f.mu.Unlock()

		switch r.URL.Path {
		case "/v1/models":
			if f.auth == "" || !strings.HasPrefix(f.auth, "Bearer ") {
				w.WriteHeader(401)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"model-a"},{"id":"model-b"}]}`)
		case "/v1/chat/completions":
			if respond != nil {
				respond(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" there\"}}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	})
}

func newClient(t *testing.T, f *fakeUpstream) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return New("test-provider", srv.URL, "prov-key", 30), srv
}

func TestChatStreamPassthroughAndUsage(t *testing.T) {
	f := &fakeUpstream{}
	c, _ := newClient(t, f)
	res, err := c.ChatStream(context.Background(), []byte(`{"model":"model-a","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Status != 200 || !strings.Contains(res.ContentType, "event-stream") {
		t.Fatalf("res = %d %s", res.Status, res.ContentType)
	}
	// Proxied bytes arrive untouched.
	all, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(all), `"Hi"`) || !strings.Contains(string(all), "[DONE]") {
		t.Fatalf("stream altered: %s", all)
	}
	// Usage latched after the body drained.
	if u := res.Usage(); u.PromptTokens != 3 || u.CompletionTokens != 2 {
		t.Fatalf("usage = %+v", u)
	}
	// Upstream saw the account key and the original body bytes.
	f.mu.Lock()
	auth, body := f.auth, f.chatBody
	f.mu.Unlock()
	if auth != "Bearer prov-key" {
		t.Fatalf("auth = %q", auth)
	}
	if body != `{"model":"model-a","stream":true}` {
		t.Fatalf("body altered: %q", body)
	}
}

func TestChatStreamUsageAcrossChunkBoundaries(t *testing.T) {
	// The usage line arrives split across many TCP chunks; the tap
	// must still latch it.
	f := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		full := "data: {\"choices\":[{}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n"
		for i := 0; i < len(full); i += 7 {
			end := i + 7
			if end > len(full) {
				end = len(full)
			}
			w.Write([]byte(full[i:end]))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
	}}
	c, _ := newClient(t, f)
	res, err := c.ChatStream(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if u := res.Usage(); u.PromptTokens != 11 || u.CompletionTokens != 4 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestNonStreamingJSONUsage(t *testing.T) {
	f := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"done"}}],"usage":{"prompt_tokens":50,"completion_tokens":9}}`)
	}}
	c, _ := newClient(t, f)
	res, err := c.ChatStream(context.Background(), []byte(`{"stream":false}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if u := res.Usage(); u.PromptTokens != 50 || u.CompletionTokens != 9 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	// 429 → rate limited, retryable.
	f := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":{"message":"quota exceeded"}}`)
	}}
	c, _ := newClient(t, f)
	_, err := c.ChatStream(context.Background(), []byte(`{}`))
	ue := Classify(err)
	if ue.Kind != ErrKindRateLimited || !ue.Retryable() || !strings.Contains(ue.Message, "quota exceeded") {
		t.Fatalf("429 = %+v", ue)
	}
	// 401 → unauthorized, NOT retryable.
	f2 := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}}
	c2, _ := newClient(t, f2)
	_, err = c2.ChatStream(context.Background(), []byte(`{}`))
	ue2 := Classify(err)
	if ue2.Kind != ErrKindUnauthorized || ue2.Retryable() {
		t.Fatalf("401 = %+v", ue2)
	}
	// 500 → server error, retryable.
	f3 := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}}
	c3, _ := newClient(t, f3)
	_, err = c3.ChatStream(context.Background(), []byte(`{}`))
	if ue3 := Classify(err); ue3.Kind != ErrKindServerError || !ue3.Retryable() {
		t.Fatalf("500 = %+v", ue3)
	}
	// 400 → bad request, not retryable.
	f4 := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
	}}
	c4, _ := newClient(t, f4)
	_, err = c4.ChatStream(context.Background(), []byte(`{}`))
	if ue4 := Classify(err); ue4.Kind != ErrKindBadRequest || ue4.Retryable() {
		t.Fatalf("400 = %+v", ue4)
	}
	// Unreachable, retryable.
	c5 := New("dead", "http://127.0.0.1:1/v1", "k", 1)
	_, err = c5.ChatStream(context.Background(), []byte(`{}`))
	if ue5 := Classify(err); ue5.Kind != ErrKindUnreachable || !ue5.Retryable() {
		t.Fatalf("unreachable = %+v", ue5)
	}
}

func TestListModels(t *testing.T) {
	f := &fakeUpstream{}
	c, _ := newClient(t, f)
	models, err := c.ListModels(context.Background())
	if err != nil || len(models) != 2 || models[0] != "model-a" {
		t.Fatalf("models = %v err = %v", models, err)
	}
	// Bad key → error.
	cBad := New("test", "http://127.0.0.1:1/v1", "k", 1)
	if _, err := cBad.ListModels(context.Background()); err == nil {
		t.Fatal("unreachable models must fail")
	}
}

func TestJoinEndpoint(t *testing.T) {
	cases := map[string]string{
		"https://gw.example":                      "https://gw.example/v1/chat/completions",
		"https://gw.example/":                    "https://gw.example/v1/chat/completions",
		"https://gw.example/v1":                  "https://gw.example/v1/chat/completions",
		"https://gw.example/custom/v1":            "https://gw.example/custom/v1/chat/completions",
		"https://gw.example/v1?key=abc":          "https://gw.example/v1/chat/completions?key=abc",
	}
	for base, want := range cases {
		if got := joinEndpoint(base, "/chat/completions"); got != want {
			t.Errorf("join(%q) = %q, want %q", base, got, want)
		}
	}
}

func TestContextCancelAborts(t *testing.T) {
	release := make(chan struct{})
	f := &fakeUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		<-release
	}}
	c, _ := newClient(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.ChatStream(ctx, []byte(`{}`))
	if err == nil {
		close(release)
		t.Fatal("cancel must abort")
	}
	if !Classify(err).Retryable() {
		t.Fatalf("cancel classified wrong: %v", err)
	}
	close(release)
}

