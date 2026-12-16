package run

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/review"
	"github.com/leodnlv/vteam/internal/session"
)

const reviewPatch = `diff --git a/app.go b/app.go
--- a/app.go
+++ b/app.go
@@ -1,3 +1,4 @@
 package app
+import "fmt"

 func A() {}
`

var headSHAs = map[string]string{"amy": "a1a1a1a1a1", "bob": "b2b2b2b2b2", "carl": "c3c3c3c3c3"}

func openPR(number int, author, created string) model.OpenPR {
	return model.OpenPR{
		ReviewablePR: model.ReviewablePR{Number: number, Title: "Feature " + author, Branch: "feature-" + author, URL: "https://github.com/org/repo/pull/" + author},
		Author:       author, BaseBranch: "main", HeadSHA: headSHAs[author], CreatedAt: created, Body: "Adds a feature.",
	}
}

func setupReview(t *testing.T, extra obj) *harness {
	cfg := obj{"input": "review", "worktree": true, "readOnly": true, "reviewFilter": obj{"authors": []string{"amy", "bob"}}}
	for k, v := range extra {
		cfg[k] = v
	}
	h := setup(t, project{agent: cfg})
	h.platform.openPRs = []model.OpenPR{
		openPR(3, "bob", "2026-11-03T00:00:00Z"),
		openPR(1, "amy", "2026-11-01T00:00:00Z"),
		openPR(2, "carl", "2026-10-01T00:00:00Z"),
	}
	h.platform.diff = model.PRDiff{Refs: model.DiffRefs{Base: "b", Start: "s", Head: "a1a1a1a1a1"}, Patch: reviewPatch}
	return h
}

func reviewOutput(status string, comments ...model.ReviewLineComment) string {
	return reviewVerdict(status, false, comments...)
}

func reviewVerdict(status string, approve bool, comments ...model.ReviewLineComment) string {
	if comments == nil {
		comments = []model.ReviewLineComment{}
	}
	return jsonText(obj{"status": status, "summary": "Reviewed the feature.", "content": obj{"type": "review",
		"body": obj{"comments": comments, "approve": approve}}})
}

