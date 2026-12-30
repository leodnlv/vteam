package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/session"
)

// hookScript makes the real claude runner run a shell script that first adds a line to the returned file.
func (h *harness) hookScript(body string) (runs string) {
	h.t.Helper()
	runs = filepath.Join(h.cwd, "hook-runs")
	bin := filepath.Join(h.cwd, "claude.sh")
	script := "#!/bin/sh\necho run >> " + claude.ShellQuote(runs) + "\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.claudeCLI = &claude.CLI{Binary: bin, Log: h.logger, KillDelay: time.Second}
	return runs
}

func hookRunCount(runs string) int {
	data, _ := os.ReadFile(runs)
	return strings.Count(string(data), "run\n")
}

func submittedWithHook(t *testing.T) (*harness, *config.Agent, session.Session) {
	t.Helper()
	h := setup(t, project{onFinish: true})
	s, err := h.submit(h.mustHandOff(), jsonText(obj{"status": "completed", "summary": "Done."}))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		t.Fatal(err)
	}
	return h, agent, s
}

func TestFinalizeStoppedDuringTheHookRunsItAgainWithTheRealRunner(t *testing.T) {
	h, agent, s := submittedWithHook(t)
	runs := h.hookScript("exec sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for hookRunCount(runs) == 0 && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	if err := Finalize(ctx, h.deps(), agent, s); !errors.Is(err, log.ErrStopped) {
		t.Errorf("err = %v", err)
	}
	s = h.reload(s)
	if s.Status != session.Submitting || s.HookDone || len(h.git.removed) != 0 {
		t.Errorf("status %s, hookDone %v, removed %v", s.Status, s.HookDone, h.git.removed)
	}

	h.hookScript("exit 0")
	h.finalize(s)
	if n := hookRunCount(runs); n != 2 {
		t.Errorf("hook ran %d times", n)
	}
	if s = h.reload(s); s.Status != session.Submitted || !s.HookDone {
		t.Errorf("status %s, hookDone %v", s.Status, s.HookDone)
	}
}

func TestFailedHookIsOverAndSaysWhyWithTheRealRunner(t *testing.T) {
	h, _, s := submittedWithHook(t)
	runs := h.hookScript("echo 'Invalid API key' >&2; exit 3")
	h.finalize(s)
	requireContains(t, h.out.String(), "on-finish hook failed: claude exited with code 3: Invalid API key")
	s = h.reload(s)
	if s.Status != session.Submitted || !s.HookDone || hookRunCount(runs) != 1 {
		t.Errorf("status %s, hookDone %v, runs %d", s.Status, s.HookDone, hookRunCount(runs))
	}
}

func TestHeadlessRunCompletesWhenItsHookFails(t *testing.T) {
	h := setup(t, project{onFinish: true})
	h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."})).
		then(func(claude.Options) claude.Result {
			return claude.Result{ExitCode: 1, ErrorText: "Credit balance is too low"}
		})
	h.mustRun()
	requireContains(t, h.out.String(), "on-finish hook failed: claude exited with code 1: Credit balance is too low", "✓ test-agent completed")
}
