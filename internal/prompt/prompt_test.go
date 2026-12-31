package prompt

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/golden"
	"github.com/leodnlv/vteam/internal/model"
)

func writeMD(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type goldenAgent struct {
	Name     string
	Output   string
	Input    string
	Worktree bool
	Memory   bool
	Approve  bool
}

var topLevelField = regexp.MustCompile(`(?m)^  "(\w+)":`)

func requirePromptOffersSchemaFields(t *testing.T, p Parts) {
	t.Helper()
	var schema struct{ Properties map[string]any }
	if err := json.Unmarshal([]byte(p.OutputSchema), &schema); err != nil {
		t.Fatal(err)
	}
	var offered []string
	example := p.UserPrompt[strings.LastIndex(p.UserPrompt, "\n{\n"):]
	for _, m := range topLevelField.FindAllStringSubmatch(example, -1) {
		offered = append(offered, m[1])
	}
	slices.Sort(offered)
	if diff := cmp.Diff(slices.Sorted(maps.Keys(schema.Properties)), offered); diff != "" {
		t.Errorf("fields offered by the prompt differ from the schema's (-schema +prompt):\n%s", diff)
	}
}

func TestBuildGolden(t *testing.T) {
	var cases []struct {
		Name          string
		Agent         goldenAgent
		AgentMd       string
		ExistingTasks []model.Task
		Task          *model.Task
		Review        *model.PRFollowUpContext
		Focus         string
		MemoryContent string
		MemoryFacts   string
		SubmitCommand string
		Expected      Parts
	}
	golden.Load(t, "prompt", &cases)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			agent := &config.Agent{Name: c.Agent.Name, Output: c.Agent.Output, Input: c.Agent.Input, Worktree: c.Agent.Worktree, Approve: c.Agent.Approve,
				AgentMDPath: writeMD(t, "AGENT.md", c.AgentMd)}
			if c.Agent.Memory {
				agent.Memory = &config.Subagent{MDPath: "MEMORY.md"}
			}
			in := Input{Agent: agent, Existing: c.ExistingTasks, Task: c.Task, FollowUp: c.Review, Focus: c.Focus, MemoryFacts: c.MemoryFacts, MemoryLog: c.MemoryContent, SubmitCommand: c.SubmitCommand}
			got, err := Build(in)
			if err != nil {
				t.Fatal(err)
			}
			if got.OutputSchema == "" {
				t.Error("agent prompts must carry an output schema")
			}
			requirePromptOffersSchemaFields(t, got)
			got.OutputSchema = ""
			if diff := cmp.Diff(c.Expected, got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func TestOnFinishGolden(t *testing.T) {
	var cases []struct {
		Name       string
		Outcome    model.RunOutcome
		OnFinishMd string
		Expected   Parts
	}
	golden.Load(t, "on-finish-prompt", &cases)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			got, err := OnFinish(&config.Subagent{MDPath: writeMD(t, "ON_FINISH.md", c.OnFinishMd)}, c.Outcome)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(c.Expected, got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func TestMemoryCurationGolden(t *testing.T) {
	var cases []struct {
		Name, Log, MemoryMd string
		MaxLines            int
		Expected            Parts
	}
	golden.Load(t, "memory-prompt", &cases)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			got, err := MemoryCuration(&config.Subagent{MDPath: writeMD(t, "MEMORY.md", c.MemoryMd), MaxLines: c.MaxLines}, c.Log)
			if err != nil {
				t.Fatal(err)
			}
			c.Expected.OutputSchema = MemoryCurationSchema
			if diff := cmp.Diff(c.Expected, got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func build(t *testing.T, in Input) Parts {
	t.Helper()
	if in.Agent == nil {
		in.Agent = &config.Agent{Name: "bot"}
	}
	if in.Agent.AgentMDPath == "" {
		in.Agent.AgentMDPath = writeMD(t, "AGENT.md", "\n  You are a bot.  \n")
	}
	p, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func requireOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	last := -1
	for _, p := range parts {
		i := strings.Index(text, p)
		if i == -1 {
			t.Fatalf("missing %q", p)
		}
		if i < last {
			t.Fatalf("%q is out of order", p)
		}
		last = i
	}
}

func TestBuild(t *testing.T) {
	t.Run("uses the trimmed AGENT.md as the system prompt", func(t *testing.T) {
		if p := build(t, Input{}); p.SystemPrompt != "You are a bot." {
			t.Errorf("system = %q", p.SystemPrompt)
		}
	})

	t.Run("orders focus, memory, existing tasks, task, notes, and output format", func(t *testing.T) {
		agent := &config.Agent{Name: "coder", Memory: &config.Subagent{}}
		task := &model.Task{Title: "Fix", Severity: "high", Description: "Body", Notes: []model.TaskNote{{Body: "first", CreatedAt: "t1"}, {Body: "second", CreatedAt: "t2"}}}
		p := build(t, Input{Agent: agent, Existing: []model.Task{{Status: "canceled", Severity: "low", Title: "Old"}}, Task: task, Focus: "auth", MemoryFacts: "- kept", MemoryLog: "remembered"})
		requireOrder(t, p.UserPrompt, "## Priority Focus", "auth", "## Agent Memory", "### Durable Facts\n\n- kept", "### Recent Runs\n\nremembered",
			"## Existing Tasks", "- [canceled] low | Old", "## Your Task", "Title: Fix\nSeverity: high\n\nBody",
			"## Task Notes", "### t1\n\nfirst", "### t2\n\nsecond", "## Output Format", `"memoryUpdate"`, `"memoryFacts"`)
	})

	t.Run("lists a task waiting on its pull request as in review", func(t *testing.T) {
		existing := []model.Task{
			{Status: "active", Severity: "high", Title: "Reviewed", Metadata: map[string]string{"pr-url": "u"}, Labels: []string{"review"}},
			{Status: "active", Severity: "low", Title: "Worked on"},
		}
		p := build(t, Input{Agent: &config.Agent{Name: "improver"}, Existing: existing})
		requireOrder(t, p.UserPrompt, "- [in review] high | Reviewed", "- [active] low | Worked on")
	})

	t.Run("shows only the memory parts that exist", func(t *testing.T) {
		agent := &config.Agent{Name: "coder", Memory: &config.Subagent{}}
		p := build(t, Input{Agent: agent, MemoryFacts: "- a fact"})
		requireOrder(t, p.UserPrompt, "### Durable Facts\n\n- a fact")
		if strings.Contains(p.UserPrompt, "### Recent Runs") {
			t.Error("empty log rendered")
		}
	})

	t.Run("omits sections without content", func(t *testing.T) {
		p := build(t, Input{Task: &model.Task{Title: "x"}})
		for _, absent := range []string{"## Priority Focus", "## Agent Memory", "## Existing Tasks", "## Task Notes", "## Pull Request", "## Existing Pull Request", "memoryUpdate", "memoryFacts", "threadReplies"} {
			if strings.Contains(p.UserPrompt, absent) {
				t.Errorf("unexpected %q", absent)
			}
		}
	})

	t.Run("uses the task content schema only for output: task", func(t *testing.T) {
		task := build(t, Input{Agent: &config.Agent{Output: config.OutputTask}})
		generic := build(t, Input{})
		if !strings.Contains(task.UserPrompt, `"type": "task"`) || !strings.Contains(task.UserPrompt, "no aven commands") {
			t.Error("task schema missing")
		}
		if !strings.Contains(generic.UserPrompt, `"type": "generic"`) || !strings.Contains(generic.UserPrompt, "Do NOT run git add") {
			t.Error("generic schema missing")
		}
	})

	t.Run("labels follow-up threads and offers threadReplies only when threads are open", func(t *testing.T) {
		pr := model.PullRequestInfo{ReviewablePR: model.ReviewablePR{Title: "PR", URL: "u", Branch: "b"}}
		threads := []model.ReviewThread{
			{ID: "X1", Path: "a.ts", Line: 3, Comments: []model.ReviewComment{{Author: "amy", Body: "rename"}}},
			{ID: "X2", Comments: []model.ReviewComment{{Author: "bob", Body: "general"}}},
		}
		p := build(t, Input{FollowUp: &model.PRFollowUpContext{PR: pr, Threads: threads}})
		requireOrder(t, p.UserPrompt, "## Existing Pull Request", "### T1 · `a.ts:3`", "**amy:** rename", "### T2 · General", "**bob:** general", `"threadReplies"`)
		if strings.Contains(p.UserPrompt, "X1") {
			t.Error("platform thread ID leaked into the prompt")
		}
		empty := build(t, Input{FollowUp: &model.PRFollowUpContext{PR: pr}})
		if !strings.Contains(empty.UserPrompt, "no unresolved review threads") || strings.Contains(empty.UserPrompt, "threadReplies") {
			t.Error("empty follow-up rendered wrong")
		}
	})

	t.Run("fails when AGENT.md cannot be read", func(t *testing.T) {
		if _, err := Build(Input{Agent: &config.Agent{AgentMDPath: filepath.Join(t.TempDir(), "missing.md")}}); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestOnFinishRendersTaskContentAsJSON(t *testing.T) {
	cfg := &config.Subagent{MDPath: writeMD(t, "ON_FINISH.md", "Notify.")}
	p, err := OnFinish(cfg, model.RunOutcome{Agent: "a", Status: "completed", Content: &model.Content{Type: model.ContentTask,
		Task: &model.TaskContentBody{Title: "<b>", Severity: "low", Description: "a & b", Files: []string{"x.ts"}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := "## Content\n\n{\n  \"title\": \"<b>\",\n  \"severity\": \"low\",\n  \"description\": \"a & b\",\n  \"files\": [\n    \"x.ts\"\n  ]\n}"
	if !strings.HasSuffix(p.UserPrompt, want) {
		t.Errorf("prompt:\n%s", p.UserPrompt)
	}
}

func TestMemoryCurationSchemaIsValidJSON(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(MemoryCurationSchema), &schema); err != nil {
		t.Fatal(err)
	}
}

func TestThreadRef(t *testing.T) {
	if ThreadRef(0) != "T1" || ThreadRef(9) != "T10" {
		t.Error("wrong labels")
	}
}

func TestBuildInteractive(t *testing.T) {
	const submit = "vteam submit --project /app --session 20261106-120000-coder"
	t.Run("asks Claude to work with the user and submit with the command", func(t *testing.T) {
		p := build(t, Input{Agent: &config.Agent{Name: "coder"}, Task: &model.Task{Title: "Fix it", Severity: "high", Description: "Broken."}, SubmitCommand: submit})
		requireOrder(t, p.UserPrompt, "## Your Task", "## Interactive Session", submit+" <<'VTEAM_OUTPUT'", `"type": "generic"`, `"commitMessage"`)
		for _, unwanted := range []string{"## Output Format", "Output ONLY valid JSON", "memoryUpdate", "threadReplies", `"type": "tasks"`} {
			if strings.Contains(p.UserPrompt, unwanted) {
				t.Errorf("unexpected %q", unwanted)
			}
		}
	})

	t.Run("offers a task list to task agents, and memory and thread replies when they apply", func(t *testing.T) {
		agent := &config.Agent{Name: "improver", Output: config.OutputTask, Memory: &config.Subagent{}}
		followUp := &model.PRFollowUpContext{PR: model.PullRequestInfo{ReviewablePR: model.ReviewablePR{Number: 1, URL: "u"}},
			Threads: []model.ReviewThread{{ID: "x", Comments: []model.ReviewComment{{Author: "a", Body: "b"}}}}}
		p := build(t, Input{Agent: agent, FollowUp: followUp, SubmitCommand: submit})
		requireContains := func(parts ...string) {
			for _, part := range parts {
				if !strings.Contains(p.UserPrompt, part) {
					t.Errorf("missing %q", part)
				}
			}
		}
		requireContains(`"type": "tasks"`, "one task per finding", `"memoryUpdate"`, `"threadReplies"`, "Do not reply to threads yourself")
	})
}

func TestOnFinishRendersTaskListsAsJSON(t *testing.T) {
	cfg := &config.Subagent{MDPath: writeMD(t, "ON_FINISH.md", "Notify.")}
	p, err := OnFinish(cfg, model.RunOutcome{Agent: "a", Status: "completed", Content: &model.Content{Type: model.ContentTasks,
		Tasks: []model.TaskContentBody{{Title: "A", Severity: "low", Description: "d", Files: []string{"x"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.UserPrompt, "## Content\n\n[\n  {\n    \"title\": \"A\"") {
		t.Errorf("prompt:\n%s", p.UserPrompt)
	}
}
