package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/output"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
)

func (h *harness) runInteractive() error {
	h.t.Helper()
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		h.t.Fatal(err)
	}
	return Run(context.Background(), h.deps(), agent, Options{Interactive: true, LogPath: "/logs/run.log"})
}

func (h *harness) mustHandOff() session.Session {
	h.t.Helper()
	if err := h.runInteractive(); err != nil {
		h.t.Fatalf("run failed: %v\n%s", err, h.out.String())
	}
	sessions := session.List(h.state)
	if len(sessions) != 1 {
		h.t.Fatalf("sessions = %+v", sessions)
	}
	return sessions[0]
}

func (h *harness) submit(s session.Session, doc string) (session.Session, error) {
	h.t.Helper()
	out, err := output.ParseInteractive(doc)
	if err != nil {
		h.t.Fatal(err)
	}
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		h.t.Fatal(err)
	}
	return Submit(context.Background(), h.deps(), agent, s, out)
}

func (h *harness) finalize(s session.Session) {
	h.t.Helper()
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := Finalize(context.Background(), h.deps(), agent, s); err != nil {
		h.t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var worktreeTaskAgent = obj{"input": "task", "worktree": true, "autoPR": true}

func TestInteractiveHandOff(t *testing.T) {
	h := setup(t, project{agent: worktreeTaskAgent})
	seedTask(h, model.Task{})
	s := h.mustHandOff()

	if len(h.claude.Calls()) != 0 {
		t.Error("ran claude -p")
	}
	if !strings.HasPrefix(s.Branch, "vteam/fix-the-thing-") || s.PushBranch != s.Branch || s.RemoteSHA != "" {
		t.Errorf("branches = %q → %q (%q)", s.Branch, s.PushBranch, s.RemoteSHA)
	}
	if diff := cmp.Diff([]string{s.Branch + "<-main"}, h.git.branches); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{s.Branch}, h.workmux.added); diff != "" {
		t.Error(diff)
	}
	if s.Status != session.Open || s.Task.Ref != "VTM-ABCD" || s.LogPath != "/logs/run.log" || s.StartSHA == "" {
		t.Errorf("session = %+v", s)
	}

	if len(h.workmux.opened) != 1 {
		t.Fatalf("opened = %+v", h.workmux.opened)
	}
	opened := h.workmux.opened[0]
	if opened.Handle != s.Handle || opened.ParentSession != "vteam-test" {
		t.Errorf("opened = %+v", opened)
	}
	requireContains(t, readText(t, opened.PromptFile), "## Your Task", "It is broken.", "## Interactive Session",
		"vteam submit --project "+h.cwd+" --session "+s.RunID)
	requireNotContains(t, readText(t, opened.PromptFile), "Output ONLY valid JSON")
	requireContains(t, readText(t, opened.ConfigFile), `agent: "claude --append-system-prompt-file `+session.SystemPromptPath(h.state, s.RunID)+` --model sonnet"`)
	requireContains(t, readText(t, session.SystemPromptPath(h.state, s.RunID)), "You are a test agent.")

	claim := h.lastUpdate()
	if claim.Status != "active" || claim.Metadata["claimed-session"] != s.RunID || claim.Metadata["claimed-pid"] != "" {
		t.Errorf("claim = %+v", claim)
	}
	if len(h.tasks.Updates()) != 1 || len(h.git.removed) != 0 || len(h.workmux.removed) != 0 {
		t.Errorf("settled the hand-off: updates %+v removed %v %v", h.tasks.Updates(), h.git.removed, h.workmux.removed)
	}
	if _, err := os.Stat(filepath.Join(LocksDir(h.state), "test-agent.lock")); err == nil {
		t.Error("agent lock still held")
	}
	requireContains(t, h.out.String(), "session open in workmux window "+s.Handle, "tmux attach -t vteam-test")
}

func TestInteractiveHandOffInsideTmuxOpensInTheUsersSession(t *testing.T) {
	h := setup(t, project{agent: worktreeTaskAgent})
	seedTask(h, model.Task{})
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		t.Fatal(err)
	}
	d := h.deps()
	d.InTmux = true
	if err := Run(context.Background(), d, agent, Options{Interactive: true}); err != nil {
		t.Fatal(err)
	}
	if len(h.workmux.opened) != 1 || h.workmux.opened[0].ParentSession != "" {
		t.Errorf("opened = %+v", h.workmux.opened)
	}
	requireNotContains(t, h.out.String(), "tmux attach")

	s := session.List(h.state)[0]
	if !s.InUserSession {
		t.Fatalf("session = %+v", s)
	}
	h.finalize(s)
	if diff := cmp.Diff([]string{s.Handle}, h.workmux.removed); diff != "" {
		t.Error(diff)
	}
	if len(h.git.removed) != 0 || len(h.git.deleted) != 0 {
		t.Errorf("removed by git too: %v %v", h.git.removed, h.git.deleted)
	}
	requireContains(t, h.out.String(), "session window closed, worktree removed")
}

