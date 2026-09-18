package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtomicWritesContentAndMode(t *testing.T) {
	dir := t.TempDir()
	if err := WriteFileAtomic(dir, "state.json", []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != `{"a":1}` {
		t.Fatalf("content = %q", data)
	}
	info, err := os.Stat(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
	}
}

func TestWriteFileAtomicOverwritesPrevious(t *testing.T) {
	dir := t.TempDir()
	if err := WriteFileAtomic(dir, "state.json", []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(dir, "state.json", []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if string(data) != "v2" {
		t.Fatalf("content = %q, want v2", data)
	}
}

func TestWriteFileAtomicLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		if err := WriteFileAtomic(dir, "state.json", []byte("v"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("dir contains %v, want only state.json", names)
	}
}

func TestWriteFileAtomicRejectsPathSeparators(t *testing.T) {
	dir := t.TempDir()
	if err := WriteFileAtomic(dir, "../evil.txt", []byte("x"), 0o600); err == nil {
		t.Fatal("expected error for path traversal in name")
	}
	if err := WriteFileAtomic(dir, "sub/dir/file.json", []byte("x"), 0o600); err == nil {
		t.Fatal("expected error for nested name")
	}
}

func TestWriteFileAtomicCreatesParentDirs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b", "c")
	if err := WriteFileAtomic(dir, "state.json", []byte("{}"), 0o600); err != nil {
		t.Fatalf("write into nested dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("stat: %v", err)
	}
}

func TestWriteFileAtomicUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission bits are not enforced")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if err := WriteFileAtomic(dir, "state.json", []byte("x"), 0o600); err == nil {
		t.Fatal("expected error for read-only dir")
	}
}

func TestAppendLineCreatesAndAppends(t *testing.T) {
	dir := t.TempDir()
	if err := AppendLine(dir, "ledger.jsonl", `{"n":1}`, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendLine(dir, "ledger.jsonl", `{"n":2}`, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 || lines[0] != `{"n":1}` || lines[1] != `{"n":2}` {
		t.Fatalf("ledger = %q", data)
	}
	info, _ := os.Stat(filepath.Join(dir, "ledger.jsonl"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o", info.Mode().Perm())
	}
}
