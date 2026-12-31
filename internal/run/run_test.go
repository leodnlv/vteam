package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/prompt"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	os.Setenv("NO_COLOR", "1")
	os.Exit(m.Run())
}

type obj = map[string]any

type project struct {
	onFinish, memory bool
	existingMemory   string
	memoryMaxLines   int
	agent            obj
}

type harness struct {
	t        *testing.T
	cwd      string
	state    string
	tasks    *taskstest.Fake
	claude   *fakeClaude
	git      *fakeWorktrees
	platform *fakePlatform
	workmux  *fakeWorkmux
	notifier *fakeNotifier
	identity Identity
	realGit  Worktrees
	// claudeCLI replaces the fake claude with the real runner.
	claudeCLI *claude.CLI
	out       syncBuffer
	logger    *log.Logger
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeAgent(t *testing.T, cwd, name string, cfg obj, prompt string) {
	data, _ := json.Marshal(cfg)
	dir := filepath.Join(cwd, "vteam", "agents", name)
	writeFile(t, filepath.Join(dir, "agent.json"), string(data))
	writeFile(t, filepath.Join(dir, "AGENT.md"), prompt)
}

func setup(t *testing.T, p project) *harness {
	t.Helper()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, "vteam", "vteam.config.json"),
		`{"baseBranch":"main","platform":"github","tasks":{"maxRetries":3,"project":"test"}}`)
	cfg := obj{"model": "sonnet"}
	for k, v := range p.agent {
		cfg[k] = v
	}
	if p.onFinish {
		cfg["onFinish"] = obj{"model": "haiku"}
		writeFile(t, filepath.Join(cwd, "vteam", "agents", "test-agent", "ON_FINISH.md"), "Post notification.")
	}
	if p.memory {
		cfg["memory"] = obj{"model": "haiku"}
		if p.memoryMaxLines > 0 {
			cfg["memory"] = obj{"model": "haiku", "maxLines": p.memoryMaxLines}
		}
		writeFile(t, filepath.Join(cwd, "vteam", "agents", "test-agent", "MEMORY.md"), "Keep a running list of scanned areas.")
	}
	writeAgent(t, cwd, "test-agent", cfg, "You are a test agent.")
	if p.existingMemory != "" {
		writeFile(t, memory.LogPath(filepath.Join(cwd, "state"), "test-agent"), p.existingMemory)
	}
	h := &harness{t: t, cwd: cwd, state: filepath.Join(cwd, "state"), tasks: taskstest.New(), claude: &fakeClaude{}, git: newFakeWorktrees(t, cwd)}
	h.platform = &fakePlatform{order: &h.git.order}
	h.workmux = &fakeWorkmux{git: h.git}
	h.notifier = &fakeNotifier{}
	h.logger = log.New(&h.out, &h.out)
	return h
}

func (h *harness) deps() Deps {
	cfg, err := config.Load(h.cwd)
	if err != nil {
		h.t.Fatal(err)
	}
	var worktrees Worktrees = h.git
	if h.realGit != nil {
		worktrees = h.realGit
	}
	var runner claude.Runner = h.claude
	if h.claudeCLI != nil {
		runner = h.claudeCLI
	}
	return Deps{Cwd: h.cwd, State: h.state, Config: cfg, Log: h.logger, Tasks: h.tasks, Claude: runner, Git: worktrees, Platform: platform.Fixed(h.platform),
		Workmux: h.workmux, Notifier: h.notifier, Identity: h.identity, Bin: "vteam", Now: time.Now, PID: 4242, Host: "test-host", LockTimeout: 10 * time.Second}
}

func (h *harness) run(agentName, focus string) error {
	h.t.Helper()
	return h.runWith(agentName, Options{Focus: focus})
}

func (h *harness) runWith(agentName string, opts Options) error {
	h.t.Helper()
	agent, err := config.ResolveAgent(agentName, h.cwd)
	if err != nil {
		h.t.Fatal(err)
	}
	return Run(context.Background(), h.deps(), agent, opts)
}

func (h *harness) mustRun() {
	h.t.Helper()
	if err := h.run("test-agent", ""); err != nil {
		h.t.Fatalf("run failed: %v\n%s", err, h.out.String())
	}
}

func jsonText(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func (h *harness) statuses() []model.TaskStatus {
	var out []model.TaskStatus
	for _, u := range h.tasks.Updates() {
		out = append(out, u.Update.Status)
	}
	return out
}

func inReview(u tasks.Update) bool {
	return u.Status == model.StatusActive && slices.Contains(u.AddLabels, tasks.ReviewLabel) && !slices.Contains(u.RemoveLabels, tasks.ReviewLabel)
}

func (h *harness) lastUpdate() tasks.Update {
	updates := h.tasks.Updates()
	if len(updates) == 0 {
		h.t.Fatal("no updates")
	}
	return updates[len(updates)-1].Update
}

func (h *harness) prompt(i int) claude.Options {
	h.t.Helper()
	calls := h.claude.Calls()
	if len(calls) <= i {
		h.t.Fatalf("only %d claude calls", len(calls))
	}
	return calls[i]
}

func requireContains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("missing %q in:\n%s", p, text)
		}
	}
}

func requireNotContains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(text, p) {
			t.Errorf("unexpected %q in:\n%s", p, text)
		}
	}
}

func TestAgentOutputToOnFinish(t *testing.T) {
	t.Run("passes generic content to ON_FINISH hook", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Review done.", "content": obj{"type": "generic", "body": "All looks good."}})).thenText("hook ok")
		h.mustRun()
		if n := len(h.claude.Calls()); n != 2 {
			t.Fatalf("%d calls", n)
		}
		hook := h.prompt(1)
		requireContains(t, hook.UserPrompt, "completed", "All looks good.")
		requireContains(t, hook.SystemPrompt, "Post notification.")
		if hook.Dir != h.cwd || hook.Model != "haiku" {
			t.Errorf("hook ran in %q with model %q", hook.Dir, hook.Model)
		}
	})

	t.Run("passes task content as JSON to ON_FINISH hook", func(t *testing.T) {
		h := setup(t, project{onFinish: true, agent: obj{"output": "task"}})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Found issue.", "content": obj{"type": "task", "body": obj{
			"title": "Null pointer in auth", "severity": "high", "description": "NPE when user.email is null", "files": []string{"src/auth.ts:45"}}}})).thenText("hook ok")
		h.mustRun()
		requireContains(t, h.prompt(1).UserPrompt, `"title": "Null pointer in auth"`, "high")
	})

	t.Run("runs ON_FINISH with error details when agent fails", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) }).thenText("hook ok")
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		requireContains(t, h.prompt(1).UserPrompt, "failed", "claude exited with code 1")
		requireContains(t, h.out.String(), "✗ test-agent failed after")
	})

	t.Run("includes the agent name and status in ON_FINISH", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "Result."}})).thenText("hook ok")
		h.mustRun()
		requireContains(t, h.prompt(1).UserPrompt, "- Agent: test-agent", "- Status: completed")
	})

	t.Run("does not fail the run when the hook fails", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
		h.mustRun()
		requireContains(t, h.out.String(), "on-finish hook failed")
	})
}

