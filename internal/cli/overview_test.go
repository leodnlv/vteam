package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
)

const fakeAvenScript = `#!/bin/sh
echo "$1" >> "$AVEN_CALLS"
task='{"ref":"APP-1","title":"Old","status":"todo","priority":"low","updated_at":"2026-01-01T00:00:00Z"}'
case "$1" in
list) echo "[$task]" ;;
show) echo "{\"task\":$task}" ;;
esac
`

func TestLoadAllStatusReusesTaskDetailsOnlyWithACache(t *testing.T) {
	bin, project := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	t.Setenv("VTEAM_STATE_DIR", t.TempDir())
	t.Setenv("AVEN_CALLS", calls)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "aven"), []byte(fakeAvenScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, "vteam"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "vteam", "vteam.config.json"), []byte(`{"baseBranch":"main","tasks":{"maxRetries":3,"project":"app"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := statedir.Open(project); err != nil {
		t.Fatal(err)
	}
	shows := func(cache *tasks.DetailCache) int {
		t.Helper()
		if err := os.WriteFile(calls, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		o, err := loadAllStatus(context.Background(), time.Hour, cache)
		if err != nil {
			t.Fatal(err)
		}
		if len(o.Board.Tasks) != 1 {
			t.Fatalf("board = %+v", o.Board)
		}
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "show")
	}

	cache := tasks.NewDetailCache(time.Now)
	if n := shows(cache); n != 1 {
		t.Errorf("first refresh ran %d aven show, want 1", n)
	}
	if n := shows(cache); n != 0 {
		t.Errorf("second refresh ran %d aven show, want 0", n)
	}
	cache.Forget()
	if n := shows(cache); n != 1 {
		t.Errorf("refresh after Forget ran %d aven show, want 1", n)
	}
	if n := shows(nil); n == 0 {
		t.Error("loading without a cache reused task details")
	}
}