func TestInteractiveFinalizeFallsBackToGitWhenTheWindowWontClose(t *testing.T) {
	h := setup(t, project{agent: worktreeTaskAgent})
	seedTask(h, model.Task{})
	s := h.mustHandOff()
	s.InUserSession = true
	h.workmux.removeErr = errors.New("no such window")
	h.finalize(s)
	if diff := cmp.Diff([]string{s.WorktreePath}, h.git.removed); diff != "" {
		t.Error(diff)
	}
	requireContains(t, h.out.String(), "failed to close the session window: no such window", "worktree removed, close the session's window")
}

func TestInteractiveSubmit(t *testing.T) {
	t.Run("commits, pushes, opens the PR, and settles the task; finalize closes the session", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent, onFinish: true})
		seedTask(h, model.Task{})
		s := h.mustHandOff()
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")

		s, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "Fixed it together.",
			"commitMessage": obj{"subject": "vteam: fix the thing", "body": "Paired fix."}}))
		if err != nil {
			t.Fatalf("submit: %v\n%s", err, h.out.String())
		}
		if len(h.git.pushes) != 1 || h.git.pushes[0].Branch != s.PushBranch {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
		if len(h.platform.created) != 1 {
			t.Errorf("PRs = %+v", h.platform.created)
		}
		done := h.lastUpdate()
		if !inReview(done) || done.Metadata["pr-url"] == "" {
			t.Errorf("done = %+v", done)
		}
		if diff := cmp.Diff(tasks.SessionClaimKeys, done.RemoveMetadata); diff != "" {
			t.Error(diff)
		}
		if s.Status != session.Submitting || s.Outcome == nil || s.Outcome.PRURL == "" {
			t.Errorf("session = %+v", s)
		}
		if len(h.claude.Calls()) != 0 || len(h.workmux.removed) != 0 {
			t.Error("finalized during submit")
		}

		h.finalize(s)
		if len(h.claude.Calls()) != 1 || !strings.Contains(h.prompt(0).UserPrompt, "PR URL: ") {
			t.Errorf("on-finish calls = %+v", h.claude.Calls())
		}
		if len(h.workmux.removed) != 0 {
			t.Errorf("closed the window: %v", h.workmux.removed)
		}
		if diff := cmp.Diff([]string{s.WorktreePath}, h.git.removed); diff != "" {
			t.Error(diff)
		}
		if diff := cmp.Diff([]string{s.Branch}, h.git.deleted); diff != "" {
			t.Error(diff)
		}
		requireContains(t, h.out.String(), "worktree removed, close the session's window when you are done")
		saved, _ := session.Load(h.state, s.RunID)
		if saved.Status != session.Submitted {
			t.Errorf("status = %s", saved.Status)
		}
	})

	t.Run("publishes commits made in the session without a commit message", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.git.realSHA = true
		seedTask(h, model.Task{})
		s := h.mustHandOff()
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
		gitOutput(t, s.WorktreePath, "add", "-A")
		gitOutput(t, s.WorktreePath, "commit", "-q", "-m", "fix by hand")

		if _, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "User committed."})); err != nil {
			t.Fatalf("submit: %v\n%s", err, h.out.String())
		}
		if len(h.git.pushes) != 1 || !inReview(h.lastUpdate()) {
			t.Errorf("pushes %+v last %+v", h.git.pushes, h.lastUpdate())
		}
		requireContains(t, h.out.String(), "pushing the commits made in the session")
	})

	t.Run("keeps the session open and the task claimed when the push fails", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.git.realSHA = true
		seedTask(h, model.Task{})
		s := h.mustHandOff()
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
		h.git.pushErr = errors.New("stale info")

		_, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "s", "commitMessage": obj{"subject": "vteam: x", "body": ""}}))
		if err == nil {
			t.Fatal("submit succeeded")
		}
		if len(h.tasks.Updates()) != 1 {
			t.Errorf("task updated: %+v", h.tasks.Updates())
		}
		saved, _ := session.Load(h.state, s.RunID)
		if saved.Status != session.Open {
			t.Errorf("status = %s", saved.Status)
		}

		h.git.pushErr = nil
		if _, err := h.submit(saved, jsonText(obj{"status": "completed", "summary": "s"})); err != nil {
			t.Fatalf("resubmit: %v", err)
		}
		if len(h.git.pushes) != 1 || !inReview(h.lastUpdate()) {
			t.Errorf("resubmit did not publish the earlier commit: %+v", h.git.pushes)
		}
	})

	t.Run("a resubmit after a failed task update finds the PR the first submit opened", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.git.realSHA = true
		seedTask(h, model.Task{})
		s := h.mustHandOff()
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
		doc := jsonText(obj{"status": "completed", "summary": "s", "commitMessage": obj{"subject": "vteam: x", "body": ""}})
		h.tasks.FailUpdate = func(string, tasks.Update) error { return errors.New("aven is busy") }
		if _, err := h.submit(s, doc); err == nil {
			t.Fatal("submit succeeded")
		}

		h.tasks.FailUpdate = nil
		const url = "https://github.com/org/repo/pull/99"
		h.platform.createErr = errors.New("a pull request already exists")
		h.platform.openPRs = []model.OpenPR{{ReviewablePR: model.ReviewablePR{Number: 99, Branch: s.PushBranch, URL: url}}}
		s, err := h.submit(s, doc)
		if err != nil {
			t.Fatalf("resubmit: %v", err)
		}
		if last := h.lastUpdate(); !inReview(last) || last.Metadata["pr-url"] != url {
			t.Errorf("last = %+v", last)
		}
		if s.Outcome.PRURL != url {
			t.Errorf("outcome = %+v", s.Outcome)
		}
	})

	t.Run("returns the task to todo with a retry when nothing changed", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		seedTask(h, model.Task{})
		s := h.mustHandOff()
		if _, err := h.submit(s, jsonText(obj{"status": "blocked", "summary": "s", "blockerReason": "needs a decision"})); err != nil {
			t.Fatal(err)
		}
		last := h.lastUpdate()
		if last.Status != "todo" || last.Metadata["retry-count"] != "1" {
			t.Errorf("last = %+v", last)
		}
		requireContains(t, h.tasks.Notes()[0].Text, "test-agent: blocked", "Blocker: needs a decision")
	})
}

