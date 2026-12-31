package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
)

const askLabel = "vteam:changes-requested"

func followUpAgent(extra obj) obj {
	cfg := obj{"input": "task", "worktree": true, "autoPR": true, "reviewFilter": obj{}}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}

func manualPR(number int, mod func(*model.OpenPR)) model.OpenPR {
	pr := model.OpenPR{
		ReviewablePR: model.ReviewablePR{Number: number, Title: "Speed up the parser", Branch: "amy/parser", URL: "https://github.com/org/repo/pull/" + string(rune('0'+number))},
		Author:       "amy", Body: "Uses a table.", BaseBranch: "main", HeadSHA: "abc", Labels: []string{askLabel}, CreatedAt: "2026-10-01T00:00:00Z", Mergeable: "mergeable",
	}
	if mod != nil {
		mod(&pr)
	}
	return pr
}

func conflictingPR(number int) model.OpenPR {
	return manualPR(number, func(pr *model.OpenPR) { pr.Labels, pr.Mergeable = nil, "conflicting" })
}

func seedTaskInReview(h *harness, pr model.OpenPR) {
	h.tasks.Add(model.Task{
		Ref: "VTM-REVW", Title: "Slow parser", Status: "active", Severity: "low", Labels: []string{"vteam", tasks.ReviewLabel}, Description: "Parsing takes ages.",
		Metadata: map[string]string{"found-by": "improver", "branch": pr.Branch, "pr-url": pr.URL, "completed": "2026-10-01T00:00:00Z"}, CreatedAt: "2026-10-01T00:00:00Z",
	})
}

func (h *harness) claims() followup.Claims {
	return followup.Claims{State: h.state, IsAlive: func(pid int) bool { return pid == os.Getpid() }}
}

func (h *harness) requireNoClaims() {
	h.t.Helper()
	if claims := h.claims().List(); len(claims) != 0 {
		h.t.Errorf("claims left: %+v", claims)
	}
}

func (h *harness) requireLabels(want ...string) {
	h.t.Helper()
	if diff := cmp.Diff(want, h.platform.labels); diff != "" {
		h.t.Errorf("labels (-want +got):\n%s", diff)
	}
}

