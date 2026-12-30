// Package atomicfile replaces files so that a reader, a crash, or another writer never sees a half-written one. It does
// not prevent lost updates: callers that read a file, change it, and write it back need a lock where that matters.
package atomicfile

import (
	"crypto/rand"
	"os"
	"path/filepath"
)

// Write is os.WriteFile through a temp file in the same directory and a rename. A replaced file gets mode (before
// umask), not its old one. The temp file is hidden and ends in .tmp, so code listing a directory by suffix skips it.
func Write(path string, data []byte, mode os.FileMode) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+rand.Text()+".tmp")
	defer func() { _ = os.Remove(tmp) }()
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
