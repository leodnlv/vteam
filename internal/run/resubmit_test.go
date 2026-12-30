package run

import (
	"errors"
	"regexp"
	"testing"

	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
)

var (
	resubmitDoc   = jsonText(obj{"status": "completed", "summary": "Fixed."})
	leaseRejected = regexp.MustCompile(`stale info|rejected`)
)

type resubmitCase struct {
	*harness
	git    *pushHook
	origin string
	s      session.Session
}

// handOffWithOrigin hands a task off to a session in a real worktree of a repository with a real origin.
func handOffWithOrigin(t *testing.T, followUp bool) *resubmitCase {
	t.Helper()
	h := setup(t, project{agent: worktreeTaskAgent})
	origin := gittest.Init(t)
	gittest.Run(t, h.cwd, "init", "-q", "-b", "main")
	gittest.Run(t, h.cwd, "config", "user.email", "test@example.com")
	gittest.Run(t, h.cwd, "config", "user.name", "test")
	gittest.Run(t, h.cwd, "remote", "add", "origin", origin)
	if followUp {
		gittest.Run(t, origin, "checkout", "-q", "-b", prBranch)
		gittest.Commit(t, origin, "pr.txt", "pr\n")
		gittest.Run(t, origin, "checkout", "-q", "main")
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
	} else {
		seedTask(h, model.Task{})
	}
	g := &pushHook{Git: git.New(log.Discard())}
	g.RetryDelays = nil
	h.realGit, h.workmux.realRepo = g, h.cwd
	return &resubmitCase{harness: h, git: g, origin: origin, s: h.mustHandOff()}
}

func (c *resubmitCase) commit(file string) string {
	c.t.Helper()
	return gittest.Commit(c.t, c.s.WorktreePath, file, "x\n")
}

func (c *resubmitCase) remoteHead() string {
	c.t.Helper()
	return gittest.Run(c.t, c.origin, "rev-parse", c.s.PushBranch)
}

func (c *resubmitCase) pushAsSomeoneElse() string {
	c.t.Helper()
	gittest.Run(c.t, c.origin, "checkout", "-q", c.s.PushBranch)
	head := gittest.Commit(c.t, c.origin, "human.txt", "x\n")
	gittest.Run(c.t, c.origin, "checkout", "-q", "main")
	return head
}

func (c *resubmitCase) failTaskUpdate() {
	c.tasks.FailUpdate = func(_ string, u tasks.Update) error {
		if u.Metadata[model.MetaCompleted] != "" {
			return errors.New("database is locked")
		}
		return nil
	}
}

// submitAndFail submits what the worktree has; the submit must fail or crash, and leave the session open.
func (c *resubmitCase) submitAndFail() error {
	c.t.Helper()
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = errors.New("killed")
			}
		}()
		_, err = c.submit(c.reload(c.s), resubmitDoc)
	}()
	if err == nil {
		c.t.Fatal("submit succeeded")
	}
	if got := c.reload(c.s).Status; got != session.Open {
		c.t.Fatalf("status = %s", got)
	}
	c.tasks.FailUpdate, c.git.afterPush = nil, nil
	return err
}

func (c *resubmitCase) requireSubmitted(head string) {
	c.t.Helper()
	if _, err := c.submit(c.reload(c.s), resubmitDoc); err != nil {
		c.t.Fatalf("resubmit: %v", err)
	}
	if got := c.remoteHead(); got != head {
		c.t.Errorf("origin = %s, want %s", got, head)
	}
	task := c.tasks.Task(c.s.Task.Ref)
	if !tasks.InReview(task) {
		c.t.Errorf("task not in review: %+v", task)
	}
}

func (c *resubmitCase) requireRejected(remote string) {
	c.t.Helper()
	if err := c.submitAndFail(); !leaseRejected.MatchString(err.Error()) {
		c.t.Errorf("err = %v", err)
	}
	if got := c.remoteHead(); got != remote {
		c.t.Errorf("origin = %s, want the other person's commit %s", got, remote)
	}
}

