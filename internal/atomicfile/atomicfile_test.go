package atomicfile

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func assertFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Errorf("content = %q, want %q", got, content)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Errorf("mode = %o, want %o", info.Mode().Perm(), mode)
	}
}

func assertOnly(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		t.Errorf("entries = %v, want only %s", entries, name)
	}
}

func setUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func TestWriteCreatesTheFileWithContentAndMode(t *testing.T) {
	setUmask(t, 0o022)
	for _, mode := range []os.FileMode{0o644, 0o600} {
		dir := t.TempDir()
		path := filepath.Join(dir, "state.json")
		if err := Write(path, []byte("no newline added"), mode); err != nil {
			t.Fatal(err)
		}
		assertFile(t, path, "no newline added", mode)
		assertOnly(t, dir, "state.json")
	}
}

func TestWriteHonorsTheUmask(t *testing.T) {
	setUmask(t, 0o077)
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Write(path, []byte("private"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, "private", 0o600)
}

func TestWriteReplacesAnExistingFile(t *testing.T) {
	setUmask(t, 0o022)
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("a much longer old content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, "new", 0o644)
	assertOnly(t, dir, "state.json")
}

func TestWriteKeepsTheOldContentWhenItFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := Write(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if err := Write(path, []byte("new"), 0o644); err == nil {
		t.Error("Write succeeded in a read-only directory")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "old" {
		t.Errorf("content = %q, err = %v", got, err)
	}
	assertOnly(t, dir, "state.json")
}

func TestWriteRemovesTheTempFileWhenTheRenameFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new"), 0o644); err == nil {
		t.Error("Write replaced a directory")
	}
	assertOnly(t, dir, "state.json")
}

func TestConcurrentWritersLeaveOneCompleteFile(t *testing.T) {
	const writers, size = 50, 64 << 10
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			if err := Write(path, bytes.Repeat([]byte{byte('0' + i)}, size), 0o644); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != size || !bytes.Equal(got, bytes.Repeat(got[:1], size)) {
		t.Errorf("the file mixes writers or is cut off (%d bytes)", len(got))
	}
	assertOnly(t, dir, "state.json")
}
