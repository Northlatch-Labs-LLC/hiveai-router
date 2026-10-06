// Package budget tracks each client key's monthly token spend so
// plans can cap usage. The tracker replays the ledger for the
// current month at boot (and at month roll), then counts live —
// the billing file stays the source of truth across restarts.
package budget

import (
	"fmt"
	"sync"
	"time"

	"github.com/weir-social/hiveai-router/internal/ledger"
)

// Tracker counts monthly tokens per key id.
type Tracker struct {
	led *ledger.Ledger

	mu    sync.Mutex
	month string
	used  map[string]int64
}

// New primes the current month from the ledger.
func New(led *ledger.Ledger) (*Tracker, error) {
	t := &Tracker{led: led, month: monthNow()}
	if err := t.replay(); err != nil {
		return nil, err
	}
	return t, nil
}

func monthNow() string { return time.Now().UTC().Format("2006-01") }

func (t *Tracker) replay() error {
	recs, err := t.led.Read(0)
	if err != nil {
		return fmt.Errorf("budget: replay ledger: %w", err)
	}
	used := make(map[string]int64, len(recs)/4+1)
	for _, rec := range recs {
		if rec.Month() == t.month && rec.KeyID != "" {
			used[rec.KeyID] += int64(rec.PromptTokens) + int64(rec.CompletionTokens)
		}
	}
	t.used = used
	return nil
}

// roll re-primes when the calendar month changes.
func (t *Tracker) roll() error {
	m := monthNow()
	if m == t.month {
		return nil
	}
	t.month = m
	return t.replay()
}

// Used returns tokens spent this month by key id.
func (t *Tracker) Used(keyID string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.roll()
	return t.used[keyID]
}

// Snapshot copies the current month's counters.
func (t *Tracker) Snapshot() (month string, used map[string]int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.roll()
	out := make(map[string]int64, len(t.used))
	for k, v := range t.used {
		out[k] = v
	}
	return t.month, out
}

// Add meters completed spend.
func (t *Tracker) Add(keyID string, tokens int64) {
	if keyID == "" || tokens <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.roll()
	t.used[keyID] += tokens
}

// ErrExhausted is returned by Check when a key is over budget.
var ErrExhausted = fmt.Errorf("monthly token budget exhausted")

// Check reports whether keyID may spend more tokens under limit
// (limit <= 0 means unlimited).
func (t *Tracker) Check(keyID string, limit int64) error {
	if limit <= 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.roll()
	if t.used[keyID] >= limit {
		return ErrExhausted
	}
	return nil
}
