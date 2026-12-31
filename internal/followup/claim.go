package followup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/atomicfile"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
)

// Claim is the local record of a run or an interactive session following up on a pull request.
type Claim struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Agent  string `json:"agent"`
	// RunID is the run or session holding the claim, "" once it let go.
	RunID string `json:"runId,omitempty"`
	// PID is the holder's process, 0 when an interactive session or nobody holds the claim.
	PID int `json:"pid,omitempty"`
	// Label is the changes-requested label the holder took off the PR. It is put back unless the follow-up is settled.
	Label string `json:"label,omitempty"`
	// Failures counts the follow-ups in a row that failed or were killed.
	Failures int `json:"failures,omitempty"`
	// StuckReason means the PR was given up on, but could not get StuckLabel and its comment yet.
	StuckReason string `json:"stuckReason,omitempty"`
}

// killed means the run holding the claim died before it could let go.
func (c Claim) killed() bool { return c.PID != 0 && c.RunID != "" }

// Claims are a project's claims, stored under its state directory.
type Claims struct {
	State string
	// AskLabel is the label a person adds to ask for a follow-up.
	AskLabel string
	// MaxFailures is how many follow-ups in a row may fail before the pull request is given up on.
	MaxFailures int
	IsAlive     func(pid int) bool
}

func (s Claims) dir() string { return filepath.Join(s.State, "prs") }

func (s Claims) path(number int) string {
	return filepath.Join(s.dir(), strconv.Itoa(number)+".json")
}

func (s Claims) Load(number int) (Claim, bool) {
	var c Claim
	data, err := os.ReadFile(s.path(number))
	if err != nil || json.Unmarshal(data, &c) != nil {
		return Claim{}, false
	}
	return c, true
}

// List returns every claim, by PR number.
func (s Claims) List() []Claim {
	entries, err := os.ReadDir(s.dir())
	if err != nil {
		return nil
	}
	var claims []Claim
	for _, e := range entries {
		number, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil {
			continue
		}
		if c, ok := s.Load(number); ok {
			claims = append(claims, c)
		}
	}
	slices.SortFunc(claims, func(a, b Claim) int { return a.Number - b.Number })
	return claims
}

func (s Claims) Save(c Claim) error {
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(s.path(c.Number), append(data, '\n'), 0o644)
}

