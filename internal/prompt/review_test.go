package prompt

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

func reviewAgent(t *testing.T, memory bool) *config.Agent {
	a := &config.Agent{Name: "reviewer", Input: config.InputReview, Worktree: true, ReadOnly: true, AgentMDPath: writeMD(t, "AGENT.md", "Review.")}
	if memory {
		a.Memory = &config.Subagent{}
	}
	return a
}

func codeReview(patch string) *model.CodeReviewContext {
	return &model.CodeReviewContext{
		PR: model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 9, Title: "Add cache", Branch: "cache", URL: "u"},
			Author: "amy", BaseBranch: "main"},
		Refs:    model.DiffRefs{Head: "0123456789"},
		Patch:   patch,
		Threads: []model.ReviewThread{{Path: "a.go", Line: 3, Comments: []model.ReviewComment{{Author: "bob", Body: "Why?"}}}},
	}
}

func TestBuildCodeReview(t *testing.T) {
	patch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-x\n+y\n"
	parts, err := Build(Input{Agent: reviewAgent(t, true), CodeReview: codeReview(patch),
		Existing: []model.Task{{Title: "unrelated", Status: model.StatusTodo}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Pull Request Under Review", "Author: amy", "Branch: cache → main", "(no description)",
		"#### `a.go:3`", "**bob:** Why?", "```diff\n" + strings.TrimRight(patch, "\n") + "\n```", `"type": "review"`, `"memoryFacts"`, "### Commentable Lines", "- `a.go`: 1"} {
		if !strings.Contains(parts.UserPrompt, want) {
			t.Errorf("missing %q in:\n%s", want, parts.UserPrompt)
		}
	}
	for _, unwanted := range []string{"## Existing Tasks", "Since Your Last Review", "commitMessage", "filesChanged"} {
		if strings.Contains(parts.UserPrompt, unwanted) {
			t.Errorf("unexpected %q", unwanted)
		}
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(parts.OutputSchema), &schema); err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties["commitMessage"]; ok {
		t.Error("review schema offers commitMessage")
	}
	if !strings.Contains(parts.OutputSchema, `"enum":["review"]`) {
		t.Errorf("schema = %s", parts.OutputSchema)
	}
}

func TestBuildCodeReviewLargeDiffAndReReview(t *testing.T) {
	patch := "diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -1 +1 @@\n-x\n+" + strings.Repeat("y", MaxReviewPatch) + "\n"
	cr := codeReview(patch)
	cr.PreviousSHA = "fedcba9876"
	parts, err := Build(Input{Agent: reviewAgent(t, false), CodeReview: cr, SubmitCommand: "vteam submit"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The diff is too large", "git diff origin/main...HEAD", "- `big.go`",
		"at `fedcba9`", "`git diff fedcba9876..HEAD`", "## Interactive Session", "vteam submit <<'VTEAM_OUTPUT'"} {
		if !strings.Contains(parts.UserPrompt, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(parts.UserPrompt, "```diff") || strings.Contains(parts.UserPrompt, "memoryUpdate") {
		t.Error("large diff or memory fields included")
	}
}

func TestBuildCodeReviewShowsEscapeCharacters(t *testing.T) {
	parts, err := Build(Input{Agent: reviewAgent(t, false), CodeReview: codeReview(
		"diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n \x1b[31mred\x1b[0m\n+\x1b[2Jcleared\n")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(parts.UserPrompt, "\x1b") {
		t.Error("raw escape character in the prompt")
	}
	for _, want := range []string{"\n ^[[31mred^[[0m\n+^[[2Jcleared\n```", "- `a.go`: 1-2"} {
		if !strings.Contains(parts.UserPrompt, want) {
			t.Errorf("missing %q in:\n%s", want, parts.UserPrompt)
		}
	}
}

func TestFollowUpDiffShowsEscapeCharacters(t *testing.T) {
	got := followUpDiff("@@ -1 +1,2 @@\n \x1b[31mred\x1b[0m\n+\x1b[2Jcleared\n")
	if strings.Contains(got, "\x1b") || !strings.Contains(got, "\n ^[[31mred^[[0m\n+^[[2Jcleared\n```") {
		t.Errorf("diff = %q", got)
	}
}