func TestAgentOutputToMemory(t *testing.T) {
	t.Run("appends memoryUpdate to store.md under a heading, without curation while under budget", func(t *testing.T) {
		h := setup(t, project{memory: true, existingMemory: "### earlier\nScanned foo/\n"})
		h.claude.thenText(jsonText(obj{"status": "partial", "summary": "Done.", "memoryUpdate": "  Scanned src/auth.ts.\n"}))
		h.mustRun()
		if n := len(h.claude.Calls()); n != 1 {
			t.Errorf("%d calls, want no curation", n)
		}
		log := memory.ReadLog(h.state, "test-agent")
		if !regexp.MustCompile(`^### earlier\nScanned foo/\n\n### \d{4}-\d\d-\d\d \d\d:\d\d · partial\nScanned src/auth\.ts\.$`).MatchString(log) {
			t.Errorf("log = %q", log)
		}
		requireContains(t, h.out.String(), "memory log updated (4/40 lines)")
	})

	t.Run("compacts the log with the curation agent once it passes its budget", func(t *testing.T) {
		h := setup(t, project{memory: true, memoryMaxLines: 3, existingMemory: "- one\n- two\n- three"})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "Now: scanned bar/"})).
			thenText(jsonText(obj{"log": "- one to three\n- bar/"}))
		h.mustRun()
		curation := h.claude.Calls()[1]
		requireContains(t, curation.SystemPrompt, "Keep a running list of scanned areas.")
		requireContains(t, curation.UserPrompt, "## Memory Log\n\n- one\n- two\n- three\n\n### ", "Now: scanned bar/", "budget of 3", "at most 2 non-blank lines")
		if curation.JSONSchema != prompt.MemoryCurationSchema {
			t.Errorf("schema = %q", curation.JSONSchema)
		}
		if got := memory.ReadLog(h.state, "test-agent"); got != "- one to three\n- bar/" {
			t.Errorf("log = %q", got)
		}
		if data, _ := os.ReadFile(memory.PrevLogPath(h.state, "test-agent")); !strings.HasPrefix(string(data), "- one\n- two\n- three\n\n### ") {
			t.Errorf("store.md.prev = %q", data)
		}
		requireContains(t, h.out.String(), "memory log compacted to 2 lines")
	})

	t.Run("reads the compacted log from structured output", func(t *testing.T) {
		h := setup(t, project{memory: true, memoryMaxLines: 1, existingMemory: "- old"})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "x"})).
			then(func(claude.Options) claude.Result {
				r := result("ignored", 0)
				r.StructuredOutput = jsonText(obj{"log": "- old, x"})
				return r
			})
		h.mustRun()
		if got := memory.ReadLog(h.state, "test-agent"); got != "- old, x" {
			t.Errorf("log = %q", got)
		}
	})

	t.Run("warns when the compacted log is still over budget", func(t *testing.T) {
		h := setup(t, project{memory: true, memoryMaxLines: 1, existingMemory: "- a\n- b"})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "x"})).
			thenText(jsonText(obj{"log": "- a\n- b, x"}))
		h.mustRun()
		requireContains(t, h.out.String(), "memory log compacted to 2 lines, still over its budget of 1")
	})

	for name, answer := range map[string]claude.Result{
		"fails":                     result("", 1),
		"answers without a log":     result("Here is the memory: - a", 0),
		"drops the earlier entries": result(jsonText(obj{"log": "x"}), 0),
	} {
		t.Run("keeps the appended log when the curation agent "+name, func(t *testing.T) {
			old := strings.Repeat("- earlier entry\n", 10)
			h := setup(t, project{memory: true, memoryMaxLines: 5, existingMemory: old})
			h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "x"})).
				then(func(claude.Options) claude.Result { return answer })
			h.mustRun()
			log := memory.ReadLog(h.state, "test-agent")
			if !strings.HasPrefix(log, strings.TrimSpace(old)) || !strings.HasSuffix(log, "\nx") {
				t.Errorf("log = %q", log)
			}
			if _, err := os.Stat(memory.PrevLogPath(h.state, "test-agent")); !os.IsNotExist(err) {
				t.Errorf("store.md.prev written: %v", err)
			}
			requireContains(t, h.out.String(), "memory compaction failed, the log is kept as is")
		})
	}

	t.Run("reports a memory log that cannot be written", func(t *testing.T) {
		h := setup(t, project{memory: true})
		writeFile(t, filepath.Join(h.state, "memory"), "a file where the directory should be")
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "x"}))
		h.mustRun()
		requireContains(t, h.out.String(), "failed to update the memory log")
		requireNotContains(t, h.out.String(), "memory log updated")
	})

	t.Run("skips curation when agent returns no memoryUpdate", func(t *testing.T) {
		h := setup(t, project{memory: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
		h.mustRun()
		if n := len(h.claude.Calls()); n != 1 {
			t.Errorf("%d calls", n)
		}
	})

	t.Run("skips curation when agent has no MEMORY.md even if memoryUpdate present", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "Something to remember."}))
		h.mustRun()
		if n := len(h.claude.Calls()); n != 1 {
			t.Errorf("%d calls", n)
		}
	})

	t.Run("injects existing memory into agent's user prompt", func(t *testing.T) {
		h := setup(t, project{memory: true, existingMemory: "Previous run: scanned auth/"})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "Previous run: scanned auth/", "Agent Memory")
	})

	t.Run("appends memoryFacts to facts.md without curation", func(t *testing.T) {
		h := setup(t, project{memory: true})
		writeFile(t, memory.FactsPath(h.state, "test-agent"), "- Tests run with just test\n")
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.",
			"memoryFacts": []string{"Tests run with just test", "cron.go rejects Feb 31\non purpose", " "}}))
		h.mustRun()
		if n := len(h.claude.Calls()); n != 1 {
			t.Errorf("%d calls, want no curation", n)
		}
		data, _ := os.ReadFile(memory.FactsPath(h.state, "test-agent"))
		if want := "- Tests run with just test\n- cron.go rejects Feb 31 on purpose\n"; string(data) != want {
			t.Errorf("facts = %q, want %q", data, want)
		}
		requireContains(t, h.out.String(), "1 memory fact(s) recorded")
	})

	t.Run("never shows facts to the curation agent", func(t *testing.T) {
		h := setup(t, project{memory: true, memoryMaxLines: 1, existingMemory: "log entry"})
		writeFile(t, memory.FactsPath(h.state, "test-agent"), "- durable\n")
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "memoryUpdate": "x", "memoryFacts": []string{"new fact"}})).
			thenText(jsonText(obj{"log": "log entry, x"}))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "### Durable Facts\n\n- durable", "### Recent Runs\n\nlog entry")
		requireNotContains(t, h.prompt(1).UserPrompt, "durable", "new fact")
		data, _ := os.ReadFile(memory.FactsPath(h.state, "test-agent"))
		if string(data) != "- durable\n- new fact\n" {
			t.Errorf("facts = %q", data)
		}
	})
}

func TestMemoryLogEntryHeading(t *testing.T) {
	t.Run("names the task, the PR, and the first line of the focus", func(t *testing.T) {
		h := setup(t, project{memory: true, agent: obj{"input": "task"}})
		h.tasks.Add(model.Task{Ref: "VTM-1", Title: "Fix login", Status: "todo", Severity: "high"})
		h.claude.thenText(jsonText(obj{"status": "blocked", "summary": "Stuck.", "memoryUpdate": "Needs a DB."}))
		if err := h.run("test-agent", "https://sentry.io/issues/456\nmore detail"); err != nil {
			t.Fatal(err)
		}
		log := memory.ReadLog(h.state, "test-agent")
		requireContains(t, log, ` · blocked · task "Fix login"`+"\nFocus: https://sentry.io/issues/456 …\nNeeds a DB.")
	})

	t.Run("says which pull request a review agent reviewed and who wrote it", func(t *testing.T) {
		h := &runner{outcome: &model.RunOutcome{Status: "completed", AgentStatus: "completed", CompletedAt: "bad time"},
			work:      codeReview{&model.CodeReviewContext{PR: model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 12, Title: "Add cache"}, Author: "amy"}}},
			memUpdate: "Flagged a race."}
		if got, want := h.logEntry(), "### bad time · completed · reviewed #12 \"Add cache\" by @amy\nFlagged a race."; got != want {
			t.Errorf("entry = %q, want %q", got, want)
		}
	})

	t.Run("counts created tasks and links an opened PR", func(t *testing.T) {
		h := &runner{outcome: &model.RunOutcome{Status: "failed", CompletedAt: "t", PRURL: "https://x/pull/3", TasksCreated: []string{"A", "B"}},
			work: taskless{}, memUpdate: "m"}
		if got, want := h.logEntry(), "### t · failed · PR https://x/pull/3 · 2 task(s) created\nm"; got != want {
			t.Errorf("entry = %q, want %q", got, want)
		}
	})
}

func TestAgentOutputToTaskCreation(t *testing.T) {
	t.Run("creates a task when agent returns task content", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Found issue.", "content": obj{"type": "task", "body": obj{
			"title": "Missing error handling", "severity": "medium", "description": "No try-catch around DB call", "files": []string{"src/db.ts:20"}}}}))
		h.mustRun()
		want := []taskstest.Created{{Ref: "VTM-1", Body: model.TaskContentBody{Title: "Missing error handling", Severity: "medium",
			Description: "No try-catch around DB call", Files: []string{"src/db.ts:20"}}, FoundBy: "test-agent", Labels: []string{"vteam-test-agent"}}}
		if diff := cmp.Diff(want, h.tasks.Created()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("reports status, summary, and no findings when a task agent finds nothing", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Scanned auth/.\nNothing worth reporting."}))
		h.mustRun()
		requireContains(t, h.out.String(), "✓ agent completed", "summary   Scanned auth/.", "Nothing worth reporting.", "no findings, no task created")
		if len(h.tasks.Created()) != 0 {
			t.Error("task created")
		}
	})

	t.Run("warns with the blocker when the agent is blocked", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText(jsonText(obj{"status": "blocked", "summary": "Could not build.", "blockerReason": "missing env"}))
		h.mustRun()
		requireContains(t, h.out.String(), "! agent blocked", "summary   Could not build.", "blocker   missing env")
		requireNotContains(t, h.out.String(), "no findings")
	})

	t.Run("does not create a task for generic content", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "All good."}}))
		h.mustRun()
		if len(h.tasks.Created()) != 0 {
			t.Error("task created")
		}
	})

	t.Run("uses the schema-validated answer when the final text is prose", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		h.claude.then(func(claude.Options) claude.Result {
			r := result("Well shoot, I sent it in through the findings tool.", 0)
			r.StructuredOutput = jsonText(obj{"status": "completed", "summary": "Found issue.", "content": obj{"type": "task", "body": obj{
				"title": "Stale lock race", "severity": "medium", "description": "Two waiters can both break it.", "files": []string{"src/lock.ts:86"}}}})
			return r
		})
		h.mustRun()
		if created := h.tasks.Created(); len(created) != 1 || created[0].Body.Title != "Stale lock race" {
			t.Errorf("created = %+v", created)
		}
		if schema := h.claude.Calls()[0].JSONSchema; !strings.Contains(schema, `"task"`) {
			t.Errorf("agent run should pass the task output schema, got %q", schema)
		}
	})

	t.Run("fails the run on invalid output", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText("I could not finish.")
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Errorf("err = %v", err)
		}
	})
}

func seedTask(h *harness, t model.Task) {
	base := model.Task{Ref: "VTM-ABCD", Title: "Fix the thing", Status: "todo", Severity: "high", Description: "It is broken.", CreatedAt: "2026-10-01T00:00:00Z"}
	if t.Ref != "" {
		base.Ref = t.Ref
	}
	if t.Severity != "" {
		base.Severity = t.Severity
	}
	base.RetryCount = t.RetryCount
	base.Metadata = t.Metadata
	base.Notes = t.Notes
	h.tasks.Add(base)
}

