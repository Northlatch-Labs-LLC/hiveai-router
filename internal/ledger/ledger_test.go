package ledger

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestAppendReadRoundTrip(t *testing.T) {
	l, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := l.Append(Record{
			Key: MaskKey("sk-live-key-" + strconv.Itoa(i)),
			KeyName: "client-" + strconv.Itoa(i),
			Model: "model-a",
			Provider: "tier1",
			Account: "a1",
			PromptTokens: 100 * (i + 1),
			CompletionTokens: 10 * (i + 1),
			Status: 200,
		}); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := l.Read(0)
	if err != nil || len(recs) != 3 {
		t.Fatalf("read = %d err %v", len(recs), err)
	}
	if recs[0].Time == "" {
		t.Fatal("records must be time-stamped")
	}
	if recs[2].PromptTokens != 300 {
		t.Fatalf("order broken: %+v", recs[2])
	}
	// Keys are masked, never stored raw.
	raw, _ := os.ReadFile(filepath.Join(l.dir, "usage.jsonl"))
	if len(raw) == 0 {
		t.Fatal("empty ledger")
	}
	if s := string(raw); len(s) > 0 && (s == "" || contains(s, "sk-live-key-")) {
		t.Fatal("raw client key leaked into the ledger")
	}
	// Limit reads the newest tail.
	tail, _ := l.Read(1)
	if len(tail) != 1 || tail[0].PromptTokens != 300 {
		t.Fatalf("tail = %+v", tail)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestMaskKey(t *testing.T) {
	if got := MaskKey("sk-live-abcdef1234"); got != "••••1234" {
		t.Fatalf("mask = %q", got)
	}
	if got := MaskKey("short"); got != "••••" {
		t.Fatalf("short = %q", got)
	}
	if got := MaskKey(""); got != "••••" {
		t.Fatalf("empty = %q", got)
	}
}

func TestTornTailToleratedMidFileCorruptFails(t *testing.T) {
	l, _ := New(t.TempDir())
	l.Append(Record{Key: "••••aaaa", Model: "m", PromptTokens: 1})
	// Torn tail: no newline.
	f, _ := os.OpenFile(filepath.Join(l.dir, "usage.jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
	f.WriteString(`{"key":"••••bbbb","prompt_to`)
	f.Close()
	if _, err := l.Read(0); err != nil {
		t.Fatalf("torn tail must be skipped: %v", err)
	}
	// Corruption mid-file is a hard error.
	os.WriteFile(filepath.Join(l.dir, "usage.jsonl"),
		[]byte("{\"corrupt\":!\n{\"key\":\"x\"}\n"), 0o600)
	if _, err := l.Read(0); err == nil {
		t.Fatal("mid-file corruption must surface")
	}
}

func TestSummarize(t *testing.T) {
	recs := []Record{
		{Key: "••••1111", KeyName: "hive", Model: "model-a", PromptTokens: 100, CompletionTokens: 50},
		{Key: "••••1111", KeyName: "hive", Model: "model-b", PromptTokens: 30, CompletionTokens: 10},
		{Key: "••••2222", KeyName: "other", Model: "model-a", PromptTokens: 20, CompletionTokens: 5},
	}
	s := Summarize(recs)
	if s.Requests != 3 || s.TotalPromptTokens != 150 || s.TotalCompletionTokens != 65 {
		t.Fatalf("totals = %+v", s)
	}
	if k := s.ByKey["••••1111"]; k.PromptTokens != 130 || k.Requests != 2 || k.Name != "hive" {
		t.Fatalf("by-key = %+v", k)
	}
	if m := s.ByModel["model-a"]; m.PromptTokens != 120 || m.Requests != 2 {
		t.Fatalf("by-model = %+v", m)
	}
	// Empty input: zero totals, non-nil maps.
	e := Summarize(nil)
	if e.Requests != 0 || e.ByKey == nil || e.ByModel == nil {
		t.Fatalf("empty = %+v", e)
	}
}

func TestReadMissingFileIsEmpty(t *testing.T) {
	l, _ := New(t.TempDir())
	recs, err := l.Read(0)
	if err != nil || recs != nil {
		t.Fatalf("missing file: %v %v", recs, err)
	}
}

func TestConcurrentAppends(t *testing.T) {
	l, _ := New(t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l.Append(Record{Key: MaskKey("sk-live-bulk-0000" + strconv.Itoa(i)), Model: "m", PromptTokens: i})
		}(i)
	}
	wg.Wait()
	recs, err := l.Read(0)
	if err != nil || len(recs) != 32 {
		t.Fatalf("ledger lost writes: %d %v", len(recs), err)
	}
	// Every write is a distinct record: count unique keys.
	seen := map[string]bool{}
	for _, r := range recs {
		seen[r.Key] = true
	}
	if len(seen) != 32 {
		t.Fatalf("distinct = %d", len(seen))
	}
}