func TestCodeReview(t *testing.T) {
	t.Run("reviews the oldest matching PR, posts inline comments, and moves near misses to the nearest diff line", func(t *testing.T) {
		h := setupReview(t, nil)
		writeFile(t, filepath.Join(h.cwd, "vteam", "agents", "test-agent", "ON_FINISH.md"), "Notify.")
		h.tasks.Add(model.Task{Ref: "T-1", Title: "Some old finding", Status: model.StatusTodo, Severity: model.SeverityLow})
		h.claude.thenText(reviewOutput("completed",
			model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Unused import."},
			model.ReviewLineComment{Path: "app.go", Line: 40, Body: "Further down."},
			model.ReviewLineComment{Path: "other.go", Line: 9, Body: "Outside the diff."}))
		h.claude.thenText("hook ok")
		h.mustRun()

		user := h.prompt(0).UserPrompt
		requireContains(t, user, "## Pull Request Under Review", "Number: #1", "Author: amy", "Branch: feature-amy → main",
			"Adds a feature.", "```diff\n"+strings.TrimRight(reviewPatch, "\n"), `"type": "review"`,
			"### Commentable Lines", "- `app.go`: 1-4")
		requireNotContains(t, user, "## Existing Tasks", "Since Your Last Review", `"commitMessage"`)
		requireContains(t, h.prompt(0).JSONSchema, `"review"`)
		if len(h.git.checked) != 1 || !strings.Contains(h.git.checked[0], "|feature-amy|") || !strings.Contains(h.git.checked[0], "/worktrees/review-") {
			t.Errorf("checked out %v", h.git.checked)
		}

		if len(h.platform.reviews) != 1 {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
		posted := h.platform.reviews[0]
		if posted.Number != 1 || posted.Refs.Head != "a1a1a1a1a1" {
			t.Errorf("posted %+v", posted)
		}
		want := []model.InlineComment{
			{Path: "app.go", OldPath: "app.go", Line: 2, Body: "🤖 **vteam test-agent:** Unused import."},
			{Path: "app.go", OldPath: "app.go", Line: 4, OldLine: 3, Body: "🤖 **vteam test-agent:** **Line 40:** Further down."},
		}
		if diff := cmp.Diff(want, posted.Review.Comments); diff != "" {
			t.Error(diff)
		}
		requireContains(t, posted.Review.Body, "reviewed `a1a1a1a`: 3 comments", "`other.go:9`: Outside the diff.", review.Marker("test-agent", "a1a1a1a1a1", false))

		if len(h.git.pushes) != 0 || len(h.tasks.Updates()) != 0 {
			t.Errorf("pushes %v, task updates %v", h.git.pushes, h.tasks.Updates())
		}
		if diff := cmp.Diff([]notification{{"vteam test-agent: PR reviewed", "#1 Feature amy"}}, h.notifier.sent); diff != "" {
			t.Error(diff)
		}
		requireContains(t, h.prompt(1).UserPrompt, "## Reviewed PR", "- Number: #1", `"path": "other.go"`, `"line": 40`)
		requireNotContains(t, posted.Review.Body, "Further down.")
		requireContains(t, h.out.String(), "posted review on PR #1 (2 inline comments)",
			"1 comments were on lines outside the diff, placed on the nearest diff line", "1 comments were on files outside the diff, moved into the review body")
	})

	t.Run("skips PRs already reviewed at their head and re-reviews one that moved", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.bodies = map[int][]string{
			1: {"done " + review.Marker("test-agent", "a1a1a1a1a1", false)},
			3: {review.Marker("other-agent", "0b0b0b0b0b", false), review.Marker("test-agent", "0b0b0b0b0b", false)},
		}
		h.platform.diff.Refs.Head = "b2b2b2b2b2"
		h.claude.thenText(reviewOutput("completed"))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "Number: #3", "### Since Your Last Review", "`git diff 0b0b0b0b0b..HEAD`")
		requireContains(t, h.out.String(), "re-review since 0b0b0b0")
		if len(h.platform.reviews) != 1 || h.platform.reviews[0].Number != 3 {
			t.Errorf("reviews = %+v", h.platform.reviews)
		}
	})

	t.Run("ignores a marker posted by another account", func(t *testing.T) {
		h := setupReview(t, obj{"reviewFilter": obj{"authors": []string{"amy"}}})
		h.platform.foreign = map[int][]string{1: {review.Marker("test-agent", "a1a1a1a1a1", false)}}
		h.claude.thenText(reviewOutput("completed"))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "Number: #1")
		if len(h.platform.reviews) != 1 || h.platform.reviews[0].Number != 1 {
			t.Errorf("reviews = %+v", h.platform.reviews)
		}
	})

	t.Run("counts a marker by the identity's account", func(t *testing.T) {
		h := setupReview(t, obj{"reviewFilter": obj{"authors": []string{"amy"}}})
		h.identity = fakeIdentity{login: "vteam-bot[bot]"}
		h.platform.login = "vteam-bot[bot]"
		h.platform.bodies = map[int][]string{1: {review.Marker("test-agent", "a1a1a1a1a1", false)}}
		h.mustRun()
		if len(h.claude.Calls()) != 0 {
			t.Error("agent ran")
		}
	})

	t.Run("skips a PR whose diff cannot be fetched and reviews the next one", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.diffErrs = map[int]error{1: errors.New("HTTP 406: diff exceeded the maximum number of lines")}
		h.claude.thenText(reviewOutput("completed"))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, "Number: #3")
		requireContains(t, h.out.String(), "skipping PR #1")
		if len(h.platform.reviews) != 1 || h.platform.reviews[0].Number != 3 {
			t.Errorf("reviews = %+v", h.platform.reviews)
		}
	})

	t.Run("fails when every candidate fails to prepare", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.diffErrs = map[int]error{1: errors.New("too big"), 3: errors.New("too big")}
		if err := h.run("test-agent", ""); err == nil {
			t.Fatal("expected an error")
		}
		if len(h.claude.Calls()) != 0 {
			t.Error("agent ran")
		}
	})

	t.Run("does nothing when every matching PR is reviewed", func(t *testing.T) {
		h := setupReview(t, obj{"reviewFilter": obj{"authors": []string{"amy"}}})
		h.platform.bodies = map[int][]string{1: {review.Marker("test-agent", "a1a1a1a1a1", false)}}
		h.mustRun()
		if len(h.claude.Calls()) != 0 {
			t.Error("agent ran")
		}
		requireContains(t, h.out.String(), "no pull requests to review (3 open, 1 match the filter, all reviewed at their head)")
	})

	t.Run("posts again with every comment in the review body when the platform rejects the review", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.reviewErrs = []error{errors.New("HTTP 422: line could not be resolved")}
		h.claude.thenText(reviewOutput("completed", model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Unused import."}))
		h.mustRun()
		if len(h.platform.reviews) != 1 || len(h.platform.reviews[0].Review.Comments) != 0 {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
		requireContains(t, h.platform.reviews[0].Review.Body, "`app.go:2`: Unused import.")
		requireContains(t, h.out.String(), "posting it with every comment in the review body")
	})

	t.Run("fails the run when the review cannot be posted at all", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.reviewErrs = []error{errors.New("HTTP 401")}
		h.claude.thenText(reviewOutput("completed"))
		if err := h.run("test-agent", ""); !errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v", err)
		}
		requireContains(t, h.out.String(), "post the review on PR #1: HTTP 401")
	})

	t.Run("posts inline comments the platform rejected as a separate comment", func(t *testing.T) {
		h := setupReview(t, nil)
		h.platform.rejectLines = []int{3}
		h.claude.thenText(reviewOutput("completed",
			model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Unused import."},
			model.ReviewLineComment{Path: "app.go", Line: 3, Body: "Blank line."}))
		h.mustRun()
		if len(h.platform.posted) != 1 {
			t.Fatalf("posted = %v", h.platform.posted)
		}
		requireContains(t, h.platform.posted[0], "could not be placed on the diff", "`app.go:3`: Blank line.")
		requireNotContains(t, h.platform.posted[0], "Unused import.")
	})

	t.Run("posts nothing for a blocked review", func(t *testing.T) {
		h := setupReview(t, nil)
		h.claude.thenText(jsonText(obj{"status": "blocked", "summary": "Could not build.", "blockerReason": "missing deps"}))
		h.mustRun()
		if len(h.platform.reviews) != 0 {
			t.Errorf("reviews = %+v", h.platform.reviews)
		}
		requireContains(t, h.out.String(), "no review posted, the PR is picked again next run")
	})
}