func TestTaskInputLifecycle(t *testing.T) {
	looked := jsonText(obj{"status": "completed", "summary": "Looked."})

	t.Run("marks the picked task active, then done when an agent without a PR completes", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.claude.thenText(looked)
		h.mustRun()
		if diff := cmp.Diff([]model.TaskStatus{"active", "done"}, h.statuses()); diff != "" {
			t.Error(diff)
		}
		done := h.lastUpdate()
		if done.Metadata["completed"] == "" || !slices.Equal(done.AddLabels, []string{"vteam-test-agent"}) || slices.Contains(done.AddLabels, tasks.ReviewLabel) {
			t.Errorf("done = %+v", done)
		}
		requireContains(t, h.prompt(0).UserPrompt, "It is broken.")
		requireContains(t, h.out.String(), "task VTM-ABCD done")
	})

	t.Run("marks the task done when a read-only agent completes", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true, "readOnly": true}})
		seedTask(h, model.Task{})
		h.claude.thenText(looked)
		h.mustRun()
		if diff := cmp.Diff([]model.TaskStatus{"active", "done"}, h.statuses()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("returns the task to todo with one more retry when an agent without a PR does not complete", func(t *testing.T) {
		for _, status := range []string{"partial", "blocked", "failed"} {
			h := setup(t, project{agent: obj{"input": "task"}})
			seedTask(h, model.Task{RetryCount: 1})
			h.claude.thenText(jsonText(obj{"status": status, "summary": "Stuck."}))
			h.mustRun()
			last := h.lastUpdate()
			if diff := cmp.Diff([]model.TaskStatus{"active", "todo"}, h.statuses()); diff != "" || last.Metadata["retry-count"] != "2" {
				t.Errorf("%s: statuses %v last %+v", status, h.statuses(), last)
			}
			if diff := cmp.Diff([]string{"claimed-by", "claimed-pid", "claimed-host"}, last.RemoveMetadata); diff != "" {
				t.Errorf("%s: %s", status, diff)
			}
		}
	})

	t.Run("removes the review label of a task it claims", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		h.tasks.Add(model.Task{Ref: "VTM-REVW", Title: "Back from review", Status: "todo", Severity: "high", Labels: []string{"vteam", "review"}})
		h.claude.thenText(looked)
		h.mustRun()
		if claim := h.tasks.Updates()[0].Update; claim.Status != "active" || !slices.Equal(claim.RemoveLabels, []string{"review"}) {
			t.Errorf("claim = %+v", claim)
		}
		if slices.Contains(h.tasks.Task("VTM-REVW").Labels, "review") {
			t.Error("review label kept")
		}
	})

	t.Run("claims the task with run metadata and clears the claim on release", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.claude.thenText(looked)
		h.mustRun()
		updates := h.tasks.Updates()
		claim, release := updates[0].Update.Metadata, updates[1].Update
		if !regexp.MustCompile(`^\d{8}-\d{6}-test-agent$`).MatchString(claim["claimed-by"]) || claim["claimed-pid"] != "4242" || claim["claimed-host"] != "test-host" {
			t.Errorf("claim = %v", claim)
		}
		if diff := cmp.Diff([]string{"claimed-by", "claimed-pid", "claimed-host"}, release.RemoveMetadata); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("releases the claim lock before the agent runs", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		claimLock := filepath.Join(LocksDir(h.state), "task-claim.lock")
		var held bool
		h.claude.then(func(claude.Options) claude.Result {
			_, err := os.Stat(claimLock)
			held = err == nil
			return result(looked, 0)
		})
		h.mustRun()
		if held {
			t.Error("claim lock held while the agent ran")
		}
	})

	t.Run("never hands the same task to two agents running at once", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		writeAgent(t, h.cwd, "other-agent", obj{"model": "sonnet", "input": "task"}, "Other.")
		seedTask(h, model.Task{})
		h.tasks.OnListReady = func() { time.Sleep(20 * time.Millisecond) }
		gate := make(chan struct{})
		h.claude.fallback = func(claude.Options) claude.Result {
			<-gate
			return result(looked, 0)
		}
		var wg sync.WaitGroup
		for _, name := range []string{"test-agent", "other-agent"} {
			wg.Go(func() { _ = h.run(name, "") })
		}
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(h.out.String(), "no eligible tasks") && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		close(gate)
		wg.Wait()
		active := 0
		for _, s := range h.statuses() {
			if s == "active" {
				active++
			}
		}
		if active != 1 || len(h.claude.Calls()) != 1 {
			t.Errorf("active claims %d, claude calls %d", active, len(h.claude.Calls()))
		}
	})

	t.Run("notes the agent's summary and blocker reason on the task", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.claude.thenText(jsonText(obj{"status": "blocked", "summary": "Looked.", "blockerReason": "No DB."}))
		h.mustRun()
		want := []taskstest.Note{{Ref: "VTM-ABCD", Text: "test-agent: blocked\n\nLooked.\n\nBlocker: No DB."}}
		if diff := cmp.Diff(want, h.tasks.Notes()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("still settles the task when the note cannot be written", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.tasks.FailNotes = true
		h.claude.thenText(looked)
		h.mustRun()
		if diff := cmp.Diff([]model.TaskStatus{"active", "done"}, h.statuses()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("returns the task to todo when the agent fails", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) })
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		if diff := cmp.Diff([]model.TaskStatus{"active", "todo"}, h.statuses()); diff != "" || len(h.tasks.Notes()) != 0 {
			t.Errorf("statuses %v notes %v", h.statuses(), h.tasks.Notes())
		}
	})

	t.Run("reports a failed release without failing the run", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{})
		h.tasks.FailUpdate = func(_ string, u tasks.Update) error {
			if u.Status == model.StatusTodo {
				return errors.New("db locked")
			}
			return nil
		}
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) })
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		requireContains(t, h.out.String(), "failed to return task VTM-ABCD to todo: db locked")
	})

	t.Run("picks the highest severity task and skips tasks over the retry limit", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{Ref: "VTM-LOW1", Severity: "low"})
		seedTask(h, model.Task{Ref: "VTM-CRIT", Severity: "critical", RetryCount: 3})
		seedTask(h, model.Task{Ref: "VTM-HIGH", Severity: "high"})
		h.claude.thenText(looked)
		h.mustRun()
		if first := h.tasks.Updates()[0]; first.Ref != "VTM-HIGH" || first.Update.Status != "active" {
			t.Errorf("first update = %+v", first)
		}
	})

	pickedRef := func(h *harness) string {
		h.claude.thenText(looked)
		h.mustRun()
		for _, u := range h.tasks.Updates() {
			if u.Update.Status == "active" {
				return u.Ref
			}
		}
		return ""
	}

	t.Run("picks only tasks matching its taskFilter, ORing list values", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "taskFilter": obj{"found-by": []string{"improver", "security-analyst"}}}})
		seedTask(h, model.Task{Ref: "VTM-OTHR", Severity: "critical", Metadata: map[string]string{"found-by": "human"}})
		seedTask(h, model.Task{Ref: "VTM-SECU", Severity: "low", Metadata: map[string]string{"found-by": "security-analyst"}})
		if ref := pickedRef(h); ref != "VTM-SECU" {
			t.Errorf("picked %q", ref)
		}
	})

	t.Run("matches a missing metadata key with null", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "taskFilter": obj{"actor": nil}}})
		seedTask(h, model.Task{Ref: "VTM-REVW", Severity: "critical", Metadata: map[string]string{"actor": "mr-reviewer"}})
		seedTask(h, model.Task{Ref: "VTM-FREE", Severity: "low"})
		if ref := pickedRef(h); ref != "VTM-FREE" {
			t.Errorf("picked %q", ref)
		}
	})

	t.Run("picks every task when it has no taskFilter", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{Ref: "VTM-REVW", Severity: "critical", Metadata: map[string]string{"actor": "mr-reviewer"}})
		if ref := pickedRef(h); ref != "VTM-REVW" {
			t.Errorf("picked %q", ref)
		}
	})

	t.Run("stays idle when no ready task matches its taskFilter", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "taskFilter": obj{"actor": "mr-reviewer"}}})
		seedTask(h, model.Task{Ref: "VTM-OTHR", Metadata: map[string]string{"found-by": "improver"}})
		h.mustRun()
		if len(h.claude.Calls()) != 0 || len(h.tasks.Updates()) != 0 {
			t.Error("agent ran")
		}
		requireContains(t, h.out.String(), "no eligible tasks, nothing to do")
	})

	t.Run("claims the task chosen with --task over priority and the retry limit", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		seedTask(h, model.Task{Ref: "VTM-CRIT", Severity: "critical"})
		seedTask(h, model.Task{Ref: "VTM-SPNT", Severity: "low", RetryCount: 3})
		h.claude.thenText(looked)
		if err := h.runWith("test-agent", Options{Task: "vtm-spnt"}); err != nil {
			t.Fatalf("run failed: %v\n%s", err, h.out.String())
		}
		if first := h.tasks.Updates()[0]; first.Ref != "VTM-SPNT" || first.Update.Status != "active" {
			t.Errorf("first update = %+v", first)
		}
		requireContains(t, h.out.String(), "picked task VTM-SPNT", "chosen with --task")
	})

	for name, tc := range map[string]struct {
		agent obj
		task  model.Task
		want  string
	}{
		"fails without claiming when the chosen task is not ready": {
			agent: obj{"input": "task"},
			task:  model.Task{Ref: "VTM-OTHR"},
			want:  "task VTM-GONE is not ready",
		},
		"fails without claiming when the chosen task is not routed to the agent": {
			agent: obj{"input": "task", "taskFilter": obj{"actor": "mr-reviewer"}},
			task:  model.Task{Ref: "VTM-GONE"},
			want:  "task VTM-GONE is not routed to test-agent",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := setup(t, project{agent: tc.agent})
			seedTask(h, tc.task)
			if err := h.runWith("test-agent", Options{Task: "VTM-GONE"}); !errors.Is(err, ErrFailed) {
				t.Fatalf("err = %v", err)
			}
			if len(h.claude.Calls()) != 0 || len(h.tasks.Updates()) != 0 {
				t.Error("agent ran or a task was updated")
			}
			requireContains(t, h.out.String(), tc.want)
		})
	}

	t.Run("does nothing when no task is ready", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task"}})
		h.mustRun()
		if len(h.claude.Calls()) != 0 || len(h.tasks.Updates()) != 0 {
			t.Error("agent ran")
		}
	})
}

func TestCombinedOnFinishAndMemory(t *testing.T) {
	t.Run("runs both ON_FINISH and memory curation when both configured", func(t *testing.T) {
		h := setup(t, project{onFinish: true, memory: true, memoryMaxLines: 1})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "Review report."}, "memoryUpdate": "Scanned module X."})).
			thenText("hook ok").thenText(jsonText(obj{"log": "Updated memory."}))
		h.mustRun()
		if len(h.claude.Calls()) != 3 {
			t.Fatalf("%d calls", len(h.claude.Calls()))
		}
		requireContains(t, h.prompt(1).UserPrompt, "Review report.")
		requireContains(t, h.prompt(2).UserPrompt, "Scanned module X.")
	})

	t.Run("runs ON_FINISH even when memory curation is skipped", func(t *testing.T) {
		h := setup(t, project{onFinish: true, memory: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "Report."}})).thenText("hook ok")
		h.mustRun()
		if len(h.claude.Calls()) != 2 {
			t.Errorf("%d calls", len(h.claude.Calls()))
		}
	})

	t.Run("makes no extra calls when neither ON_FINISH nor MEMORY configured", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done."}))
		h.mustRun()
		if len(h.claude.Calls()) != 1 {
			t.Errorf("%d calls", len(h.claude.Calls()))
		}
	})
}