func TestInteractiveResubmitAfterPush(t *testing.T) {
	// Each interruption happens after the push landed on origin.
	interruptions := map[string]func(*resubmitCase){
		"the task update failed": (*resubmitCase).failTaskUpdate,
		"a crash before the push was recorded": func(c *resubmitCase) {
			c.git.afterPush = func(error) error { panic("killed") }
		},
	}
	branches := map[string]bool{"new branch": false, "PR branch": true}
	for branch, followUp := range branches {
		for name, interrupt := range interruptions {
			t.Run(branch+", "+name, func(t *testing.T) {
				start := func(t *testing.T) *resubmitCase {
					c := handOffWithOrigin(t, followUp)
					first := c.commit("first.txt")
					interrupt(c)
					_ = c.submitAndFail()
					if got := c.remoteHead(); got != first {
						t.Fatalf("first push did not land: origin = %s", got)
					}
					return c
				}

				t.Run("the same commit", func(t *testing.T) {
					t.Parallel()
					c := start(t)
					c.requireSubmitted(c.remoteHead())
				})
				t.Run("one more commit", func(t *testing.T) {
					t.Parallel()
					c := start(t)
					c.requireSubmitted(c.commit("second.txt"))
				})
				t.Run("interrupted twice", func(t *testing.T) {
					t.Parallel()
					c := start(t)
					c.commit("second.txt")
					interrupt(c)
					_ = c.submitAndFail()
					c.requireSubmitted(c.commit("third.txt"))
				})
				t.Run("someone else pushed in between", func(t *testing.T) {
					t.Parallel()
					c := start(t)
					human := c.pushAsSomeoneElse()
					c.commit("second.txt")
					c.requireRejected(human)
					c.requireRejected(human)
				})
			})
		}
	}
}

func TestInteractiveResubmitAfterALandedPushReportedAnError(t *testing.T) {
	c := handOffWithOrigin(t, false)
	c.commit("first.txt")
	c.git.afterPush = func(error) error { return errors.New("the remote end hung up unexpectedly") }
	_ = c.submitAndFail()
	c.requireSubmitted(c.commit("second.txt"))
}

func TestInteractiveResubmitWithMoreCommitsUsesThePROfTheFirstSubmit(t *testing.T) {
	c := handOffWithOrigin(t, false)
	c.commit("first.txt")
	c.failTaskUpdate()
	_ = c.submitAndFail()

	c.platform.createErr = errors.New("a pull request already exists")
	c.platform.openPRs = []model.OpenPR{{ReviewablePR: model.ReviewablePR{Number: 7, Branch: c.s.PushBranch, URL: prURL}}}
	c.requireSubmitted(c.commit("second.txt"))
	if got := c.tasks.Task(c.s.Task.Ref).Metadata[model.MetaPRURL]; got != prURL {
		t.Errorf("pr-url = %q", got)
	}
}

func TestInteractiveResubmitAfterParkingTheTaskFailedCreatesThePR(t *testing.T) {
	c := handOffWithOrigin(t, false)
	c.commit("first.txt")
	c.platform.createErr = errors.New("HTTP 502")
	c.tasks.FailUpdate = func(string, tasks.Update) error { return errors.New("database is locked") }
	_ = c.submitAndFail()

	c.platform.createErr = nil
	c.requireSubmitted(c.commit("second.txt"))
}

func TestInteractiveResubmitAfterRejectedPush(t *testing.T) {
	c := handOffWithOrigin(t, true)
	human := c.pushAsSomeoneElse()
	c.commit("first.txt")
	c.requireRejected(human)
	c.commit("second.txt")
	c.requireRejected(human)
}

func TestInteractiveResubmitWhenTheRemoteCannotBeRead(t *testing.T) {
	c := handOffWithOrigin(t, false)
	c.commit("first.txt")
	c.git.afterPush = func(error) error { panic("killed") }
	_ = c.submitAndFail()

	second := c.commit("second.txt")
	gittest.Run(t, c.cwd, "remote", "set-url", "origin", c.origin+"-gone")
	_ = c.submitAndFail()
	gittest.Run(t, c.cwd, "remote", "set-url", "origin", c.origin)
	c.requireSubmitted(second)
}

func TestInteractiveFollowUpSubmitPutsTheTaskBackInReview(t *testing.T) {
	c := handOffWithOrigin(t, true)
	c.requireSubmitted(c.commit("first.txt"))
	if saved := c.reload(c.s); saved.Outcome.PRURL != prURL || saved.PushingSHA != "" {
		t.Errorf("session = %+v", saved)
	}
}