func TestInteractiveTaskFindings(t *testing.T) {
	h := setup(t, project{agent: obj{"output": "task"}})
	s := h.mustHandOff()
	if !s.Scratch || s.PushBranch != s.Branch {
		t.Errorf("session = %+v", s)
	}
	requireContains(t, readText(t, session.PromptPath(h.state, s.RunID)), `"type": "tasks"`)
	writeFile(t, filepath.Join(s.WorktreePath, "stray.ts"), "edit")

	finding := func(title string) obj {
		return obj{"title": title, "severity": "medium", "description": "d", "files": []string{"a.go"}}
	}
	s, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "Two findings.",
		"content": obj{"type": "tasks", "body": []obj{finding("First"), finding("Second")}}}))
	if err != nil {
		t.Fatal(err)
	}
	created := h.tasks.Created()
	if len(created) != 2 || created[0].Body.Title != "First" || created[1].Body.Title != "Second" {
		t.Errorf("created = %+v", created)
	}
	if len(s.Outcome.TasksCreated) != 2 || len(h.git.pushes) != 0 {
		t.Errorf("outcome %+v pushes %+v", s.Outcome, h.git.pushes)
	}
	requireContains(t, h.out.String(), "agent without a worktree, nothing committed")
}

func TestInteractiveFollowUpPushesToThePRBranch(t *testing.T) {
	h := setup(t, project{agent: worktreeTaskAgent})
	seedDoneTaskReopened(h)
	mockPR(h, "open", "mergeable")
	h.platform.threads = threads
	s := h.mustHandOff()

	if s.Branch != "vteam-session/"+s.RunID || s.PushBranch != prBranch || s.RemoteSHA != "remote-"+prBranch+"-sha" {
		t.Errorf("session = %+v", s)
	}
	requireContains(t, readText(t, session.PromptPath(h.state, s.RunID)), "## Existing Pull Request", `"threadReplies"`)

	writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
	if _, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "s", "commitMessage": obj{"subject": "vteam: x", "body": ""},
		"threadReplies": []obj{{"thread": "T1", "body": "Added the check."}}})); err != nil {
		t.Fatal(err)
	}
	if len(h.git.pushes) != 1 || h.git.pushes[0].Branch != prBranch || h.git.pushes[0].RemoteSHA != s.RemoteSHA {
		t.Errorf("pushes = %+v", h.git.pushes)
	}
	if len(h.platform.replies) != 1 || len(h.platform.created) != 0 {
		t.Errorf("replies %+v PRs %+v", h.platform.replies, h.platform.created)
	}
}