func TestFocusFlow(t *testing.T) {
	t.Run("passes focus to ON_FINISH hook", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Investigated error.", "content": obj{"type": "generic", "body": "Root cause."}})).thenText("hook ok")
		if err := h.run("test-agent", "https://sentry.io/issues/123"); err != nil {
			t.Fatal(err)
		}
		requireContains(t, h.prompt(0).UserPrompt, "## Priority Focus")
		requireContains(t, h.prompt(1).UserPrompt, "Focus Context", "https://sentry.io/issues/123")
	})

	t.Run("omits the focus section when no focus provided", func(t *testing.T) {
		h := setup(t, project{onFinish: true})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "Report."}})).thenText("hook ok")
		h.mustRun()
		requireNotContains(t, h.prompt(1).UserPrompt, "Focus Context")
	})
}

const (
	prURL    = "https://github.com/org/repo/pull/7"
	prBranch = "vteam/fix-the-thing-20261001-000000-coder"
)

func seedDoneTaskReopened(h *harness) {
	h.tasks.Add(model.Task{
		Ref: "VTM-FLUP", Title: "Fix the thing", Status: "todo", Severity: "high",
		Metadata:    map[string]string{"branch": prBranch, "pr-url": prURL, "completed": "2026-10-01T00:00:00Z"},
		Description: "It is broken.",
		Notes:       []model.TaskNote{{Body: "Apply the null-check thread, skip the rename.", CreatedAt: "2026-10-02T00:00:00Z"}},
		CreatedAt:   "2026-10-01T00:00:00Z",
	})
}

func mockPR(h *harness, state model.PRState, mergeable model.PRMergeability) {
	h.platform.pr = &model.PullRequestInfo{
		ReviewablePR: model.ReviewablePR{Number: 7, Title: "vteam: coder: Fix the thing", Branch: prBranch, URL: prURL},
		State:        state, BaseBranch: "main", Labels: []string{}, Mergeable: mergeable, Review: "none",
	}
}

func agentEditing(h *harness, extra obj, edits bool) {
	h.claude.then(func(opts claude.Options) claude.Result {
		if edits {
			writeFile(h.t, filepath.Join(opts.Dir, "thing.ts"), "fixed")
		}
		out := obj{"status": "completed", "summary": "Added the null check.", "filesChanged": []string{"thing.ts"},
			"commitMessage": obj{"subject": "vteam: guard null email", "body": "Review follow-up."}}
		for k, v := range extra {
			out[k] = v
		}
		return result(jsonText(out), 0)
	})
}

var threads = []model.ReviewThread{{
	ID: "PRRT_null", Path: "src/thing.ts", Line: 12,
	Comments: []model.ReviewComment{{Author: "alice", Body: "Missing null check here."}},
}}

func TestFollowUpLeavesTheWorktreeOfAnEarlierOneAlone(t *testing.T) {
	h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
	origin := gittest.Init(t)
	gittest.Run(t, origin, "branch", prBranch)
	gittest.Run(t, h.cwd, "init", "-q", "-b", "main")
	gittest.Run(t, h.cwd, "config", "user.email", "test@example.com")
	gittest.Run(t, h.cwd, "config", "user.name", "test")
	gittest.Run(t, h.cwd, "remote", "add", "origin", origin)
	h.realGit = &pushHook{Git: git.New(log.Discard())}
	seedDoneTaskReopened(h)
	mockPR(h, "open", "mergeable")
	agent, err := config.ResolveAgent("test-agent", h.cwd)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	var earlier string
	h.claude.then(func(opts claude.Options) claude.Result {
		earlier = opts.Dir
		writeFile(t, filepath.Join(earlier, "wip.txt"), "unsaved")
		cancel(ErrStopKeepWorktree)
		return claude.Result{}
	})
	if err := Run(ctx, h.deps(), agent, Options{}); !errors.Is(err, log.ErrStopped) {
		t.Fatalf("err = %v", err)
	}

	agentEditing(h, nil, true)
	d := h.deps()
	later := d.Now().Add(time.Hour)
	d.Now = func() time.Time { return later }
	if err := Run(context.Background(), d, agent, Options{}); err != nil {
		t.Fatal(err)
	}
	if !gittest.Exists(filepath.Join(earlier, "wip.txt")) {
		t.Error("the unsaved work of the earlier follow-up is gone")
	}
	if left, _ := os.ReadDir(statedir.WorktreesDir(h.state)); len(left) != 1 {
		t.Errorf("worktrees directory = %v, want only the earlier follow-up's", left)
	}
}

func TestFollowUpOnExistingPR(t *testing.T) {
	worktreeTask := obj{"input": "task", "worktree": true, "autoPR": true}

	t.Run("checks out the PR branch, prompts with open threads, and pushes without opening a new PR", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		h.platform.threads = threads
		agentEditing(h, nil, true)
		h.mustRun()

		if diff := cmp.Diff([]string{prURL}, h.platform.prLookups); diff != "" {
			t.Error(diff)
		}
		ownDir := filepath.Join(statedir.WorktreesDir(h.state), "followup-"+h.runState().RunID)
		if diff := cmp.Diff([]string{h.cwd + "|" + prBranch + "|" + ownDir}, h.git.checked); diff != "" || len(h.git.created) != 0 {
			t.Errorf("checked %v created %v", h.git.checked, h.git.created)
		}
		requireContains(t, h.prompt(0).UserPrompt, "## Existing Pull Request", "**alice:** Missing null check here.", "Apply the null-check thread, skip the rename.")
		if len(h.git.pushes) != 1 || h.git.pushes[0].Branch != prBranch || h.git.pushes[0].RemoteSHA != "pr-head-sha" {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
		if len(h.platform.created) != 0 {
			t.Error("opened a new PR")
		}
		done := h.lastUpdate()
		if !inReview(done) || done.Metadata["branch"] != prBranch || done.Metadata["pr-url"] != prURL {
			t.Errorf("done = %+v", done)
		}
		requireContains(t, h.tasks.Notes()[0].Text, "PR: "+prURL)
		if msg := strings.TrimSpace(runGit(t, h.git.pushes[0].Path, "log", "-1", "--format=%B")); msg != "vteam: guard null email\n\nReview follow-up." {
			t.Errorf("commit message = %q", msg)
		}
		if len(h.git.removed) != 1 {
			t.Errorf("removed = %v", h.git.removed)
		}
	})

	for _, state := range []model.PRState{"merged", "closed"} {
		t.Run("moves the task to backlog without running when the PR is "+string(state), func(t *testing.T) {
			h := setup(t, project{agent: worktreeTask})
			seedDoneTaskReopened(h)
			mockPR(h, state, "mergeable")
			h.mustRun()
			if len(h.claude.Calls()) != 0 || len(h.git.checked) != 0 {
				t.Error("agent ran")
			}
			if diff := cmp.Diff([]model.TaskStatus{"active", "backlog"}, h.statuses()); diff != "" {
				t.Error(diff)
			}
			if diff := cmp.Diff(tasks.ClaimKeys, h.tasks.Updates()[1].Update.RemoveMetadata); diff != "" {
				t.Error(diff)
			}
			requireContains(t, h.tasks.Notes()[0].Text, "PR "+prURL+" is "+string(state))
		})
	}

	t.Run("starts a new branch and PR when the task has no pr-url", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		h.tasks.Add(model.Task{Ref: "VTM-NEW1", Title: "Fix the thing", Status: "todo", Severity: "high", Description: "It is broken.", CreatedAt: "2026-10-01T00:00:00Z"})
		agentEditing(h, nil, true)
		h.mustRun()
		if len(h.git.pushes) != 1 || h.git.pushes[0].RemoteSHA != "" {
			t.Errorf("pushes = %+v", h.git.pushes)
		}
		if len(h.platform.prLookups) != 0 || len(h.git.checked) != 0 || len(h.platform.created) != 1 {
			t.Errorf("lookups %v checked %v created %v", h.platform.prLookups, h.git.checked, h.platform.created)
		}
		if !strings.HasPrefix(h.git.created[0], "Fix the thing-") {
			t.Errorf("slug = %q", h.git.created[0])
		}
		requireNotContains(t, h.prompt(0).UserPrompt, "Existing Pull Request")
		req := h.platform.created[0]
		if req.Title != "vteam: test-agent: Fix the thing" || req.Body != "Review follow-up." || req.BaseBranch != "main" {
			t.Errorf("PR request = %+v", req)
		}
		done := h.lastUpdate()
		if diff := cmp.Diff([]string{"vteam-test-agent", "review"}, done.AddLabels); diff != "" || done.Status != "active" || done.Metadata["pr-url"] != "https://github.com/org/repo/pull/99" {
			t.Errorf("done = %+v", done)
		}
	})

	t.Run("counts a retry when a worktree agent changes nothing", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedTask(h, model.Task{RetryCount: 1})
		agentEditing(h, nil, false)
		h.mustRun()
		last := h.lastUpdate()
		if last.Status != "todo" || last.Metadata["retry-count"] != "2" {
			t.Errorf("last = %+v", last)
		}
		requireContains(t, h.out.String(), "test-agent produced no changes (completed)", "retries   2/3")
		if len(h.git.pushes) != 0 {
			t.Error("pushed")
		}
	})
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitOutput(t, dir, args...)
}

