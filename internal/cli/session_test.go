package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
)

func sessionProject(t *testing.T, status session.Status) (string, string) {
	t.Helper()
	t.Setenv("VTEAM_STATE_DIR", t.TempDir())
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, "vteam"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, _, err := statedir.Open(project)
	if err != nil {
		t.Fatal(err)
	}
	runID := "20261203-120000-coder"
	if err := session.Save(p.Dir(), session.Session{RunID: runID, Agent: "coder", Status: status}); err != nil {
		t.Fatal(err)
	}
	return project, runID
}

func TestSubmitRejectsClosedSessions(t *testing.T) {
	tests := []struct {
		status session.Status
		want   string
	}{
		{session.Abandoned, "was abandoned"},
		{session.Removed, "was abandoned"},
		{session.Submitting, "already submitted"},
		{session.Submitted, "already submitted"},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			project, runID := sessionProject(t, tt.status)

			err := submit(context.Background(), project, runID, strings.NewReader(`{"status":"completed","summary":"done"}`))

			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestSubmitSaysWhatBecameOfTheSessionWhileItWaitedForTheLock(t *testing.T) {
	for status, want := range map[session.Status]string{
		session.Abandoned:  "was abandoned",
		session.Removed:    "was abandoned",
		session.Submitting: "already submitted",
	} {
		t.Run(string(status), func(t *testing.T) {
			project, runID := sessionProject(t, session.Open)
			p, _, err := statedir.Open(project)
			if err != nil {
				t.Fatal(err)
			}
			l, err := lock.Acquire(context.Background(), session.SubmitLock(p.Dir(), runID), "submit", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			settle := inputFunc(func() {
				s, _ := session.Load(p.Dir(), runID)
				s.Status = status
				if err := session.Save(p.Dir(), s); err != nil {
					t.Error(err)
				}
				l.Release()
			})

			err = submit(context.Background(), project, runID, io.MultiReader(settle, strings.NewReader(`{"status":"completed","summary":"done"}`)))

			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to contain %q", err, want)
			}
		})
	}
}

// inputFunc is an empty reader that runs when submit reads its input, after its first check of the session.
type inputFunc func()

func (f inputFunc) Read([]byte) (int, error) {
	f()
	return 0, io.EOF
}

func TestSubmitAsksForFixedJSONWhenOutputIsInvalid(t *testing.T) {
	project, runID := sessionProject(t, session.Open)

	err := submit(context.Background(), project, runID, strings.NewReader("not json"))

	if err == nil || !strings.Contains(err.Error(), "fix the JSON and submit again") {
		t.Errorf("err = %v, want a hint to fix the JSON", err)
	}
}

func TestSubmitFailsForUnknownSession(t *testing.T) {
	project, _ := sessionProject(t, session.Open)

	err := submit(context.Background(), project, "no-such-run", strings.NewReader("{}"))

	if !errors.Is(err, session.ErrNotFound) {
		t.Errorf("err = %v, want session.ErrNotFound", err)
	}
}

func TestFinalizeRefusesSessionThatIsNotSubmitting(t *testing.T) {
	project, runID := sessionProject(t, session.Open)

	err := finalize(context.Background(), project, runID)

	want := "session " + runID + " is open, not submitting"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestFinalizeRefusesWhileAnotherFinalizeIsAlive(t *testing.T) {
	project, runID := sessionProject(t, session.Submitting)
	p, _, err := statedir.Open(project)
	if err != nil {
		t.Fatal(err)
	}
	l, err := lock.Acquire(context.Background(), session.FinalizeLock(p.Dir(), runID), "finalize", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	err = finalize(context.Background(), project, runID)

	if err == nil || !strings.Contains(err.Error(), "already being finalized") {
		t.Errorf("err = %v", err)
	}
	if s, _ := session.Load(p.Dir(), runID); s.Status != session.Submitting {
		t.Errorf("status = %s", s.Status)
	}
}

func TestFinalizeLogsWhyItCouldNotStart(t *testing.T) {
	project, runID := sessionProject(t, session.Submitting)
	logPath := filepath.Join(t.TempDir(), "run.log")
	t.Setenv(runlog.Env, logPath)

	if err := finalize(context.Background(), project, runID); err == nil {
		t.Fatal("finalized a session whose agent does not exist")
	}

	data, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(data), "coder") {
		t.Errorf("log = %q, err = %v", data, err)
	}
}
