package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
)

// seedOldFiles writes 25 run states and logs over 30 days old for agent.
func seedOldFiles(t *testing.T, h *harness, agent string) {
	t.Helper()
	for i := range 25 {
		started := time.Now().AddDate(0, 0, -40-i)
		writeFile(t, filepath.Join(runstate.RunsDir(h.state), RunID(agent, started)+".json"), "{}")
		writeFile(t, runlog.Path(h.state, agent, started), "")
	}
}

func countFiles(t *testing.T, h *harness, agent string) (states, logs int) {
	t.Helper()
	entries, _ := os.ReadDir(runstate.RunsDir(h.state))
	for _, e := range entries {
		if name, _, ok := runstate.ParseFilename(e.Name()); ok && name == agent {
			states++
		}
	}
	entries, _ = os.ReadDir(runlog.AgentDir(h.state, agent))
	return states, len(entries)
}

func requireFiles(t *testing.T, h *harness, agent string, wantStates, wantLogs int) {
	t.Helper()
	if states, logs := countFiles(t, h, agent); states != wantStates || logs != wantLogs {
		t.Errorf("%s has %d states and %d logs, want %d and %d", agent, states, logs, wantStates, wantLogs)
	}
}

func TestRunPrunesItsOwnOldFiles(t *testing.T) {
	h := setup(t, project{})
	seedOldFiles(t, h, "test-agent")
	seedOldFiles(t, h, "other-test-agent")
	h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
	h.mustRun()
	requireFiles(t, h, "test-agent", 20, 20)
	requireFiles(t, h, "other-test-agent", 25, 25)
	out := h.out.String()
	requireContains(t, out, "removed 6 old run state(s) and 5 old log(s)")
	if strings.Index(out, "removed 6 old") > strings.Index(out, "test-agent completed in") {
		t.Errorf("the run should still end with its completion line:\n%s", out)
	}
}

func TestIdleRunPrunes(t *testing.T) {
	h := setup(t, project{agent: obj{"input": "task"}})
	seedOldFiles(t, h, "test-agent")
	h.mustRun()
	requireFiles(t, h, "test-agent", 20, 20)

	before := h.out.String()
	h.mustRun()
	requireNotContains(t, strings.TrimPrefix(h.out.String(), before), "old run state", "old log")
}

func TestHandOffPrunes(t *testing.T) {
	h := setup(t, project{agent: obj{"worktree": true}})
	seedOldFiles(t, h, "test-agent")
	h.mustHandOff()
	requireFiles(t, h, "test-agent", 20, 20)
}

func TestRunWithoutTheLockPrunesNothing(t *testing.T) {
	h := setup(t, project{})
	seedOldFiles(t, h, "test-agent")
	holdAgentLock(t, h)
	d := h.deps()
	d.LockTimeout = 50 * time.Millisecond
	agent, _ := config.ResolveAgent("test-agent", h.cwd)
	_ = Run(context.Background(), d, agent, Options{})
	requireFiles(t, h, "test-agent", 25, 25)
}

func TestFailureToPruneIsAWarning(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h := setup(t, project{})
	seedOldFiles(t, h, "test-agent")
	dir := runlog.AgentDir(h.state, "test-agent")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
	h.mustRun()
	requireContains(t, h.out.String(), "! failed to remove old run states and logs: ", "test-agent completed in")
}