func TestMergeConflicts(t *testing.T) {
	setupConflicting := func(t *testing.T, conflicted []string) *harness {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "conflicting")
		h.git.conflict = conflicted
		return h
	}

	t.Run("does not merge the base branch when the PR is mergeable", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		agentEditing(h, nil, true)
		h.mustRun()
		if len(h.git.merges) != 0 {
			t.Error("merged")
		}
		requireNotContains(t, h.prompt(0).UserPrompt, "## Merge Conflicts")
	})

	t.Run("merges the base branch, lists conflicted files in the prompt, and pushes the resolution", func(t *testing.T) {
		h := setupConflicting(t, []string{"thing.ts"})
		agentEditing(h, nil, true)
		h.mustRun()
		if len(h.git.merges) != 1 || !strings.Contains(h.git.merges[0], prBranch) || !strings.HasSuffix(h.git.merges[0], "|main") {
			t.Errorf("merges = %v", h.git.merges)
		}
		requireContains(t, h.prompt(0).UserPrompt, "## Merge Conflicts", "- `thing.ts`")
		if len(h.git.pushes) != 1 || h.git.pushes[0].RemoteSHA != "pr-head-sha" || !inReview(h.lastUpdate()) {
			t.Errorf("pushes %+v last %+v", h.git.pushes, h.lastUpdate())
		}
	})

	t.Run("commits nothing and counts a retry when conflict markers are left", func(t *testing.T) {
		h := setupConflicting(t, []string{"thing.ts"})
		h.claude.then(func(opts claude.Options) claude.Result {
			writeFile(t, filepath.Join(opts.Dir, "thing.ts"), "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> origin/main\n")
			return result(jsonText(obj{"status": "completed", "summary": "Resolved conflicts.", "commitMessage": obj{"subject": "vteam: merge main", "body": ""}}), 0)
		})
		h.mustRun()
		if len(h.git.pushes) != 0 {
			t.Error("pushed")
		}
		last := h.lastUpdate()
		if last.Status != "todo" || !cmp.Equal(map[string]string{"retry-count": "1"}, last.Metadata) {
			t.Errorf("last = %+v", last)
		}
		requireContains(t, h.tasks.Notes()[0].Text, "Unresolved merge conflicts in: thing.ts.")
	})

	t.Run("pushes a clean merge of the base branch even when the agent changes nothing", func(t *testing.T) {
		h := setupConflicting(t, []string{})
		agentEditing(h, nil, false)
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "without conflicts")
		if len(h.git.pushes) != 1 || !inReview(h.lastUpdate()) {
			t.Errorf("pushes %+v last %+v", h.git.pushes, h.lastUpdate())
		}
		requireContains(t, h.out.String(), "no changes, pushing the merge of main")
	})
}

func TestThreadReplies(t *testing.T) {
	replies := obj{"threadReplies": []obj{{"thread": "T1", "body": "Added the null check."}, {"thread": "T9", "body": "No such thread."}}}
	setupFollowUp := func(t *testing.T, extra obj) *harness {
		cfg := obj{"input": "task", "worktree": true}
		for k, v := range extra {
			cfg[k] = v
		}
		h := setup(t, project{agent: cfg})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		h.platform.threads = threads
		return h
	}

	t.Run("asks for replies by thread label", func(t *testing.T) {
		h := setupFollowUp(t, nil)
		agentEditing(h, nil, true)
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "### T1 · `src/thing.ts:12`", `"threadReplies"`)
	})

	t.Run("posts annotated replies to known threads after pushing, and notes the count", func(t *testing.T) {
		h := setupFollowUp(t, nil)
		agentEditing(h, replies, true)
		h.mustRun()
		want := []replyCall{{Number: 7, ThreadID: "PRRT_null", Body: "🤖 **vteam test-agent:** Added the null check.\n\nFixed in abc1234."}}
		if diff := cmp.Diff(want, h.platform.replies); diff != "" {
			t.Error(diff)
		}
		if diff := cmp.Diff([]string{"push", "reply", "reply"}[:2], h.git.order[:2]); diff != "" {
			t.Errorf("order: %s", diff)
		}
		if len(h.platform.resolved) != 0 {
			t.Error("resolved without resolveThreads")
		}
		requireContains(t, h.tasks.Notes()[0].Text, "Replied to 1 of 2 review threads.")
		requireContains(t, h.out.String(), "skipping reply to unknown review thread T9")
	})

	t.Run("resolves replied threads when resolveThreads is on", func(t *testing.T) {
		h := setupFollowUp(t, obj{"resolveThreads": true})
		agentEditing(h, replies, true)
		h.mustRun()
		if diff := cmp.Diff([]string{"PRRT_null"}, h.platform.resolved); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("posts no replies when nothing was committed", func(t *testing.T) {
		h := setupFollowUp(t, obj{"resolveThreads": true})
		agentEditing(h, replies, false)
		h.mustRun()
		if len(h.git.pushes)+len(h.platform.replies)+len(h.platform.resolved) != 0 {
			t.Error("pushed or replied")
		}
	})

	t.Run("settles the task in review when a reply cannot be posted", func(t *testing.T) {
		h := setupFollowUp(t, obj{"resolveThreads": true})
		h.platform.replyErr = errors.New("gh: forbidden")
		agentEditing(h, replies, true)
		h.mustRun()
		if len(h.platform.resolved) != 0 || !inReview(h.lastUpdate()) {
			t.Errorf("resolved %v last %+v", h.platform.resolved, h.lastUpdate())
		}
		requireContains(t, h.tasks.Notes()[0].Text, "Replied to 0 of 2 review threads.")
	})
}

func TestPRCreationFailsForATask(t *testing.T) {
	const branch = "vteam/test-agent-run"
	runTask := func(t *testing.T, h *harness) {
		seedTask(h, model.Task{RetryCount: 1})
		agentEditing(h, nil, true)
		h.mustRun()
	}

	t.Run("moves the task to backlog with a note naming the pushed branch", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.platform.createErr = execx.Failure(execx.Cmd{Name: "gh", Args: []string{"pr", "create", "--body", "the whole body"}}, "HTTP 502")
		runTask(t, h)
		want := tasks.Update{Status: model.StatusBacklog, Metadata: map[string]string{"branch": branch}, RemoveMetadata: tasks.ClaimKeys}
		if diff := cmp.Diff(want, h.lastUpdate()); diff != "" {
			t.Error(diff)
		}
		if len(h.git.pushes) != 1 || len(h.tasks.Notes()) != 1 {
			t.Fatalf("pushes %+v notes %+v", h.git.pushes, h.tasks.Notes())
		}
		note := h.tasks.Notes()[0].Text
		requireContains(t, note, "test-agent: completed", "`"+branch+"`", "HTTP 502")
		requireNotContains(t, note, "the whole body")
		if tasks.HasPRParagraph(note) {
			t.Errorf("note claims a PR:\n%s", note)
		}
		if !tasks.HasPRFailedParagraph(note, branch) {
			t.Errorf("status cannot date the task's PR from the note:\n%s", note)
		}
		if sent := h.notifier.Sent(); len(sent) != 0 {
			t.Errorf("sent = %v", sent)
		}
		requireNotContains(t, h.out.String(), "task VTM-ABCD done")
		if !tasks.PRCreationFailed(h.tasks.Task("VTM-ABCD")) {
			t.Errorf("status will not list the task: %+v", h.tasks.Task("VTM-ABCD"))
		}
	})

	t.Run("drops completed left from an earlier run, so status lists the task", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.platform.createErr = errors.New("gh failed")
		h.tasks.Add(model.Task{Ref: "VTM-OLD1", Title: "Start over", Status: "todo", Severity: "high",
			Metadata: map[string]string{"completed": "2026-01-01T00:00:00Z", "branch": "vteam/old"}})
		agentEditing(h, nil, true)
		h.mustRun()
		if got := h.tasks.Task("VTM-OLD1"); !tasks.PRCreationFailed(got) || got.Metadata["branch"] != branch {
			t.Errorf("task = %+v", got)
		}
	})

	t.Run("a task parked for its closed PR is not one whose PR creation failed", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		seedDoneTaskReopened(h)
		mockPR(h, "closed", "mergeable")
		h.mustRun()
		for _, task := range h.tasks.Updates() {
			if got := h.tasks.Task(task.Ref); got.Status != model.StatusBacklog || tasks.PRCreationFailed(got) {
				t.Errorf("task = %+v", got)
			}
		}
	})

	t.Run("uses the branch's open PR when there is one", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.platform.createErr = errors.New("already exists")
		h.platform.openPRs = []model.OpenPR{
			{ReviewablePR: model.ReviewablePR{Number: 1, Branch: "other", URL: "https://github.com/org/repo/pull/1"}},
			{ReviewablePR: model.ReviewablePR{Number: 2, Branch: branch, URL: "https://github.com/org/repo/pull/2"}, Fork: true},
			{ReviewablePR: model.ReviewablePR{Number: 3, Branch: branch, URL: "https://github.com/org/repo/pull/3"}},
		}
		runTask(t, h)
		if last := h.lastUpdate(); !inReview(last) || last.Metadata["pr-url"] != "https://github.com/org/repo/pull/3" {
			t.Errorf("last = %+v", last)
		}
	})

	t.Run("moves the task to backlog when open PRs cannot be listed either", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTaskAgent})
		h.platform.createErr = errors.New("gh failed")
		h.platform.openPRsErr = errors.New("gh is down")
		runTask(t, h)
		if last := h.lastUpdate(); last.Status != model.StatusBacklog {
			t.Errorf("last = %+v", last)
		}
		requireContains(t, h.tasks.Notes()[0].Text, branch, "gh failed")
		requireContains(t, h.out.String(), "gh is down")
	})

	t.Run("still marks the task done when the agent opens no PRs", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		runTask(t, h)
		if last := h.lastUpdate(); last.Status != model.StatusDone || last.Metadata["branch"] != branch || len(h.platform.created) != 0 {
			t.Errorf("last = %+v created = %+v", last, h.platform.created)
		}
	})
}