// Drop removes a claim that owes its pull request nothing.
func (s Claims) Drop(number int) error {
	if err := os.Remove(s.path(number)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// held reports whether a live process holds the claim, or an interactive session that was not submitted or abandoned.
func (s Claims) held(c Claim) bool {
	if c.PID != 0 && s.IsAlive(c.PID) {
		return true
	}
	if c.RunID == "" {
		return false
	}
	sess, err := session.Load(s.State, c.RunID)
	return err == nil && (sess.Status == session.Open || sess.Status == session.Submitting)
}

// Held are the Keys of the pull requests someone follows up on right now.
func (s Claims) Held() map[string]bool {
	held := map[string]bool{}
	for _, c := range s.List() {
		if s.held(c) {
			held[Key(c.URL)] = true
		}
	}
	return held
}

// Take claims the pull request of req for a run, keeping what an earlier claim still owes. ok is false when someone else
// holds it, or when it only conflicts and an earlier claim first has to go through Recover. The caller holds the lock on
// runstate.ClaimLock.
func (s Claims) Take(req Request, agent, runID string, pid int) (c Claim, ok bool, err error) {
	c = Claim{Number: req.PR.Number, URL: req.PR.URL, Agent: agent, RunID: runID, PID: pid}
	if prev, found := s.Load(req.PR.Number); found {
		if s.held(prev) || (!req.Labelled && (prev.killed() || prev.StuckReason != "")) {
			return Claim{}, false, nil
		}
		c.Failures, c.Label = prev.Failures, prev.Label
	}
	if err := s.Save(c); err != nil {
		return Claim{}, false, err
	}
	return c, true, nil
}

// letGo saves what a claim still owes, without its holder.
func (s Claims) letGo(c Claim) error {
	c.RunID, c.PID = "", 0
	return s.Save(c)
}

// Release lets go of a claim whose follow-up did not finish. The label goes back on, so the pull request is picked again;
// after MaxFailures failed ones in a row it is given up on instead. On an error the claim stays, for Recover to finish.
// The caller holds c, and keeps holding it until the platform calls are done: once let go, the claim can be someone else's.
func (s Claims) Release(ctx context.Context, p platform.Platform, c Claim, failed bool) (gaveUp bool, err error) {
	if failed {
		c.Failures++
		if c.Failures >= s.MaxFailures {
			return true, s.GiveUp(ctx, p, c, fmt.Sprintf("%d run(s) in a row failed before they finished. Their logs have the errors.", c.Failures))
		}
	}
	if c.Label != "" {
		if err := p.AddLabel(ctx, c.Number, c.Label); err != nil {
			return false, errors.Join(fmt.Errorf("put the %q label back on PR #%d: %w", c.Label, c.Number, err), s.letGo(c))
		}
		c.Label = ""
	}
	if c.Failures > 0 {
		return false, s.letGo(c)
	}
	return false, s.Drop(c.Number)
}

const stuckIntro = "I could not finish the follow-up on this pull request and will leave it alone for now."

// IsStuckComment reports whether body is a comment GiveUp posted, which asks for nothing.
func IsStuckComment(body string) bool {
	return strings.HasPrefix(body, "🤖 **vteam ") && strings.Contains(body, stuckIntro)
}

// GiveUp ends the follow-ups on a pull request until a person asks again: it gets StuckLabel and a comment with the
// reason. On an error the claim stays, so the pull request is not picked for its conflicts and Recover tries again. Like
// Release, it holds c until the platform calls are done.
func (s Claims) GiveUp(ctx context.Context, p platform.Platform, c Claim, reason string) error {
	c = Claim{Number: c.Number, URL: c.URL, Agent: c.Agent, RunID: c.RunID, PID: c.PID, StuckReason: strings.TrimSpace(reason)}
	if err := s.Save(c); err != nil {
		return err
	}
	if err := p.AddLabel(ctx, c.Number, StuckLabel); err != nil {
		return errors.Join(fmt.Errorf("add the %q label to PR #%d: %w", StuckLabel, c.Number, err), s.letGo(c))
	}
	body := fmt.Sprintf("🤖 **vteam %s:** %s\n\n%s\n\nAdd the `%s` label to have me try again.", c.Agent, stuckIntro, c.StuckReason, s.AskLabel)
	if err := p.PostComment(ctx, c.Number, body); err != nil {
		return errors.Join(fmt.Errorf("comment on PR #%d: %w", c.Number, err), s.letGo(c))
	}
	return s.Drop(c.Number)
}

// Recovery is what Recover did about a claim nobody held anymore. Without GaveUp, Closed, or Err, the pull request can be
// picked again.
type Recovery struct {
	Claim
	Killed bool
	GaveUp bool
	// Closed means the pull request is no longer open, so nothing was owed.
	Closed bool
	Err    error
}

// Recover settles the claims of killed runs and abandoned interactive sessions, and those whose run could not reach the
// platform when it ended. It returns ctx's error when stopped between two claims.
func (s Claims) Recover(ctx context.Context, p platform.Lazy, lockTimeout time.Duration) ([]Recovery, error) {
	var recovered []Recovery
	for _, c := range s.List() {
		if ctx.Err() != nil {
			return recovered, ctx.Err()
		}
		if s.held(c) {
			continue
		}
		if r, report := s.recover(context.WithoutCancel(ctx), p, c.Number, lockTimeout); report {
			recovered = append(recovered, r)
		}
	}
	return recovered, nil
}

// recover reports false when there was nothing to do: somebody took the claim, or it only counts failures.
func (s Claims) recover(ctx context.Context, p platform.Lazy, number int, lockTimeout time.Duration) (r Recovery, report bool) {
	c, held, ok, err := s.takeOver(ctx, number, lockTimeout)
	if err != nil || !ok {
		return Recovery{Claim: Claim{Number: number}, Err: err}, err != nil
	}
	r = Recovery{Claim: c, Killed: c.killed()}
	pr, err := p(ctx).PullRequest(ctx, c.URL)
	switch {
	case err != nil:
		r.Err = errors.Join(err, s.Save(c))
	case pr.State != model.PROpen:
		r.Closed, r.Err = true, s.Drop(number)
	case c.StuckReason != "":
		r.GaveUp, r.Err = true, s.GiveUp(ctx, p(ctx), held, c.StuckReason)
	case c.killed() || c.Label != "" || c.RunID != "":
		r.GaveUp, r.Err = s.Release(ctx, p(ctx), held, c.killed())
	default:
		r.Err = s.Save(c)
		return r, r.Err != nil
	}
	return r, true
}

// takeOver holds the claim for this process, so no run takes it meanwhile. It returns the claim as it was and as held now.
func (s Claims) takeOver(ctx context.Context, number int, lockTimeout time.Duration) (was, held Claim, ok bool, err error) {
	l, err := lock.Acquire(ctx, runstate.ClaimLock(s.State), "merge-ensurer", lockTimeout)
	if err != nil {
		return Claim{}, Claim{}, false, err
	}
	defer l.Release()
	was, found := s.Load(number)
	if !found || s.held(was) {
		return Claim{}, Claim{}, false, nil
	}
	held = was
	held.RunID, held.PID = "", os.Getpid()
	return was, held, true, s.Save(held)
}
