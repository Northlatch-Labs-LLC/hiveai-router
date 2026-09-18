// Package fsutil provides crash-safe file primitives shared by the
// config and store packages. Hive keeps all state in plain files the
// user can inspect; these helpers make sure a crash can never leave a
// half-written file behind.
package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// EnsureDir creates dir (and parents) if missing. Existing directories
// keep their permissions; new ones are created with perm.
func EnsureDir(dir string, perm os.FileMode) error {
	if err := os.MkdirAll(dir, perm); err != nil {
		return fmt.Errorf("fsutil: create %s: %w", dir, err)
	}
	return nil
}

// WriteFileAtomic writes data to dir/name so readers either see the
// previous contents or the complete new contents — never a partial
// write. It writes to a hidden temp file in the same directory (so the
// rename never crosses a filesystem boundary), fsyncs it, then renames
// it over the target. perm applies to the final file and the temp file
// (the temp file holds the same bytes, so it must not be wider than
// the target's intended mode).
func WriteFileAtomic(dir, name string, data []byte, perm os.FileMode) error {
	if err := EnsureDir(dir, 0755); err != nil {
		return err
	}
	if filepath.Base(name) != name || name == "" {
		return fmt.Errorf("fsutil: WriteFileAtomic requires a bare file name, got %q", name)
	}
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("fsutil: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("fsutil: chmod temp %s: %w", tmpName, err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("fsutil: write temp %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("fsutil: sync temp %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("fsutil: close temp %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("fsutil: rename into %s: %w", name, err)
	}
	return nil
}

// AppendLine appends one line (newline terminated) to dir/name, creating
// the file with perm if missing. Appending is not atomic across processes;
// it is used only for append-only ledgers (audit, usage) owned by a single
// Hive process.
func AppendLine(dir, name, line string, perm os.FileMode) error {
	if err := EnsureDir(dir, 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
	if err != nil {
		return fmt.Errorf("fsutil: open %s for append: %w", name, err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		return fmt.Errorf("fsutil: append to %s: %w", name, err)
	}
	return nil
}