func TestPRsOpenedWithoutATask(t *testing.T) {
	setupSelfDirected := func(t *testing.T) *harness {
		return setup(t, project{agent: obj{"worktree": true, "autoPR": true, "prCreateLabels": []string{"vteam"}}})
	}

	t.Run("records a task in review with the PR so the merge ensurer tracks it", func(t *testing.T) {
		h := setupSelfDirected(t)
		agentEditing(h, nil, true)
		h.mustRun()
		want := []taskstest.Created{{Ref: "VTM-1", Body: model.TaskContentBody{Title: "guard null email", Severity: "low", Description: "Review follow-up.", Files: []string{"thing.ts"}},
			FoundBy: "test-agent", Labels: []string{"vteam-test-agent"}}}
		if diff := cmp.Diff(want, h.tasks.Created()); diff != "" {
			t.Error(diff)
		}
		updates := h.tasks.Updates()
		wantUpdate := []taskstest.UpdateCall{{Ref: "VTM-1", Update: tasks.Update{Status: "active",
			Metadata:  map[string]string{"branch": "vteam/test-agent-run", "pr-url": "https://github.com/org/repo/pull/99"},
			AddLabels: []string{"vteam-test-agent", "review"}}}}
		if diff := cmp.Diff(wantUpdate, updates, cmpopts.IgnoreMapEntries(func(k, _ string) bool { return k == "completed" })); diff != "" {
			t.Error(diff)
		}
		if updates[0].Update.Metadata["completed"] == "" {
			t.Error("completed missing")
		}
		if n := h.tasks.Notes()[0]; n.Ref != "VTM-1" || !strings.Contains(n.Text, "PR: https://github.com/org/repo/pull/99") {
			t.Errorf("note = %+v", n)
		}
		req := h.platform.created[0]
		if req.Title != "vteam: test-agent: guard null email" || !cmp.Equal([]string{"vteam"}, req.Labels) {
			t.Errorf("PR request = %+v", req)
		}
	})

	t.Run("records no task when PR creation fails", func(t *testing.T) {
		h := setupSelfDirected(t)
		h.platform.createErr = errors.New("gh failed")
		agentEditing(h, nil, true)
		h.mustRun()
		if len(h.tasks.Created()) != 0 {
			t.Error("task recorded")
		}
		requireContains(t, h.out.String(), "PR creation failed: gh failed", "the branch was pushed, create the PR manually")
	})

	t.Run("keeps the recorded task in review when its note fails", func(t *testing.T) {
		h := setupSelfDirected(t)
		h.tasks.FailNotes = true
		agentEditing(h, nil, true)
		h.mustRun()
		if !inReview(h.lastUpdate()) {
			t.Errorf("last = %+v", h.lastUpdate())
		}
	})

	t.Run("warns and keeps the run when recording the task fails", func(t *testing.T) {
		h := setupSelfDirected(t)
		h.tasks.FailCreate = true
		agentEditing(h, nil, true)
		h.mustRun()
		requireContains(t, h.out.String(), "failed to record a task for https://github.com/org/repo/pull/99")
	})
}

func TestRunWritesState(t *testing.T) {
	h := setup(t, project{agent: obj{"output": "task"}})
	h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Found.", "content": obj{"type": "task", "body": obj{
		"title": "T", "severity": "low", "description": "D", "files": []string{"a"}}}}))
	h.mustRun()
	entries, _ := os.ReadDir(filepath.Join(h.state, "runs"))
	if len(entries) != 1 {
		t.Fatalf("run states = %v", entries)
	}
	data, _ := os.ReadFile(filepath.Join(h.state, "runs", entries[0].Name()))
	var state model.RunState
	_ = json.Unmarshal(data, &state)
	if state.Status != model.RunCompleted || !cmp.Equal([]string{"VTM-1"}, state.TasksCreated) || state.ClaudeOutput == nil || state.CompletedAt == "" {
		t.Errorf("state = %+v", state)
	}
}

func TestRunMarksItsWorktreeInUseBeforeCreatingIt(t *testing.T) {
	liveWorktrees := func(h *harness) []string { return runstate.LiveWorktreePaths(runstate.FindLive(h.state)) }

	t.Run("a new task branch", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		seedTask(h, model.Task{})
		var created string
		var inUse []string
		h.git.onAdd = func(path string) error {
			created, inUse = path, liveWorktrees(h)
			return nil
		}
		agentEditing(h, nil, true)
		h.mustRun()
		if diff := cmp.Diff([]string{created}, inUse); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("after waiting for a run that started later and was killed", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		seedTask(h, model.Task{})
		now := time.Now()
		if err := runstate.Write(h.state, model.RunState{RunID: RunID("test-agent", now.Add(-time.Minute)), Agent: "test-agent",
			Status: model.RunClaudeRunning, StartedAt: model.ISOTime(now.Add(-time.Minute)), WorktreePath: "/wt/killed"}); err != nil {
			t.Fatal(err)
		}
		var created string
		var inUse []string
		h.git.onAdd = func(path string) error {
			created, inUse = path, liveWorktrees(h)
			return nil
		}
		agentEditing(h, nil, true)
		d := h.deps()
		d.Now = func() time.Time { return now.Add(-2 * time.Minute) }
		agent, err := config.ResolveAgent("test-agent", h.cwd)
		if err != nil {
			t.Fatal(err)
		}
		if err := Run(context.Background(), d, agent, Options{}); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{created}, inUse); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("a PR follow-up, also while its base is merged", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "conflicting")
		var created string
		var duringAdd, duringMerge []string
		h.git.onAdd = func(path string) error {
			created, duringAdd = path, liveWorktrees(h)
			return nil
		}
		h.git.onMerge = func() { duringMerge = liveWorktrees(h) }
		agentEditing(h, nil, true)
		h.mustRun()
		if diff := cmp.Diff([]string{created}, duringAdd); diff != "" {
			t.Error(diff)
		}
		if diff := cmp.Diff([]string{created}, duringMerge); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("a review", func(t *testing.T) {
		h := setupReview(t, nil)
		var created string
		var inUse []string
		h.git.onAdd = func(path string) error {
			created, inUse = path, liveWorktrees(h)
			return nil
		}
		h.claude.thenText(reviewOutput("completed"))
		h.mustRun()
		if diff := cmp.Diff([]string{created}, inUse); diff != "" {
			t.Error(diff)
		}
	})
}

// removeHook runs a hook while the worktree is being removed.
type removeHook struct {
	Worktrees
	onRemove func()
}

func (r removeHook) RemoveWorktree(ctx context.Context, repoRoot, path string) {
	r.onRemove()
	r.Worktrees.RemoveWorktree(ctx, repoRoot, path)
}

func TestRunKeepsItsWorktreeInUseUntilItIsRemoved(t *testing.T) {
	h := setup(t, project{agent: obj{"input": "task", "worktree": true}, onFinish: true, memory: true, memoryMaxLines: 1})
	seedTask(h, model.Task{})
	inUse := map[string][]string{}
	check := func(phase string) {
		later, err := config.ResolveAgent("test-agent", h.cwd)
		if err != nil {
			t.Fatal(err)
		}
		later.OnFinish, later.Memory = nil, nil
		d := h.deps()
		now := d.Now().Add(2 * time.Second)
		d.Now, d.LockTimeout = func() time.Time { return now }, 10*time.Millisecond
		if err := Run(context.Background(), d, later, Options{}); !errors.Is(err, ErrFailed) {
			t.Errorf("later run during %s: %v, want a lock timeout", phase, err)
		}
		inUse[phase] = runstate.LiveWorktreePaths(runstate.FindLive(h.state))
	}
	agentEditing(h, obj{"memoryUpdate": "Fixed it.\nAll of it."}, true)
	for _, phase := range []string{"hook", "curation"} {
		h.claude.then(func(claude.Options) claude.Result {
			check(phase)
			return result(jsonText(obj{"log": "Fixed it."}), 0)
		})
	}
	h.realGit = removeHook{h.git, func() { check("cleanup") }}
	h.mustRun()

	path := []string{h.runState().WorktreePath}
	if diff := cmp.Diff(map[string][]string{"hook": path, "curation": path, "cleanup": path}, inUse); diff != "" {
		t.Error(diff)
	}
	if h.runState().WorktreeKept {
		t.Error("the state says the worktree was kept")
	}
}

func TestRunRecordsAWorktreeKeptByALateStop(t *testing.T) {
	for name, status := range map[string]model.RunStatus{"completed": model.RunCompleted, "failed": model.RunFailed} {
		t.Run(name, func(t *testing.T) {
			h := setup(t, project{agent: obj{"input": "task", "worktree": true}, onFinish: true})
			seedTask(h, model.Task{})
			ctx, cancel := context.WithCancelCause(context.Background())
			t.Cleanup(func() { cancel(nil) })
			if status == model.RunFailed {
				h.git.pushErr = errors.New("remote rejected")
			}
			agentEditing(h, nil, true)
			h.claude.then(func(claude.Options) claude.Result {
				cancel(ErrStopKeepWorktree)
				return claude.Result{}
			})
			agent, _ := config.ResolveAgent("test-agent", h.cwd)
			_ = Run(ctx, h.deps(), agent, Options{})
			if state := h.runState(); state.Status != status || !state.WorktreeKept || len(h.git.removed) != 0 {
				t.Errorf("state = %+v, removed = %v", state, h.git.removed)
			}
		})
	}
}

func TestRunDeletesItsLocalBranch(t *testing.T) {
	branches := func(t *testing.T, h *harness) string {
		return gittest.Run(t, h.cwd, "for-each-ref", "--format=%(refname:short)", "refs/heads/vteam")
	}
	nothingToCommit := obj{"status": "completed", "summary": "Nothing to fix.", "commitMessage": nil}
	commitsItself := func(t *testing.T, opts claude.Options) { gittest.Commit(t, opts.Dir, "own.txt", "own\n") }
	for name, tc := range map[string]struct {
		output  obj
		work    func(*testing.T, claude.Options)
		stop    error
		reject  bool
		kept    bool
		message string
	}{
		"pushed": {work: func(t *testing.T, opts claude.Options) {
			writeFile(t, filepath.Join(opts.Dir, "fix.txt"), "fix")
		}, message: "local branch deleted"},
		"nothing committed":             {output: nothingToCommit, message: "local branch deleted"},
		"stopped":                       {stop: context.Canceled, message: "local branch deleted"},
		"stopped, keeping the worktree": {stop: ErrStopKeepWorktree, kept: true, message: "worktree kept"},
		"push rejected": {work: func(t *testing.T, opts claude.Options) {
			writeFile(t, filepath.Join(opts.Dir, "fix.txt"), "fix")
		}, reject: true, kept: true, message: "local branch kept, it has commits that were not pushed"},
		"committed by the agent and not pushed": {output: nothingToCommit, work: commitsItself, kept: true,
			message: "local branch kept, it has commits that were not pushed"},
		"stopped after the agent committed": {stop: context.Canceled, work: commitsItself, kept: true,
			message: "local branch kept, it has commits that were not pushed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
			realRepo(t, h)
			seedTask(h, model.Task{})
			h.realGit = &pushHook{Git: git.New(log.Discard())}
			ctx, cancel := context.WithCancelCause(context.Background())
			t.Cleanup(func() { cancel(nil) })
			h.claude.then(func(opts claude.Options) claude.Result {
				if tc.work != nil {
					tc.work(t, opts)
				}
				if tc.reject {
					gittest.Run(t, h.cwd, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
				}
				if tc.stop != nil {
					cancel(tc.stop)
					return claude.Result{}
				}
				out := obj{"status": "completed", "summary": "Fixed.", "commitMessage": obj{"subject": "fix", "body": "it"}}
				for k, v := range tc.output {
					if v == nil {
						delete(out, k)
					} else {
						out[k] = v
					}
				}
				return result(jsonText(out), 0)
			})
			agent, err := config.ResolveAgent("test-agent", h.cwd)
			if err != nil {
				t.Fatal(err)
			}
			err = Run(ctx, h.deps(), agent, Options{})
			if (err != nil) != (tc.stop != nil || tc.reject) {
				t.Fatalf("err = %v\n%s", err, h.out.String())
			}
			if left := branches(t, h); (left != "") != tc.kept {
				t.Errorf("local branches = %q", left)
			}
			requireContains(t, h.out.String(), tc.message)
		})
	}
}

func TestFollowUpLeavesALocalBranchOfThePRAlone(t *testing.T) {
	h := setup(t, project{agent: obj{"input": "task", "worktree": true}})
	_, origin := realRepo(t, h)
	gittest.Run(t, origin, "branch", prBranch)
	gittest.Run(t, h.cwd, "fetch", "-q", "origin")
	gittest.Run(t, h.cwd, "branch", "--no-track", prBranch, "origin/"+prBranch)
	h.realGit = &pushHook{Git: git.New(log.Discard())}
	seedDoneTaskReopened(h)
	mockPR(h, "open", "mergeable")
	agentEditing(h, nil, true)
	h.mustRun()
	gittest.Run(t, h.cwd, "rev-parse", "--verify", "refs/heads/"+prBranch)
}

// realRepo makes the harness's project a repository with an origin.
func realRepo(t *testing.T, h *harness) (cwd, origin string) {
	t.Helper()
	origin = gittest.Init(t)
	gittest.Run(t, h.cwd, "init", "-q", "-b", "main")
	gittest.Run(t, h.cwd, "config", "user.email", "test@example.com")
	gittest.Run(t, h.cwd, "config", "user.name", "test")
	gittest.Run(t, h.cwd, "remote", "add", "origin", origin)
	return h.cwd, origin
}

func (h *harness) runState() model.RunState {
	h.t.Helper()
	states := runstate.ListSince(h.state, time.Time{})
	if len(states) != 1 {
		h.t.Fatalf("run states = %+v, want one", states)
	}
	return states[0]
}

func TestFailedAndStoppedRunsKeepTheirContext(t *testing.T) {
	worktreeTask := obj{"input": "task", "worktree": true}
	requireContext := func(t *testing.T, h *harness, status model.RunStatus, ref string) {
		t.Helper()
		state := h.runState()
		if state.Status != status || state.Error == "" || state.CompletedAt == "" || state.RunID == "" || state.Agent != "test-agent" || state.StartedAt == "" {
			t.Errorf("state = %+v", state)
		}
		if state.TaskRef != ref || !strings.Contains(state.WorktreePath, ".worktrees") || state.BranchName == "" {
			t.Errorf("taskRef = %q, worktreePath = %q, branchName = %q", state.TaskRef, state.WorktreePath, state.BranchName)
		}
	}

	t.Run("failed while Claude runs", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedTask(h, model.Task{})
		h.claude.then(func(claude.Options) claude.Result { return result("", 1) })
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		requireContext(t, h, model.RunFailed, "VTM-ABCD")
	})

	t.Run("failed while merging the base branch", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "conflicting")
		h.git.mergeErr = errors.New("fetch failed")
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		requireContext(t, h, model.RunFailed, "VTM-FLUP")
	})

	t.Run("failed looking up the claimed task's PR", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedDoneTaskReopened(h)
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		state := h.runState()
		if state.Status != model.RunFailed || state.TaskRef != "VTM-FLUP" || state.WorktreePath != "" {
			t.Errorf("state = %+v", state)
		}
	})

	t.Run("stopped while Claude runs", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedTask(h, model.Task{})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.claude.then(func(claude.Options) claude.Result {
			cancel()
			return claude.Result{}
		})
		agent, _ := config.ResolveAgent("test-agent", h.cwd)
		if err := Run(ctx, h.deps(), agent, Options{}); !errors.Is(err, log.ErrStopped) {
			t.Fatalf("err = %v", err)
		}
		requireContext(t, h, model.RunStopped, "VTM-ABCD")
	})

	for name, tc := range map[string]struct {
		stop   bool
		status model.RunStatus
		err    error
	}{
		"failed while creating the worktree":  {false, model.RunFailed, ErrFailed},
		"stopped while creating the worktree": {true, model.RunStopped, log.ErrStopped},
	} {
		t.Run(name+", which is gone by then", func(t *testing.T) {
			h := setup(t, project{agent: worktreeTask})
			seedTask(h, model.Task{})
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			h.git.onAdd = func(string) error {
				if tc.stop {
					cancel()
				}
				return errors.New("worktree add failed")
			}
			agent, _ := config.ResolveAgent("test-agent", h.cwd)
			if err := Run(ctx, h.deps(), agent, Options{}); !errors.Is(err, tc.err) {
				t.Fatalf("err = %v", err)
			}
			state := h.runState()
			if state.Status != tc.status || state.TaskRef != "VTM-ABCD" || state.CompletedAt == "" || state.WorktreePath != "" || state.BranchName != "" {
				t.Errorf("state = %+v", state)
			}
		})
	}
}