func TestCodeReviewApproval(t *testing.T) {
	t.Run("approves when the agent may and its verdict is approve", func(t *testing.T) {
		h := setupReview(t, obj{"approve": true})
		h.claude.thenText(reviewVerdict("completed", true, model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Nit."}))
		h.mustRun()
		requireContains(t, h.prompt(0).UserPrompt, `"approve": true|false`, "withdraws that approval")
		requireContains(t, h.prompt(0).JSONSchema, `"approve"`)
		if len(h.platform.reviews) != 1 || !h.platform.reviews[0].Review.Approve {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
		requireContains(t, h.platform.reviews[0].Review.Body, "1 comment, approved", review.Marker("test-agent", "a1a1a1a1a1", true))
		requireContains(t, h.out.String(), "approved PR #1 (1 inline comments)")
		if diff := cmp.Diff([]notification{{"vteam test-agent: PR approved", "#1 Feature amy"}}, h.notifier.sent); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("ignores the verdict of an agent without approve", func(t *testing.T) {
		h := setupReview(t, nil)
		h.claude.thenText(reviewVerdict("completed", true))
		h.mustRun()
		requireNotContains(t, h.prompt(0).UserPrompt, `"approve"`)
		requireContains(t, h.prompt(0).UserPrompt, "It never approves or requests changes.")
		requireNotContains(t, h.prompt(0).JSONSchema, `"approve"`)
		if len(h.platform.reviews) != 1 || h.platform.reviews[0].Review.Approve {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
	})

	t.Run("does not approve a partial review", func(t *testing.T) {
		h := setupReview(t, obj{"approve": true})
		h.claude.thenText(reviewVerdict("partial", true))
		h.mustRun()
		if len(h.platform.reviews) != 1 || h.platform.reviews[0].Review.Approve {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
		requireContains(t, h.out.String(), "the agent approved a partial review, posting it as a comment")
	})

	t.Run("posts without the approval when the platform rejects it", func(t *testing.T) {
		h := setupReview(t, obj{"approve": true})
		own := errors.New("HTTP 422: Can not approve your own pull request")
		h.platform.reviewErrs = []error{own, own}
		h.claude.thenText(reviewVerdict("completed", true, model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Nit."}))
		h.mustRun()
		if len(h.platform.reviews) != 1 {
			t.Fatalf("reviews = %+v", h.platform.reviews)
		}
		posted := h.platform.reviews[0].Review
		if posted.Approve || len(posted.Comments) != 1 {
			t.Errorf("posted %+v", posted)
		}
		requireContains(t, posted.Body, review.Marker("test-agent", "a1a1a1a1a1", false))
		requireContains(t, h.out.String(), "posting it with every comment in the review body", "posting it without the approval",
			"posted review on PR #1 (1 inline comments)")
	})

	t.Run("withdraws the previous approval when a re-review does not approve", func(t *testing.T) {
		h := setupReview(t, obj{"approve": true})
		h.platform.bodies = map[int][]string{1: {review.Body("test-agent", "0a0a0a0a0a", 0, nil, true)}}
		h.claude.thenText(reviewVerdict("completed", false, model.ReviewLineComment{Path: "app.go", Line: 2, Body: "Bug."}))
		h.mustRun()
		requireContains(t, h.out.String(), "re-review since 0a0a0a0 (approved)", "withdrew the approval of 0a0a0a0")
		if len(h.platform.withdrawn) != 1 || h.platform.withdrawn[0] != 1 {
			t.Fatalf("withdrawn = %v", h.platform.withdrawn)
		}
	})

	t.Run("keeps the previous approval when the re-review approves too", func(t *testing.T) {
		h := setupReview(t, obj{"approve": true})
		h.platform.bodies = map[int][]string{1: {review.Body("test-agent", "0a0a0a0a0a", 0, nil, true)}}
		h.claude.thenText(reviewVerdict("completed", true))
		h.mustRun()
		if len(h.platform.withdrawn) != 0 {
			t.Errorf("withdrawn = %v", h.platform.withdrawn)
		}
	})
}

func TestInteractiveCodeReview(t *testing.T) {
	h := setupReview(t, nil)
	s := h.mustHandOff()
	if s.CodeReview == nil || s.CodeReview.PR.Number != 1 {
		t.Fatalf("session code review = %+v", s.CodeReview)
	}
	if diff := cmp.Diff([]string{"vteam-session/" + s.RunID + "<-feature-amy"}, h.git.branches); diff != "" {
		t.Error(diff)
	}
	requireContains(t, readText(t, session.PromptPath(h.state, s.RunID)), "## Pull Request Under Review", "## Interactive Session", `"type": "review"`)

	_, err := h.submit(s, reviewOutput("completed", model.ReviewLineComment{Path: "app.go", Line: 40, Body: "Far away."}))
	if err == nil || !strings.Contains(err.Error(), "app.go:40") || !strings.Contains(err.Error(), "app.go: 1-4") {
		t.Fatalf("submit with a misplaced comment: %v", err)
	}
	if len(h.platform.reviews) != 0 {
		t.Fatalf("posted a review with a misplaced comment: %+v", h.platform.reviews)
	}

	if _, err := h.submit(s, reviewOutput("completed")); err != nil {
		t.Fatalf("submit: %v\n%s", err, h.out.String())
	}
	if len(h.platform.reviews) != 1 || len(h.git.pushes) != 0 {
		t.Errorf("reviews %+v pushes %v", h.platform.reviews, h.git.pushes)
	}
	requireContains(t, h.platform.reviews[0].Review.Body, "reviewed `a1a1a1a`: no comments", review.Marker("test-agent", "a1a1a1a1a1", false))
}
