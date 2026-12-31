// Package session persists interactive runs under <project state>/sessions: the state a run hands off to the
// interactive Claude session, and what `vteam submit` needs to settle it.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/leodnlv/vteam/internal/atomicfile"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
)

type Status string

const (
	Open       Status = "open"
	Submitting Status = "submitting"
	Submitted  Status = "submitted"
	Abandoned  Status = "abandoned"
	// Removed is an abandoned session whose worktree and branch were cleaned up; session.json stays for the stats.
	Removed Status = "removed"
)

type Session struct {
	RunID        string `json:"runId"`
	Agent        string `json:"agent"`
	Status       Status `json:"status"`
	StartedAt    string `json:"startedAt"`
	Handle       string `json:"handle"`
	WorktreePath string `json:"worktreePath"`
	// Branch is the local branch; PushBranch the remote branch it is pushed to (the PR branch on follow-ups).
	Branch     string `json:"branch"`
	PushBranch string `json:"pushBranch"`
	// RemoteSHA is PushBranch's commit on origin at hand-off ("" for a new branch) or after the last submit that
	// pushed; the push lease.
	RemoteSHA string `json:"remoteSha,omitempty"`
	// PushingSHA is the commit a submit set out to push, saved before the push and cleared once RemoteSHA records it.
	// While set, that push may or may not have landed.
	PushingSHA string `json:"pushingSha,omitempty"`
	// StartSHA is HEAD at hand-off; commits past it are published even without a commit message.
	StartSHA string                   `json:"startSha"`
	Task     *model.Task              `json:"task,omitempty"`
	FollowUp *model.PRFollowUpContext `json:"followUp,omitempty"`
	// PickedPR means the run picked FollowUp's pull request itself, so the session holds a claim on it and not on Task.
	PickedPR bool `json:"pickedPR,omitempty"`
	// CodeReview is the pull request an input: review session reviews; submitting posts the review.
	CodeReview *model.CodeReviewContext `json:"codeReview,omitempty"`
	Focus      string                   `json:"focus,omitempty"`
	LogPath    string                   `json:"logPath"`
	// Scratch marks a worktree made only to host the session for an agent without worktree: true.
	Scratch bool `json:"scratch,omitempty"`
	// InUserSession means the window was opened in the user's own tmux session, so closing it never ends the
	// session; a window in the dedicated vteam session (vteam ran outside tmux) is left for the user to close.
	InUserSession bool `json:"inUserSession,omitempty"`
	// CreatedTasks are the findings already turned into tasks, saved one by one so a resubmit does not create them again.
	CreatedTasks []CreatedTask `json:"createdTasks,omitempty"`
	// RepliedThreads are the review threads already replied to, saved one by one so a resubmit does not reply again.
	RepliedThreads []RepliedThread `json:"repliedThreads,omitempty"`
	// Outcome, MemoryUpdate, and MemoryFacts are set by submit for the detached finalize step.
	Outcome      *model.RunOutcome `json:"outcome,omitempty"`
	MemoryUpdate string            `json:"memoryUpdate,omitempty"`
	MemoryFacts  []string          `json:"memoryFacts,omitempty"`
	// HookDone and MemoryDone are the finalize steps that finished, which a retried finalize skips.
	HookDone   bool `json:"hookDone,omitempty"`
	MemoryDone bool `json:"memoryDone,omitempty"`
}

// CreatedTask is a task created from a finding, with what is needed to recognize that finding in another output.
type CreatedTask struct {
	Ref   string   `json:"ref"`
	Title string   `json:"title"`
	Files []string `json:"files,omitempty"`
	// NotInInbox means aven added the task but the edit that keeps it in inbox failed.
	NotInInbox bool `json:"notInInbox,omitempty"`
}

// RepliedThread is a review thread a submit replied to, by its platform ID.
type RepliedThread struct {
	ID       string `json:"id"`
	Resolved bool   `json:"resolved,omitempty"`
}

// Root takes the project state directory (statedir.Project.Dir); so do the other functions here.
func Root(state string) string { return filepath.Join(state, "sessions") }