func holdAgentLock(t *testing.T, h *harness) {
	t.Helper()
	writeFile(t, filepath.Join(LocksDir(h.state), "test-agent.lock", "info.json"), jsonText(obj{"pid": os.Getpid(), "timestamp": time.Now().UnixMilli(), "agent": "x"}))
}

func TestRunFailsWhenTheAgentLockIsHeld(t *testing.T) {
	h := setup(t, project{onFinish: true})
	h.claude.thenText("hook ok")
	holdAgentLock(t, h)
	d := h.deps()
	d.LockTimeout = 100 * time.Millisecond
	agent, _ := config.ResolveAgent("test-agent", h.cwd)
	if err := Run(context.Background(), d, agent, Options{}); !errors.Is(err, ErrFailed) {
		t.Errorf("err = %v", err)
	}
	requireContains(t, h.out.String(), "✗ test-agent failed after", "timeout acquiring lock")
	requireContains(t, h.prompt(0).UserPrompt, "failed", "timeout acquiring lock")
	if states := runstate.ListSince(h.state, time.Time{}); len(states) != 0 {
		t.Errorf("run states = %+v, want none", states)
	}
}

func TestStopWhileWaitingForTheAgentLockWritesNoState(t *testing.T) {
	h := setup(t, project{})
	holdAgentLock(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	agent, _ := config.ResolveAgent("test-agent", h.cwd)
	if err := Run(ctx, h.deps(), agent, Options{}); !errors.Is(err, log.ErrStopped) {
		t.Errorf("err = %v", err)
	}
	requireContains(t, h.out.String(), "! test-agent stopped after")
	if states := runstate.ListSince(h.state, time.Time{}); len(states) != 0 {
		t.Errorf("run states = %+v, want none", states)
	}
}

func TestStop(t *testing.T) {
	worktreeTask := obj{"input": "task", "worktree": true, "autoPR": true}

	stopDuringClaude := func(h *harness, cause error) error {
		ctx, cancel := context.WithCancelCause(context.Background())
		t.Cleanup(func() { cancel(nil) })
		h.claude.then(func(claude.Options) claude.Result {
			cancel(cause)
			return claude.Result{}
		})
		agent, _ := config.ResolveAgent("test-agent", h.cwd)
		return Run(ctx, h.deps(), agent, Options{})
	}

	t.Run("returns the task to todo, notes the stop, removes the worktree, and skips the hooks", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask, onFinish: true})
		seedTask(h, model.Task{})
		err := stopDuringClaude(h, context.Canceled)
		if !errors.Is(err, log.ErrStopped) {
			t.Fatalf("err = %v", err)
		}
		if diff := cmp.Diff([]model.TaskStatus{"active", "todo"}, h.statuses()); diff != "" {
			t.Error(diff)
		}
		if notes := h.tasks.Notes(); len(notes) != 1 || notes[0].Text != "test-agent: stopped\n\nThe run was stopped before it finished." {
			t.Errorf("notes = %+v", notes)
		}
		if len(h.git.removed) != 1 {
			t.Errorf("removed = %v", h.git.removed)
		}
		if len(h.claude.Calls()) != 1 {
			t.Errorf("claude calls = %d, want only the agent", len(h.claude.Calls()))
		}
		requireContains(t, h.out.String(), "worktree removed", "! test-agent stopped after")
		requireNotContains(t, h.out.String(), "failed")
	})

	t.Run("keeps the worktree when stopped with ErrStopKeepWorktree", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask})
		seedTask(h, model.Task{})
		if err := stopDuringClaude(h, ErrStopKeepWorktree); !errors.Is(err, log.ErrStopped) {
			t.Fatalf("err = %v", err)
		}
		if len(h.git.removed) != 0 {
			t.Errorf("removed = %v", h.git.removed)
		}
		requireContains(t, h.out.String(), "worktree kept, `vteam clean` removes it", ".worktrees")
		if diff := cmp.Diff([]model.TaskStatus{"active", "todo"}, h.statuses()); diff != "" {
			t.Error(diff)
		}
	})

	setupFollowUp := func(t *testing.T) *harness {
		h := setup(t, project{agent: worktreeTask})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		return h
	}
	setupReviewRun := func(t *testing.T) *harness { return setupReview(t, nil) }
	for kind, setupRun := range map[string]func(*testing.T) *harness{"review": setupReviewRun, "followup": setupFollowUp} {
		for name, cause := range map[string]error{"stopped": context.Canceled, "stopped with ErrStopKeepWorktree": ErrStopKeepWorktree, "failing": nil} {
			t.Run("leaves no "+kind+" directory when "+name+" while the worktree is created", func(t *testing.T) {
				h := setupRun(t)
				ctx, cancel := context.WithCancelCause(context.Background())
				t.Cleanup(func() { cancel(nil) })
				want := log.ErrStopped
				if cause == nil {
					want = ErrFailed
				}
				h.git.onAdd = func(path string) error {
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if cause == nil {
						return errors.New("disk full")
					}
					cancel(cause)
					return ctx.Err()
				}
				agent, _ := config.ResolveAgent("test-agent", h.cwd)
				if err := Run(ctx, h.deps(), agent, Options{}); !errors.Is(err, want) {
					t.Fatalf("err = %v", err)
				}
				if left, err := os.ReadDir(statedir.WorktreesDir(h.state)); err != nil || len(left) != 0 {
					t.Errorf("left behind %v (%v)", left, err)
				}
			})
		}
	}

	t.Run("writes a stopped run state", func(t *testing.T) {
		h := setup(t, project{})
		_ = stopDuringClaude(h, context.Canceled)
		entries, _ := os.ReadDir(filepath.Join(h.state, "runs"))
		if len(entries) != 1 {
			t.Fatalf("run states = %v", entries)
		}
		data, _ := os.ReadFile(filepath.Join(h.state, "runs", entries[0].Name()))
		var state model.RunState
		_ = json.Unmarshal(data, &state)
		if state.Status != model.RunStopped {
			t.Errorf("state = %+v", state)
		}
	})

	t.Run("finishes publishing when the stop arrives after Claude answered", func(t *testing.T) {
		h := setup(t, project{agent: worktreeTask, onFinish: true})
		seedTask(h, model.Task{})
		agentEditing(h, nil, true)
		ctx, cancel := context.WithCancelCause(context.Background())
		t.Cleanup(func() { cancel(nil) })
		h.git.onPush = func() { cancel(context.Canceled) }
		agent, _ := config.ResolveAgent("test-agent", h.cwd)
		if err := Run(ctx, h.deps(), agent, Options{}); err != nil {
			t.Fatalf("err = %v\n%s", err, h.out.String())
		}
		if len(h.git.pushes) != 1 || len(h.platform.created) != 1 {
			t.Errorf("pushes = %v, PRs = %v", h.git.pushes, h.platform.created)
		}
		if !inReview(h.lastUpdate()) {
			t.Errorf("last update = %+v", h.lastUpdate())
		}
		if len(h.claude.Calls()) != 1 {
			t.Errorf("claude calls = %d, the on-finish hook should be skipped", len(h.claude.Calls()))
		}
		if len(h.git.removed) != 1 {
			t.Errorf("removed = %v", h.git.removed)
		}
	})
}

