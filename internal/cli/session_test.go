package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