func TestInteractiveResubmitRepliesOncePerThread(t *testing.T) {
	reply := func(thread, body string) obj { return obj{"thread": thread, "body": body} }
	doc := func(replies ...obj) string {
		return jsonText(obj{"status": "completed", "summary": "s", "threadReplies": replies})
	}
	handOff := func(t *testing.T, resolve bool) (*harness, session.Session) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true, "resolveThreads": resolve}})
		h.git.realSHA = true
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		h.platform.threads = []model.ReviewThread{{ID: "PRRT_one"}, {ID: "PRRT_two"}}
		s := h.mustHandOff()
		gitOutput(t, s.WorktreePath, "commit", "-q", "--allow-empty", "-m", "fix")
		return h, s
	}
	submitAndFail := func(h *harness, s session.Session, doc string) {
		h.t.Helper()
		h.tasks.FailUpdate = func(string, tasks.Update) error { return errors.New("database is locked") }
		if _, err := h.submit(s, doc); err == nil {
			h.t.Fatal("submit succeeded")
		}
		h.tasks.FailUpdate = nil
	}
	resubmit := func(h *harness, s session.Session, doc string) {
		h.t.Helper()
		if _, err := h.submit(h.reload(s), doc); err != nil {
			h.t.Fatalf("resubmit: %v", err)
		}
	}
	requireReplies := func(h *harness, want ...string) {
		h.t.Helper()
		var got []string
		for _, r := range h.platform.replies {
			body, _, _ := strings.Cut(strings.TrimPrefix(r.Body, "🤖 **vteam test-agent:** "), "\n")
			got = append(got, r.ThreadID+" "+body)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			h.t.Error(diff)
		}
	}
	requireNote := func(h *harness, count string) {
		h.t.Helper()
		notes := h.tasks.Notes()
		requireContains(h.t, notes[len(notes)-1].Text, count)
	}

	t.Run("a reworded reply is not posted again, a new one is", func(t *testing.T) {
		h, s := handOff(t, true)
		submitAndFail(h, s, doc(reply("T1", "Added the check.")))
		resubmit(h, s, doc(reply("T1", "Now checks for null."), reply("T2", "Renamed.")))
		requireReplies(h, "PRRT_one Added the check.", "PRRT_two Renamed.")
		if diff := cmp.Diff([]string{"PRRT_one", "PRRT_two"}, h.platform.resolved); diff != "" {
			t.Error(diff)
		}
		requireNote(h, "Replied to 2 of 2 review threads.")
	})

	t.Run("a failed reply is tried again", func(t *testing.T) {
		h, s := handOff(t, false)
		h.platform.replyErrs = map[string]error{"PRRT_two": errors.New("HTTP 502")}
		submitAndFail(h, s, doc(reply("T1", "Added the check."), reply("T2", "Renamed.")))
		h.platform.replyErrs = nil
		resubmit(h, s, doc(reply("T1", "Added the check."), reply("T2", "Renamed it.")))
		requireReplies(h, "PRRT_one Added the check.", "PRRT_two Renamed it.")
		requireNote(h, "Replied to 2 of 2 review threads.")
	})

	t.Run("a failed resolve is tried again without a reply", func(t *testing.T) {
		h, s := handOff(t, true)
		h.platform.resolveErr = errors.New("HTTP 502")
		submitAndFail(h, s, doc(reply("T1", "Added the check.")))
		h.platform.resolveErr = nil
		resubmit(h, s, doc(reply("T1", "Now checks for null.")))
		requireReplies(h, "PRRT_one Added the check.")
		if diff := cmp.Diff([]string{"PRRT_one"}, h.platform.resolved); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("earlier replies the new output leaves out still count and get resolved", func(t *testing.T) {
		h, s := handOff(t, true)
		h.platform.resolveErr = errors.New("HTTP 502")
		submitAndFail(h, s, doc(reply("T1", "Added the check.")))
		h.platform.resolveErr = nil
		resubmit(h, s, resubmitDoc)
		requireReplies(h, "PRRT_one Added the check.")
		if diff := cmp.Diff([]string{"PRRT_one"}, h.platform.resolved); diff != "" {
			t.Error(diff)
		}
		requireNote(h, "Replied to 1 of 1 review threads.")
	})

	t.Run("after a crash during the task update", func(t *testing.T) {
		h, s := handOff(t, false)
		h.tasks.FailUpdate = func(string, tasks.Update) error { panic("killed") }
		func() {
			defer func() { _ = recover() }()
			_, _ = h.submit(s, doc(reply("T1", "Added the check.")))
		}()
		h.tasks.FailUpdate = nil
		resubmit(h, s, doc(reply("T1", "Added the check.")))
		requireReplies(h, "PRRT_one Added the check.")
	})
}

func TestInteractiveOpenFailureReleasesEverything(t *testing.T) {
	h := setup(t, project{agent: worktreeTaskAgent})
	seedTask(h, model.Task{})
	h.workmux.openErr = errors.New("no tmux")
	if err := h.runInteractive(); err == nil {
		t.Fatal("run succeeded")
	}
	if last := h.lastUpdate(); last.Status != "todo" {
		t.Errorf("last = %+v", last)
	}
	if diff := cmp.Diff(tasks.SessionClaimKeys, h.lastUpdate().RemoveMetadata); diff != "" {
		t.Error(diff)
	}
	if len(h.workmux.removed) != 1 || len(session.List(h.state)) != 0 {
		t.Errorf("removed %v sessions %+v", h.workmux.removed, session.List(h.state))
	}
}

func TestInteractiveMemoryFactsAreRecordedOnFinalize(t *testing.T) {
	h := setup(t, project{memory: true})
	s := h.mustHandOff()
	s, err := h.submit(s, jsonText(obj{"status": "completed", "summary": "Done.", "memoryFacts": []string{"uses just"}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(memory.FactsPath(h.state, "test-agent")); !os.IsNotExist(statErr) {
		t.Error("facts recorded before finalize")
	}
	saved, err := session.Load(h.state, s.RunID)
	if err != nil || !cmp.Equal(saved.MemoryFacts, []string{"uses just"}) {
		t.Fatalf("saved = %+v err %v", saved, err)
	}
	h.finalize(saved)
	if got := readText(t, memory.FactsPath(h.state, "test-agent")); got != "- uses just\n" {
		t.Errorf("facts = %q", got)
	}
}

func findingIn(title, file string) obj {
	return obj{"title": title, "severity": "medium", "description": "d", "files": []string{file}}
}

func findingsDoc(findings ...obj) string {
	return jsonText(obj{"status": "completed", "summary": "Findings.", "content": obj{"type": "tasks", "body": findings}})
}

func (h *harness) createdTitles() []string {
	var titles []string
	for _, c := range h.tasks.Created() {
		titles = append(titles, c.Body.Title+" "+c.Body.Files[0])
	}
	return titles
}

func (h *harness) reload(s session.Session) session.Session {
	h.t.Helper()
	saved, err := session.Load(h.state, s.RunID)
	if err != nil {
		h.t.Fatal(err)
	}
	return saved
}

func TestInteractiveResubmitSkipsTasksAlreadyCreated(t *testing.T) {
	failOnce := func(h *harness, title string, created bool) {
		failed := false
		h.tasks.CreateErr = func(got string) (bool, error) {
			if got != title || failed {
				return true, nil
			}
			failed = true
			return created, errors.New("database is locked")
		}
	}
	tests := []struct {
		name          string
		first, second []obj
		failOn        string
		want          []string
	}{
		{
			name:   "the same output",
			first:  []obj{findingIn("First", "a.go"), findingIn("Second", "b.go")},
			second: []obj{findingIn("First", "a.go"), findingIn("Second", "b.go")},
			failOn: "Second",
			want:   []string{"First a.go", "Second b.go"},
		},
		{
			name:   "reordered and edited output",
			first:  []obj{findingIn("First", "a.go"), findingIn("Second", "b.go")},
			second: []obj{findingIn("Second", "b.go"), findingIn("Third", "c.go"), findingIn("first ", "a.go:12")},
			failOn: "Second",
			want:   []string{"First a.go", "Second b.go", "Third c.go"},
		},
		{
			name:   "different findings with one title",
			first:  []obj{findingIn("Same", "a.go"), findingIn("Last", "z.go")},
			second: []obj{findingIn("Same", "b.go"), findingIn("Same", "a.go"), findingIn("Last", "z.go")},
			failOn: "Last",
			want:   []string{"Same a.go", "Same b.go", "Last z.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := setup(t, project{agent: obj{"output": "task"}})
			s := h.mustHandOff()
			failOnce(h, tt.failOn, false)
			if _, err := h.submit(s, findingsDoc(tt.first...)); err == nil {
				t.Fatal("submit succeeded")
			}
			s = h.reload(s)
			if s.Status != session.Open {
				t.Fatalf("status = %s", s.Status)
			}
			s, err := h.submit(s, findingsDoc(tt.second...))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, h.createdTitles()); diff != "" {
				t.Error(diff)
			}
			if len(s.Outcome.TasksCreated) != len(tt.want) {
				t.Errorf("outcome = %+v", s.Outcome)
			}
			requireContains(t, h.out.String(), "was created by an earlier submit")
		})
	}

	t.Run("a task whose creation failed halfway is moved to inbox, not created again", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		s := h.mustHandOff()
		failOnce(h, "First", true)
		if _, err := h.submit(s, findingsDoc(findingIn("First", "a.go"))); err == nil {
			t.Fatal("submit succeeded")
		}
		if _, err := h.submit(h.reload(s), findingsDoc(findingIn("First", "a.go"))); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"First a.go"}, h.createdTitles()); diff != "" {
			t.Error(diff)
		}
		if last := h.lastUpdate(); last.Status != model.StatusInbox {
			t.Errorf("last = %+v", last)
		}
	})

	t.Run("after a crash between two creates", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		s := h.mustHandOff()
		h.tasks.CreateErr = func(title string) (bool, error) {
			if title == "Second" {
				panic("killed")
			}
			return true, nil
		}
		func() {
			defer func() { _ = recover() }()
			_, _ = h.submit(s, findingsDoc(findingIn("First", "a.go"), findingIn("Second", "b.go")))
		}()
		h.tasks.CreateErr = nil
		if _, err := h.submit(h.reload(s), findingsDoc(findingIn("First", "a.go"), findingIn("Second", "b.go"))); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"First a.go", "Second b.go"}, h.createdTitles()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("after a failed push", func(t *testing.T) {
		h := setup(t, project{agent: obj{"worktree": true, "autoPR": true}})
		s := h.mustHandOff()
		writeFile(t, filepath.Join(s.WorktreePath, "thing.ts"), "fixed")
		h.git.realSHA = true
		s.StartSHA = gitOutput(t, s.WorktreePath, "rev-parse", "HEAD")
		h.git.pushErr = errors.New("stale info")
		doc := jsonText(obj{"status": "completed", "summary": "s", "commitMessage": obj{"subject": "vteam: x", "body": ""},
			"content": obj{"type": "tasks", "body": []obj{findingIn("First", "a.go")}}})
		if _, err := h.submit(s, doc); err == nil {
			t.Fatal("submit succeeded")
		}
		h.git.pushErr = nil
		if _, err := h.submit(h.reload(s), doc); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, c := range h.tasks.Created() {
			if c.Body.Title == "First" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("created %d times", count)
		}
	})
}