func Dir(state, runID string) string { return filepath.Join(Root(state), runID) }

func path(state, runID string) string { return filepath.Join(Dir(state, runID), "session.json") }

func SystemPromptPath(state, runID string) string {
	return filepath.Join(Dir(state, runID), "system-prompt.md")
}

func PromptPath(state, runID string) string { return filepath.Join(Dir(state, runID), "prompt.md") }

func WorkmuxConfigPath(state, runID string) string {
	return filepath.Join(Dir(state, runID), "workmux.yaml")
}

// SubmitLock is the lock resource a submit holds while it runs, and the merge ensurer while it abandons the session.
func SubmitLock(state, runID string) string { return filepath.Join(Dir(state, runID), "submit") }

// FinalizeLock is the lock resource a finalize holds while it runs.
func FinalizeLock(state, runID string) string { return filepath.Join(Dir(state, runID), "finalize") }

// Finalizing reports whether a live process is finalizing the session.
func Finalizing(state, runID string) bool {
	_, live := lock.ReadLive(lock.Dir(FinalizeLock(state, runID)))
	return live
}

func EnsureDir(state, runID string) error {
	return os.MkdirAll(Dir(state, runID), 0o755)
}

func Save(state string, s Session) error {
	if err := EnsureDir(state, s.RunID); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path(state, s.RunID), append(data, '\n'), 0o644)
}

var ErrNotFound = errors.New("no interactive session found")

func Load(state, runID string) (Session, error) {
	data, err := os.ReadFile(path(state, runID))
	if errors.Is(err, os.ErrNotExist) {
		return Session{}, fmt.Errorf("%w with id %s", ErrNotFound, runID)
	}
	if err != nil {
		return Session{}, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return Session{}, fmt.Errorf("session %s: %w", runID, err)
	}
	return s, nil
}

// List returns every readable session, oldest first.
func List(state string) []Session {
	entries, err := os.ReadDir(Root(state))
	if err != nil {
		return nil
	}
	var sessions []Session
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if s, err := Load(state, e.Name()); err == nil {
			sessions = append(sessions, s)
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].StartedAt < sessions[j].StartedAt })
	return sessions
}

// IsOpen reports whether the session still works on its task.
func (s Session) IsOpen() bool { return s.Status == Open || s.Status == Submitting }

// HoldsWorktree reports whether the session is not yet submitted or removed, so its worktree must be left alone.
func (s Session) HoldsWorktree() bool { return s.Status != Submitted && s.Status != Removed }

func ListOpen(state string) []Session {
	var open []Session
	for _, s := range List(state) {
		if s.IsOpen() {
			open = append(open, s)
		}
	}
	return open
}

// WorktreePaths are the worktrees of sessions not yet submitted or removed, which `vteam clean` must leave alone.
func WorktreePaths(state string) []string {
	var paths []string
	for _, s := range List(state) {
		if s.HoldsWorktree() {
			paths = append(paths, s.WorktreePath)
		}
	}
	return paths
}

func canonical(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

// FindByDir returns the session whose worktree contains dir.
func FindByDir(state, dir string) (Session, error) {
	dir = canonical(dir)
	for _, s := range List(state) {
		root := canonical(s.WorktreePath)
		if dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)) {
			return s, nil
		}
	}
	return Session{}, fmt.Errorf("%w for %s", ErrNotFound, dir)
}

// ProjectDir finds the vteam project for dir: dir itself when it holds vteam/, otherwise the main checkout of
// the git repository dir is a worktree of.
func ProjectDir(ctx context.Context, dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "vteam")); err == nil {
		return dir, nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return "", fmt.Errorf("%s is not a vteam project or a worktree of one", dir)
	}
	main := filepath.Dir(strings.TrimSpace(string(out)))
	if _, err := os.Stat(filepath.Join(main, "vteam")); err != nil {
		return "", fmt.Errorf("%s is not a vteam project or a worktree of one", dir)
	}
	return main, nil
}