func TestFollowUpOnAPRWithoutATask(t *testing.T) {
	t.Run("goes before the tasks and pushes to the PR's branch", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil), memory: true})
		seedTask(h, model.Task{Severity: "critical"})
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		h.platform.threads = threads
		h.platform.diff = model.PRDiff{Patch: "diff --git a/parser.go b/parser.go\n"}
		h.platform.comments = []model.ReviewComment{
			{Author: "bob", Body: "Please also cover empty input."},
			{Author: "vteam-reviewer", Body: "🤖 **vteam reviewer** reviewed `abc1234`: 1 comment\n\n<!-- vteam-review agent=reviewer sha=abc1234 -->"},
		}
		agentEditing(h, obj{"memoryUpdate": "Sped it up.", "threadReplies": []obj{{"thread": "T1", "body": "Added."}}}, true)
		h.mustRun()

		user := h.prompt(0).UserPrompt
		requireContains(t, user, "Your task is this open pull request", "Uses a table.", "diff --git a/parser.go", "**alice:** Missing null check here.", "**bob:** Please also cover empty input.")
		requireNotContains(t, user, "## Your Task", "vteam-review agent", "task notes")
		if len(h.git.pushes) != 1 || h.git.pushes[0].Branch != "amy/parser" || h.git.pushes[0].RemoteSHA != "pr-head-sha" {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
		if len(h.platform.created)+len(h.tasks.Created())+len(h.tasks.Updates()) != 0 {
			t.Errorf("PRs %v tasks created %v updated %v", h.platform.created, h.tasks.Created(), h.tasks.Updates())
		}
		if len(h.platform.replies) != 1 {
			t.Errorf("replies = %+v", h.platform.replies)
		}
		h.requireLabels("#5 -" + askLabel)
		h.requireNoClaims()
		if pr := h.runState().FollowUp; pr == nil || pr.Number != 5 {
			t.Errorf("run state follow-up = %+v", pr)
		}
		if diff := cmp.Diff([]notification{{"vteam test-agent: PR updated", "#5 Speed up the parser"}}, h.notifier.Sent()); diff != "" {
			t.Error(diff)
		}
		log := readText(t, filepath.Join(h.state, "memory", "test-agent", "store.md"))
		requireContains(t, log, `follow-up on #5 "Speed up the parser"`)
	})

	for name, tt := range map[string]struct {
		agent obj
		pr    func(*model.OpenPR)
	}{
		"without a reviewFilter":             {obj{"reviewFilter": nil}, nil},
		"by an author the filter leaves out": {obj{"reviewFilter": obj{"authors": []string{"bob"}}}, nil},
		"that is a draft":                    {nil, func(pr *model.OpenPR) { pr.Draft = true }},
		"with a skipped label":               {obj{"reviewFilter": obj{"skipLabels": []string{"hands-off"}}}, func(pr *model.OpenPR) { pr.Labels = append(pr.Labels, "hands-off") }},
		"from a fork":                        {nil, func(pr *model.OpenPR) { pr.Fork = true }},
		"that only conflicts":                {nil, func(pr *model.OpenPR) { pr.Labels, pr.Mergeable = nil, "conflicting" }},
		"that nobody asked about":            {nil, func(pr *model.OpenPR) { pr.Labels = nil }},
	} {
		t.Run("leaves one alone "+name, func(t *testing.T) {
			cfg := followUpAgent(tt.agent)
			if cfg["reviewFilter"] == nil {
				delete(cfg, "reviewFilter")
			}
			h := setup(t, project{agent: cfg})
			h.platform.openPRs = []model.OpenPR{manualPR(5, tt.pr)}
			h.platform.threads = threads
			h.mustRun()
			if len(h.claude.Calls()) != 0 {
				t.Error("agent ran")
			}
			h.requireLabels()
			h.requireNoClaims()
			requireContains(t, h.out.String(), "nothing to do")
		})
	}

	t.Run("marks it stuck without running Claude when nothing says what to change, then works on a task", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedTask(h, model.Task{})
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		h.platform.comments = []model.ReviewComment{{Author: "vteam", Body: "🤖 **vteam coder:** I could not finish the follow-up on this pull request and will leave it alone for now.\n\nx"}}
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) })
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		h.requireLabels("#5 -"+askLabel, "#5 +vteam:stuck")
		if len(h.platform.posted) != 1 || !strings.Contains(h.platform.posted[0], "nothing says what to change") {
			t.Errorf("posted = %q", h.platform.posted)
		}
		if task := h.tasks.Task("VTM-ABCD"); task.Status != "todo" || task.Metadata["claimed-by"] != "" {
			t.Errorf("the task picked next was not released: %+v", task)
		}
		if state := h.runState(); state.FollowUp != nil || state.TaskRef != "VTM-ABCD" {
			t.Errorf("state = %+v", state)
		}
	})

	t.Run("works on it anyway when the run has a focus", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		agentEditing(h, nil, true)
		if err := h.run("test-agent", "rename the table"); err != nil {
			t.Fatal(err)
		}
		if len(h.git.pushes) != 1 {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
	})
}

