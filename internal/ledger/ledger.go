// Package ledger is the router's billing record: an append-only
// JSONL trail of every completed client request, attributed by key,
// provider, account and model. The router is the billing authority —
// this file is the receipt book.
package ledger

import (
	"time"

	"encoding/json"
	"os"
	"strings"
	"sync"

	"github.com/weir-social/hiveai-router/internal/fsutil"
)

// Record is one completed client request.
type Record struct {
	Time             string `json:"time"` // RFC3339
	Key              string `json:"key"`  // masked client key (last 4)
	KeyID            string `json:"key_id,omitempty"`
	KeyName          string `json:"key_name,omitempty"`
	Model            string `json:"model"`
	Provider         string `json:"provider"`
	Account          string `json:"account,omitempty"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	Status           int    `json:"status"` // HTTP status the client received
}

// Month is the "2006-01" prefix of a record's timestamp.
func (r Record) Month() string {
	if len(r.Time) >= 7 {
		return r.Time[:7]
	}
	return ""
}

// MaskKey renders a client key for storage: only the last 4
// characters are shown, and only when the key is long enough that
// four characters reveal nothing useful.
func MaskKey(key string) string {
	key = strings.TrimSpace(key)
	if len(key) <= 8 {
		return "••••"
	}
	return "••••" + key[len(key)-4:]
}

// Ledger owns the usage file under dir (usage.jsonl). Appends are
// serialized; reads tolerate a torn final line from a crash.
type Ledger struct {
	dir string

	mu sync.Mutex
}

// New creates the ledger state directory and returns the writer.
func New(dir string) (*Ledger, error) {
	if err := fsutil.EnsureDir(dir, 0o700); err != nil {
		return nil, err
	}
	return &Ledger{dir: dir}, nil
}

// Append writes one record. time is filled with RFC3339 now when
// empty (records are always wall-clock stamped at completion).
func (l *Ledger) Append(rec Record) error {
	if rec.Time == "" {
		rec.Time = nowRFC3339()
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return fsutil.AppendLine(l.dir, "usage.jsonl", string(raw), 0o600)
}

// Read returns records oldest-first; limit<=0 reads everything.
// A torn final line (crash mid-append) is skipped; corruption before
// the tail is a hard error.
func (l *Ledger) Read(limit int) ([]Record, error) {
	path := l.dir + "/usage.jsonl"
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	out := make([]Record, 0, len(lines))
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			if i == len(lines)-1 {
				continue // torn tail
			}
			return nil, err
		}
		out = append(out, rec)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// Summary aggregates records by key and by model: the numbers an
// operator bills against.
type Summary struct {
	TotalPromptTokens     int             `json:"total_prompt_tokens"`
	TotalCompletionTokens int             `json:"total_completion_tokens"`
	Requests              int             `json:"requests"`
	ByKey                 map[string]*Key `json:"by_key"`
	ByModel               map[string]*Key `json:"by_model"`
}

// Key is one aggregation bucket.
type Key struct {
	Name               string `json:"name,omitempty"`
	PromptTokens       int    `json:"prompt_tokens"`
	CompletionTokens   int    `json:"completion_tokens"`
	Requests           int    `json:"requests"`
}

// Summarize folds records into totals and per-key / per-model
// rollups.
func Summarize(records []Record) Summary {
	s := Summary{ByKey: map[string]*Key{}, ByModel: map[string]*Key{}}
	bucket := func(m map[string]*Key, id string, rec Record) *Key {
		k, ok := m[id]
		if !ok {
			k = &Key{Name: rec.KeyName}
			m[id] = k
		}
		k.PromptTokens += rec.PromptTokens
		k.CompletionTokens += rec.CompletionTokens
		k.Requests++
		return k
	}
	for _, rec := range records {
		s.TotalPromptTokens += rec.PromptTokens
		s.TotalCompletionTokens += rec.CompletionTokens
		s.Requests++
		bucket(s.ByKey, rec.Key, rec)
		bucket(s.ByModel, rec.Model, rec)
	}
	return s
}

// nowRFC3339 stamps records in UTC, second precision — precise
// enough for billing and stable in every timezone.
func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