func TestNotifications(t *testing.T) {
	finding := func(title string) obj {
		return obj{"title": title, "severity": "medium", "description": "d", "files": []string{"a.go"}}
	}

	t.Run("announces a task created from a finding", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Found.", "content": obj{"type": "task", "body": finding("Missing error handling")}}))
		h.mustRun()
		want := []notification{{"vteam test-agent: new task", "VTM-1 Missing error handling"}}
		if diff := cmp.Diff(want, h.notifier.Sent()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("stays quiet when the agent found nothing", func(t *testing.T) {
		h := setup(t, project{})
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Done.", "content": obj{"type": "generic", "body": "All good."}}))
		h.mustRun()
		if sent := h.notifier.Sent(); len(sent) != 0 {
			t.Errorf("sent = %v", sent)
		}
	})

	t.Run("announces a PR opened for a task", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true, "autoPR": true}})
		h.tasks.Add(model.Task{Ref: "VTM-NEW1", Title: "Fix the thing", Status: "todo", Severity: "high", Description: "It is broken.", CreatedAt: "2026-10-01T00:00:00Z"})
		agentEditing(h, nil, true)
		h.mustRun()
		want := []notification{{"vteam test-agent: PR created", "VTM-NEW1 Fix the thing"}}
		if diff := cmp.Diff(want, h.notifier.Sent()); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("announces a PR opened without a task", func(t *testing.T) {
		h := setup(t, project{agent: obj{"worktree": true, "autoPR": true}})
		agentEditing(h, nil, true)
		h.mustRun()
		sent := h.notifier.Sent()
		if diff := cmp.Diff([]notification{{"vteam test-agent: PR created", "VTM-1 guard null email"}}, sent); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("announces an existing PR updated for its review", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true, "autoPR": true}})
		seedDoneTaskReopened(h)
		mockPR(h, "open", "mergeable")
		agentEditing(h, nil, true)
		h.mustRun()
		sent := h.notifier.Sent()
		if len(sent) != 1 || sent[0].Title != "vteam test-agent: PR updated" || !strings.HasPrefix(sent[0].Message, "VTM-") {
			t.Errorf("sent = %v", sent)
		}
	})

	t.Run("stays quiet when nothing was pushed", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "worktree": true, "autoPR": true}})
		h.tasks.Add(model.Task{Ref: "VTM-NEW1", Title: "Fix the thing", Status: "todo", Severity: "high", Description: "It is broken.", CreatedAt: "2026-10-01T00:00:00Z"})
		agentEditing(h, nil, false)
		h.mustRun()
		if sent := h.notifier.Sent(); len(sent) != 0 {
			t.Errorf("sent = %v", sent)
		}
	})

	t.Run("a failing notifier only warns", func(t *testing.T) {
		h := setup(t, project{agent: obj{"output": "task"}})
		h.notifier.err = errors.New("no display")
		h.claude.thenText(jsonText(obj{"status": "completed", "summary": "Found.", "content": obj{"type": "task", "body": finding("Stale lock")}}))
		h.mustRun()
		requireContains(t, h.out.String(), "failed to send notification: no display")
	})
}

type fakeIdentity struct {
	login string
	err   error
}

func (f fakeIdentity) Login(context.Context) (string, error) { return f.login, f.err }

func TestIdentity(t *testing.T) {
	t.Run("logs who the agent acts as", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "identity": "bot"}})
		h.identity = fakeIdentity{login: "vteam-bot[bot]"}
		h.mustRun()
		requireContains(t, h.out.String(), "acting as vteam-bot[bot]")
	})

	t.Run("fails before claiming a task when the identity does not work", func(t *testing.T) {
		h := setup(t, project{agent: obj{"input": "task", "identity": "bot"}})
		h.identity = fakeIdentity{err: errors.New("GitHub App 1 is not installed on acme/app")}
		seedTask(h, model.Task{})
		if err := h.run("test-agent", ""); err == nil {
			t.Fatal("run succeeded")
		}
		requireContains(t, h.out.String(), `identity "bot": GitHub App 1 is not installed on acme/app`)
		if len(h.tasks.Updates()) != 0 || len(h.claude.Calls()) != 0 {
			t.Errorf("work started: %d task updates, %d claude calls", len(h.tasks.Updates()), len(h.claude.Calls()))
		}
	})
}

func TestNewDepsIdentity(t *testing.T) {
	cwd := t.TempDir()
	cfg := &config.Config{Platform: model.GitHub, Identities: map[string]config.Identity{
		"bot":    {GitHub: &config.GitHubApp{AppID: 1, PrivateKey: "missing.pem"}},
		"lab":    {GitLab: &config.GitLabToken{TokenFile: "missing.token"}},
		"lab-ok": {GitLab: &config.GitLabToken{TokenFile: "bot.token"}},
	}}
	if err := os.WriteFile(filepath.Join(cwd, "bot.token"), []byte("glpat-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := log.New(io.Discard, io.Discard)
	for name, c := range map[string]struct {
		identity string
		platform model.Platform
		err      string
	}{
		"no identity":     {},
		"unknown name":    {identity: "robot", err: `agent a: identity "robot" is not in vteam.config.json's identities`},
		"gitlab platform": {identity: "bot", platform: model.GitLab, err: `identity "bot" is a GitHub App, but the platform is gitlab`},
		"missing key":     {identity: "bot", err: `agent a: identity "bot": read the GitHub App private key`},
		"github platform": {identity: "lab", err: `identity "lab" is a GitLab token, but the platform is github`},
		"missing token":   {identity: "lab", platform: model.GitLab, err: `agent a: identity "lab": read the GitLab token`},
		"gitlab token":    {identity: "lab-ok", platform: model.GitLab},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := *cfg
			if c.platform != "" {
				cfg.Platform = c.platform
			}
			deps, err := NewDeps(cwd, t.TempDir(), &cfg, logger, &config.Agent{Name: "a", Identity: c.identity})
			if c.err == "" {
				if err != nil || (deps.Identity != nil) != (c.identity != "") {
					t.Fatalf("err = %v, identity = %v", err, deps.Identity)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("err = %v, want %q", err, c.err)
			}
		})
	}
}

func TestFailureKeepsClaudesMessage(t *testing.T) {
	h := setup(t, project{})
	h.claude.then(func(claude.Options) claude.Result {
		return claude.Result{ExitCode: 1, ErrorText: "Not logged in · Please run /login"}
	})
	if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v", err)
	}
	last := runstate.Failing(h.state, []string{"test-agent"}, 1)["test-agent"]
	if want := "claude exited with code 1: Not logged in · Please run /login"; last.Error != want {
		t.Errorf("error = %q, want %q", last.Error, want)
	}
}

func TestIdleRunWritesStateOnlyAfterAFailure(t *testing.T) {
	h := setup(t, project{agent: obj{"input": "task"}})
	states := func() []model.RunState { return runstate.ListSince(h.state, time.Time{}) }

	h.mustRun()
	if got := states(); len(got) != 0 {
		t.Fatalf("run states = %+v, want none", got)
	}

	if err := runstate.Write(h.state, model.RunState{RunID: "20260101-100000-test-agent", Agent: "test-agent", Status: model.RunFailed}); err != nil {
		t.Fatal(err)
	}
	h.mustRun()
	got := states()
	if len(got) != 2 || got[1].Status != model.RunIdle || got[1].CompletedAt == "" {
		t.Fatalf("run states = %+v, want the failure and an idle run", got)
	}
	if failing := runstate.Failing(h.state, []string{"test-agent"}, 1); len(failing) != 0 {
		t.Errorf("still failing: %+v", failing)
	}

	h.mustRun()
	if got := states(); len(got) != 2 {
		t.Errorf("run states = %+v, want no second idle run", got)
	}
}