func TestFollowUpOnAPRWithATaskInReview(t *testing.T) {
	filter := obj{"taskFilter": obj{"found-by": "improver"}}

	for name, pr := range map[string]model.OpenPR{"labelled": manualPR(5, nil), "conflicting": conflictingPR(5)} {
		t.Run(name+": the task stays in review and gets the run's note", func(t *testing.T) {
			cfg := followUpAgent(filter)
			delete(cfg, "reviewFilter")
			h := setup(t, project{agent: cfg})
			seedTaskInReview(h, pr)
			h.platform.openPRs = []model.OpenPR{pr}
			agentEditing(h, nil, true)
			h.mustRun()

			requireContains(t, h.prompt(0).UserPrompt, "Title: Slow parser", "This task already has an open pull request.")
			if len(h.git.pushes) != 1 {
				t.Errorf("pushes = %+v", h.git.pushes)
			}
			updates := h.tasks.Updates()
			if len(updates) != 1 || updates[0].Update.Status != "" || updates[0].Update.RemoveMetadata != nil || updates[0].Update.Metadata["completed"] == "" {
				t.Errorf("updates = %+v", updates)
			}
			if task := h.tasks.Task("VTM-REVW"); !tasks.InReview(task) || !slices.Contains(task.Labels, "vteam-test-agent") {
				t.Errorf("task = %+v", task)
			}
			requireContains(t, h.tasks.Notes()[0].Text, "test-agent: completed", "PR: "+pr.URL)
			if state := h.runState(); state.TaskRef != "VTM-REVW" || state.FollowUp == nil {
				t.Errorf("state = %+v", state)
			}
			h.requireNoClaims()
		})
	}

	t.Run("belongs to the agent its task is routed to, whatever the reviewFilter says", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(obj{"taskFilter": obj{"found-by": "security-analyst"}})})
		pr := manualPR(5, nil)
		seedTaskInReview(h, pr)
		h.platform.openPRs = []model.OpenPR{pr}
		h.mustRun()
		if len(h.claude.Calls()) != 0 {
			t.Error("agent ran")
		}
		h.requireLabels()
	})

	t.Run("labelled PRs go before conflicting ones, oldest first", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		conflicting := conflictingPR(1)
		conflicting.CreatedAt = "2026-01-01T00:00:00Z"
		seedTaskInReview(h, conflicting)
		newer := manualPR(3, func(pr *model.OpenPR) { pr.CreatedAt = "2026-10-03T00:00:00Z" })
		h.platform.openPRs = []model.OpenPR{conflicting, newer, manualPR(2, nil)}
		h.platform.threads = threads
		agentEditing(h, nil, true)
		h.mustRun()
		h.requireLabels("#2 -" + askLabel)
	})

	t.Run("a stuck PR is not picked for its conflicts, only when asked again", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		pr := conflictingPR(5)
		pr.Labels = []string{followup.StuckLabel}
		seedTaskInReview(h, pr)
		h.platform.openPRs = []model.OpenPR{pr}
		h.mustRun()
		if len(h.claude.Calls()) != 0 {
			t.Fatal("agent ran")
		}
		h.platform.openPRs[0].Labels = append(h.platform.openPRs[0].Labels, askLabel)
		agentEditing(h, nil, true)
		h.mustRun()
		h.requireLabels("#5 -"+askLabel, "#5 -vteam:stuck")
	})

	t.Run("moves a task reopened by hand back in review", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedDoneTaskReopened(h)
		h.tasks.Add(model.Task{Ref: "VTM-URGT", Title: "Urgent", Status: "todo", Severity: "critical", CreatedAt: "2026-10-01T00:00:00Z"})
		_ = h.tasks.Update(context.Background(), "VTM-FLUP", tasks.Update{Metadata: map[string]string{"retry-count": "2"}})
		h.platform.openPRs = []model.OpenPR{manualPR(7, func(pr *model.OpenPR) { pr.URL, pr.Branch = prURL, prBranch })}
		agentEditing(h, nil, true)
		h.mustRun()
		if task := h.tasks.Task("VTM-FLUP"); !tasks.InReview(task) || task.Metadata["retry-count"] != "" || !slices.Contains(task.Labels, "review") {
			t.Errorf("task = %+v", task)
		}
		if h.tasks.Task("VTM-URGT").Status != "todo" {
			t.Error("worked on the task too")
		}
	})
}

func TestFollowUpThatChangesNothingMarksThePRStuck(t *testing.T) {
	h := setup(t, project{agent: followUpAgent(nil)})
	pr := manualPR(5, nil)
	seedTaskInReview(h, pr)
	h.platform.openPRs = []model.OpenPR{pr}
	agentEditing(h, obj{"status": "blocked", "summary": "Tried.", "blockerReason": "The API key is missing."}, false)
	h.mustRun()

	h.requireLabels("#5 -"+askLabel, "#5 +vteam:stuck")
	h.requireNoClaims()
	want := []string{"🤖 **vteam test-agent:** I could not finish the follow-up on this pull request and will leave it alone for now.\n\n" +
		"Tried.\n\nBlocker: The API key is missing.\n\nAdd the `vteam:changes-requested` label to have me try again."}
	if diff := cmp.Diff(want, h.platform.posted); diff != "" {
		t.Error(diff)
	}
	if task := h.tasks.Task("VTM-REVW"); !tasks.InReview(task) || task.Metadata["retry-count"] != "" {
		t.Errorf("task = %+v", task)
	}
	requireContains(t, h.tasks.Notes()[0].Text, "test-agent: blocked", `Marked the PR "vteam:stuck".`)
	if diff := cmp.Diff([]notification{{"vteam test-agent: PR stuck", "#5 Speed up the parser"}}, h.notifier.Sent()); diff != "" {
		t.Error(diff)
	}
}

