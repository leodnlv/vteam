package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leodnlv/vteam/internal/run"
)

func writeAgentDir(t *testing.T, project, name, agentJSON string) {
	t.Helper()
	t.Setenv("VTEAM_STATE_DIR", t.TempDir())
	dir := filepath.Join(project, "vteam", "agents", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENT.md"), []byte("You are an agent.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if agentJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "agent.json"), []byte(agentJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunAgentRejectsUnknownAgent(t *testing.T) {
	project := t.TempDir()

	err := runAgent(context.Background(), project, "ghost", run.Options{})

	if err == nil || !strings.Contains(err.Error(), `agent "ghost" not found`) {
		t.Errorf("err = %v, want agent not found", err)
	}
}

func TestRunAgentRejectsTaskFlagForNonTaskAgent(t *testing.T) {
	project := t.TempDir()
	writeAgentDir(t, project, "analyst", `{"output": "task"}`)

	err := runAgent(context.Background(), project, "analyst", run.Options{Task: "APP-1"})

	want := `--task only works for agents with input: "task"`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestRunAgentInteractiveNeedsWorkmux(t *testing.T) {
	project := t.TempDir()
	writeAgentDir(t, project, "coder", "")
	t.Setenv("PATH", t.TempDir())

	err := runAgent(context.Background(), project, "coder", run.Options{Interactive: true})

	if err == nil || !strings.Contains(err.Error(), "need workmux on PATH") {
		t.Errorf("err = %v, want workmux missing error", err)
	}
}