func TestInteractiveRetriedFinalizeRepeatsNoFinishedStep(t *testing.T) {
	prepare := func(t *testing.T) (*harness, *config.Agent, session.Session) {
		h := setup(t, project{agent: worktreeTaskAgent, onFinish: true, memory: true, memoryMaxLines: 1})
		seedTask(h, model.Task{})
		s, err := h.submit(h.mustHandOff(), jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "Scanned the parser.\nAnd the lexer."}))
		if err != nil {
			t.Fatal(err)
		}
		agent, err := config.ResolveAgent("test-agent", h.cwd)
		if err != nil {
			t.Fatal(err)
		}
		return h, agent, s
	}
	killed := func(claude.Options) claude.Result { panic("killed") }
	die := func(h *harness, agent *config.Agent, s session.Session) {
		defer func() {
			if recover() == nil {
				h.t.Error("finalize survived")
			}
		}()
		_ = Finalize(context.Background(), h.deps(), agent, s)
	}
	hookRuns := func(h *harness) int {
		n := 0
		for _, c := range h.claude.Calls() {
			if strings.Contains(c.SystemPrompt, "Post notification.") {
				n++
			}
		}
		return n
	}
	requireOneEntry := func(h *harness) {
		h.t.Helper()
		if n := strings.Count(memory.ReadLog(h.state, "test-agent"), "Scanned the parser."); n != 1 {
			h.t.Errorf("memory log has %d entries:\n%s", n, memory.ReadLog(h.state, "test-agent"))
		}
	}

	t.Run("killed during memory compaction", func(t *testing.T) {
		h, agent, s := prepare(t)
		h.claude.thenText("posted").then(killed)
		die(h, agent, s)
		s = h.reload(s)
		if s.Status != session.Submitting {
			t.Fatalf("status = %s", s.Status)
		}

		h.finalize(s)
		if n := hookRuns(h); n != 1 {
			t.Errorf("hook ran %d times", n)
		}
		requireOneEntry(h)
		if got := h.reload(s).Status; got != session.Submitted {
			t.Errorf("status = %s", got)
		}
	})

	t.Run("killed during the hook", func(t *testing.T) {
		h, agent, s := prepare(t)
		h.claude.then(killed)
		die(h, agent, s)

		h.claude.thenText("posted").thenText("no log")
		h.finalize(h.reload(s))
		if n := hookRuns(h); n != 2 {
			t.Errorf("hook ran %d times, want the unfinished one to run again", n)
		}
		requireOneEntry(h)
	})

	t.Run("stopped during the hook", func(t *testing.T) {
		h, agent, s := prepare(t)
		ctx, cancel := context.WithCancel(context.Background())
		h.claude.then(func(claude.Options) claude.Result { cancel(); return result("", 1) })
		if err := Finalize(ctx, h.deps(), agent, s); !errors.Is(err, log.ErrStopped) {
			t.Fatalf("err = %v", err)
		}
		s = h.reload(s)
		if s.Status != session.Submitting || s.HookDone || len(h.git.removed) != 0 {
			t.Errorf("session = %+v, removed %v", s, h.git.removed)
		}
	})

	t.Run("a failed hook is not retried", func(t *testing.T) {
		h, agent, s := prepare(t)
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) }).then(killed)
		die(h, agent, s)
		h.finalize(h.reload(s))
		if n := hookRuns(h); n != 1 {
			t.Errorf("hook ran %d times", n)
		}
	})
}