func TestUnfinishedFollowUpGivesThePRBack(t *testing.T) {
	setupLabelled := func(t *testing.T) *harness {
		h := setup(t, project{agent: followUpAgent(nil)})
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		h.platform.threads = threads
		return h
	}
	mustFail := func(t *testing.T, h *harness) {
		t.Helper()
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
	}
	putBack := []string{"#5 -" + askLabel, "#5 +" + askLabel}

	t.Run("when Claude fails, however often", func(t *testing.T) {
		h := setupLabelled(t)
		h.claude.fallback = func(claude.Options) claude.Result { return result("", 1) }
		for range 4 {
			mustFail(t, h)
		}
		h.requireLabels(slices.Repeat(putBack, 4)...)
		h.requireNoClaims()
	})

	t.Run("and gives up after maxRetries failures of its own", func(t *testing.T) {
		h := setupLabelled(t)
		h.git.pushErr = errors.New("rejected")
		for range 3 {
			agentEditing(h, nil, true)
			mustFail(t, h)
			_ = os.RemoveAll(filepath.Join(h.cwd, ".worktrees"))
		}
		h.requireLabels(append(slices.Repeat(putBack, 2), "#5 -"+askLabel, "#5 +vteam:stuck")...)
		requireContains(t, h.platform.posted[0], "3 run(s) in a row failed")
		requireNotContains(t, h.platform.posted[0], "rejected")
		h.requireNoClaims()
	})

	t.Run("and a pushed follow-up starts the count over", func(t *testing.T) {
		h := setupLabelled(t)
		h.git.pushErr = errors.New("rejected")
		agentEditing(h, nil, true)
		mustFail(t, h)
		if c, _ := h.claims().Load(5); c.Failures != 1 {
			t.Errorf("claim = %+v", c)
		}
		_ = os.RemoveAll(filepath.Join(h.cwd, ".worktrees"))
		h.git.pushErr = nil
		agentEditing(h, nil, true)
		h.mustRun()
		if len(h.git.pushes) != 1 {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
		h.requireNoClaims()
	})

	t.Run("when stopped, without counting it", func(t *testing.T) {
		h := setupLabelled(t)
		ctx, cancel := context.WithCancel(context.Background())
		h.claude.then(func(claude.Options) claude.Result { cancel(); return result("", 1) })
		agent, _ := config.ResolveAgent("test-agent", h.cwd)
		if err := Run(ctx, h.deps(), agent, Options{}); err == nil {
			t.Fatal("expected a stop")
		}
		h.requireLabels(putBack...)
		h.requireNoClaims()
	})

	t.Run("later, when the label cannot be put back now", func(t *testing.T) {
		h := setupLabelled(t)
		h.platform.labelErr = func(change string) error {
			if strings.HasPrefix(change, "+") {
				return errors.New("gh: offline")
			}
			return nil
		}
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) })
		mustFail(t, h)
		c, _ := h.claims().Load(5)
		if c.Label != askLabel || c.PID != 0 || c.RunID != "" {
			t.Errorf("claim = %+v", c)
		}
		requireContains(t, h.out.String(), "gh: offline; the merge ensurer tries again")
	})
}

