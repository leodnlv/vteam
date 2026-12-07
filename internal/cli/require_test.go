package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/log"
)

func TestRequireVteamDirAcceptsProjectWithVteamDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "vteam"), 0o755); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer

	err := requireVteamDir(dir, &errOut)

	if err != nil {
		t.Fatalf("requireVteamDir() = %v, want nil", err)
	}
	if errOut.Len() != 0 {
		t.Errorf("wrote %q, want no output", errOut.String())
	}
}

func TestRequireVteamDirReportsMissingDirectory(t *testing.T) {
	var errOut bytes.Buffer

	err := requireVteamDir(t.TempDir(), &errOut)

	if !errors.Is(err, log.ErrReported) {
		t.Fatalf("requireVteamDir() = %v, want log.ErrReported", err)
	}
	want := "No vteam/ directory found. Run 'vteam init' first."
	if got := ansi.Strip(errOut.String()); !bytes.Contains([]byte(got), []byte(want)) {
		t.Errorf("output = %q, want it to contain %q", got, want)
	}
}