func TestFollowUpPicking(t *testing.T) {
	t.Run("goes on with the tasks when the platform cannot be reached", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedTask(h, model.Task{})
		h.platform.openPRsErr = errors.New("gh: offline")
		agentEditing(h, nil, true)
		h.mustRun()
		requireContains(t, h.out.String(), "gh: offline", "picked task VTM-ABCD")
	})

	t.Run("skips a PR whose label cannot be removed", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedTask(h, model.Task{})
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		h.platform.labelErr = func(change string) error {
			if strings.HasPrefix(change, "-") {
				return errors.New("gh: forbidden")
			}
			return nil
		}
		agentEditing(h, nil, true)
		h.mustRun()
		requireContains(t, h.out.String(), "skipping PR #5", "gh: forbidden", "picked task VTM-ABCD")
		if task := h.tasks.Task("VTM-ABCD"); !tasks.InReview(task) {
			t.Errorf("task = %+v", task)
		}
	})

	t.Run("skips a PR another run follows up on, and its task", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedDoneTaskReopened(h)
		pr := manualPR(7, func(pr *model.OpenPR) { pr.URL = prURL })
		h.platform.openPRs = []model.OpenPR{pr}
		if _, ok, err := h.claims().Take(followup.Request{PR: pr}, "other", "run-1", os.Getpid()); !ok || err != nil {
			t.Fatal(ok, err)
		}
		h.mustRun()
		if len(h.claude.Calls())+len(h.tasks.Updates()) != 0 {
			t.Errorf("worked on a held PR, updates %+v", h.tasks.Updates())
		}
		h.requireLabels()
	})

	t.Run("skips a PR that was merged or lost its label meanwhile", func(t *testing.T) {
		for _, mod := range []func(*model.PullRequestInfo){
			func(pr *model.PullRequestInfo) { pr.State, pr.Labels = "merged", []string{askLabel} },
			func(pr *model.PullRequestInfo) { pr.Labels = nil },
		} {
			h := setup(t, project{agent: followUpAgent(nil)})
			h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
			mockPR(h, "open", "mergeable")
			mod(h.platform.pr)
			h.mustRun()
			if len(h.claude.Calls()) != 0 {
				t.Error("agent ran")
			}
			h.requireLabels()
			h.requireNoClaims()
		}
	})

	t.Run("--task takes the task, and its label off the PR", func(t *testing.T) {
		h := setup(t, project{agent: followUpAgent(nil)})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		h.platform.pr.Labels = []string{askLabel}
		h.platform.openPRs = []model.OpenPR{manualPR(5, nil)}
		agentEditing(h, nil, true)
		if err := h.runWith("test-agent", Options{Task: "VTM-FLUP"}); err != nil {
			t.Fatal(err)
		}
		h.requireLabels("#7 -" + askLabel)
		if !inReview(h.lastUpdate()) {
			t.Errorf("last = %+v", h.lastUpdate())
		}
	})
}

func TestInteractiveFollowUpOnAPickedPR(t *testing.T) {
	handOff := func(t *testing.T) (*harness, session.Session) {
		h := setup(t, project{agent: followUpAgent(nil)})
		pr := manualPR(5, nil)
		seedTaskInReview(h, pr)
		h.platform.openPRs = []model.OpenPR{pr}
		h.platform.threads = threads
		s := h.mustHandOff()
		if c, ok := h.claims().Load(5); !ok || c.PID != 0 || c.RunID != s.RunID || c.Label != askLabel || !h.claims().Held()[followup.Key(pr.URL)] {
			t.Fatalf("the session does not hold the claim: %+v", c)
		}
		if !tasks.InReview(h.tasks.Task("VTM-REVW")) {
			t.Errorf("task = %+v", h.tasks.Task("VTM-REVW"))
		}
		return h, s
	}

	t.Run("submit pushes and leaves the task in review", func(t *testing.T) {
		h, s := handOff(t)
		h.git.pushErr = errors.New("offline")
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
		doc := jsonText(obj{"status": "completed", "summary": "s", "commitMessage": obj{"subject": "vteam: x", "body": ""}})
		s, err := h.submit(s, doc)
		if err == nil {
			t.Fatal("expected the push to fail")
		}
		h.requireLabels("#5 -" + askLabel)
		h.git.pushErr, h.git.realSHA = nil, true
		if _, err := h.submit(s, doc); err != nil {
			t.Fatal(err)
		}
		if len(h.git.pushes) != 1 || !tasks.InReview(h.tasks.Task("VTM-REVW")) {
			t.Errorf("pushes %+v task %+v", h.git.pushes, h.tasks.Task("VTM-REVW"))
		}
		h.requireLabels("#5 -" + askLabel)
		h.requireNoClaims()
	})

	t.Run("submit without changes marks the PR stuck", func(t *testing.T) {
		h, s := handOff(t)
		if _, err := h.submit(s, jsonText(obj{"status": "blocked", "summary": "We decided to wait."})); err != nil {
			t.Fatal(err)
		}
		h.requireLabels("#5 -"+askLabel, "#5 +vteam:stuck")
		if !tasks.InReview(h.tasks.Task("VTM-REVW")) {
			t.Errorf("task = %+v", h.tasks.Task("VTM-REVW"))
		}
	})
}
