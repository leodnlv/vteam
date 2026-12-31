package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

func TestGitHubOpenPRs(t *testing.T) {
	r := responder(map[string]string{"gh pr list": `[{"number":4,"title":"T","url":"u","author":{"login":"amy"},"body":"b",
		"headRefName":"feat","headRefOid":"abc","baseRefName":"main","isDraft":true,"labels":[{"name":"wip"}],
		"isCrossRepository":true,"createdAt":"2026-01-01T00:00:00Z","mergeable":"CONFLICTING"}]`})
	prs, err := (&GitHub{Exec: r, Dir: "/r"}).OpenPRs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.OpenPR{{ReviewablePR: model.ReviewablePR{Number: 4, Title: "T", Branch: "feat", URL: "u"}, Author: "amy", Body: "b",
		BaseBranch: "main", HeadSHA: "abc", Draft: true, Labels: []string{"wip"}, Fork: true, CreatedAt: "2026-01-01T00:00:00Z", Mergeable: "conflicting"}}
	if diff := cmp.Diff(want, prs); diff != "" {
		t.Error(diff)
	}
	if args := strings.Join(r.Args()[0], " "); !strings.Contains(args, "--state open") {
		t.Errorf("args = %s", args)
	}
}

func TestGitHubOpenPRsNamesAppBotsByLogin(t *testing.T) {
	r := responder(map[string]string{"gh pr list": `[{"number":4,"author":{"login":"app/acme-vteam","is_bot":true}},{"number":5,"author":{"login":"amy"}}]`})
	prs, err := (&GitHub{Exec: r}).OpenPRs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if prs[0].Author != "acme-vteam[bot]" || prs[1].Author != "amy" {
		t.Errorf("authors = %q, %q", prs[0].Author, prs[1].Author)
	}
}

func TestGitHubReviewBodiesReadsEveryPage(t *testing.T) {
	r := responder(map[string]string{"gh api --paginate repos/{owner}/{repo}/pulls/4/reviews": `[{"body":"one","user":{"login":"amy"}}][{"body":"two","user":{"login":"bot[bot]"}}]`})
	bodies, err := (&GitHub{Exec: r}).ReviewBodies(ctx, 4)
	want := []model.ReviewBody{{Author: "amy", Body: "one"}, {Author: "bot[bot]", Body: "two"}}
	if err != nil || !cmp.Equal(want, bodies) {
		t.Errorf("bodies %v err %v", bodies, err)
	}
}

func TestGitHubPRDiff(t *testing.T) {
	r := responder(map[string]string{"gh pr diff 4 --color never": "diff --git a/x b/x\n"})
	d, err := (&GitHub{Exec: r}).PRDiff(ctx, model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 4}, HeadSHA: "abc"})
	if err != nil || d.Patch != "diff --git a/x b/x\n" || d.Refs.Head != "abc" {
		t.Errorf("diff %+v err %v", d, err)
	}
}

func TestGitHubPRDiffWithEscapeSequences(t *testing.T) {
	const refusal = "the diff contains terminal escape sequences; pass --allow-escape-sequences to output it anyway"
	const plain, allowed = "gh pr diff 4 --color never", "gh pr diff 4 --color never --allow-escape-sequences"
	patch := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1,2 @@\n \x1b[31mred\x1b[0m\n+\x1b[32mgreen\x1b[0m\n"
	cases := []struct {
		name      string
		failures  map[string]string
		wantCalls []string
		wantErr   string
	}{
		{"asks again when gh refuses to print them", map[string]string{plain: refusal}, []string{plain, allowed}, ""},
		{"asks once when gh prints the diff", nil, []string{plain}, ""},
		{"keeps any other error", map[string]string{plain: "HTTP 406"}, []string{plain}, plain + " failed: HTTP 406"},
		{"returns the second call's error", map[string]string{plain: refusal, allowed: "HTTP 502"}, []string{plain, allowed}, allowed + " failed: HTTP 502"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls []string
			r := &execx.Fake{Handler: func(cmd execx.Cmd) (string, error) {
				calls = append(calls, cmd.String())
				if stderr, ok := c.failures[cmd.String()]; ok {
					return "", execx.Failure(cmd, stderr)
				}
				return patch, nil
			}}
			d, err := (&GitHub{Exec: r}).PRDiff(ctx, model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 4}, HeadSHA: "abc"})
			if diff := cmp.Diff(c.wantCalls, calls); diff != "" {
				t.Error(diff)
			}
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Errorf("err = %v, want %s", err, c.wantErr)
				}
				return
			}
			if err != nil || d.Patch != patch || d.Refs.Head != "abc" {
				t.Errorf("diff %+v err %v", d, err)
			}
		})
	}
}

func TestGitHubPostReview(t *testing.T) {
	r := responder(nil)
	review := model.CodeReview{Body: "sum", Comments: []model.InlineComment{{Path: "a.go", OldPath: "a.go", Line: 3, OldLine: 2, Body: "c"}}}
	failed, err := (&GitHub{Exec: r}).PostReview(ctx, 4, model.DiffRefs{Head: "abc"}, review)
	if err != nil || failed != nil {
		t.Fatalf("failed %v err %v", failed, err)
	}
	call := r.Calls()[0]
	if got := strings.Join(call.Args, " "); got != "api -X POST repos/{owner}/{repo}/pulls/4/reviews -H Content-Type: application/json --input -" {
		t.Errorf("args = %s", got)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(call.Stdin), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"commit_id": "abc", "body": "sum", "event": "COMMENT",
		"comments": []any{map[string]any{"path": "a.go", "line": float64(3), "side": "RIGHT", "body": "c"}}}
	if diff := cmp.Diff(want, body); diff != "" {
		t.Error(diff)
	}
}

func TestGitHubPostReviewFailure(t *testing.T) {
	r := responder(nil, "gh api -X POST")
	if _, err := (&GitHub{Exec: r}).PostReview(ctx, 4, model.DiffRefs{Head: "abc"}, model.CodeReview{Body: "x"}); err == nil {
		t.Error("want error")
	}
}

func TestGitLabOpenPRs(t *testing.T) {
	r := responder(map[string]string{"glab api --paginate projects/:id/merge_requests?state=opened": `[
		{"iid":7,"title":"T","web_url":"u","description":"d","author":{"username":"bob"},"source_branch":"feat",
		 "target_branch":"main","sha":"abc","draft":false,"work_in_progress":true,"labels":["x"],
		 "source_project_id":1,"target_project_id":1,"created_at":"2026-01-01T00:00:00Z","has_conflicts":true,"merge_status":"cannot_be_merged"},
		{"iid":8,"source_project_id":2,"target_project_id":1}]`})
	prs, err := (&GitLab{Exec: r}).OpenPRs(ctx)
	if err != nil || len(prs) != 2 {
		t.Fatalf("prs %v err %v", prs, err)
	}
	want := model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 7, Title: "T", Branch: "feat", URL: "u"}, Author: "bob", Body: "d",
		BaseBranch: "main", HeadSHA: "abc", Draft: true, Labels: []string{"x"}, CreatedAt: "2026-01-01T00:00:00Z", Mergeable: "conflicting"}
	if diff := cmp.Diff(want, prs[0]); diff != "" {
		t.Error(diff)
	}
	if !prs[1].Fork {
		t.Error("MR from another project should be a fork")
	}
}

func TestGitLabReviewBodiesSkipsSystemNotes(t *testing.T) {
	r := responder(map[string]string{"glab api --paginate projects/:id/merge_requests/7/notes": `[{"body":"added 1 commit","system":true},{"body":"review","author":{"username":"amy"}}]`})
	bodies, err := (&GitLab{Exec: r}).ReviewBodies(ctx, 7)
	if err != nil || !cmp.Equal([]model.ReviewBody{{Author: "amy", Body: "review"}}, bodies) {
		t.Errorf("bodies %v err %v", bodies, err)
	}
	if args := strings.Join(r.Args()[0], " "); !strings.Contains(args, "sort=asc") {
		t.Errorf("args = %s", args)
	}
}

func TestGitLabPRDiffBuildsAUnifiedDiff(t *testing.T) {
	r := responder(map[string]string{
		"glab api projects/:id/merge_requests/7": `{"diff_refs":{"base_sha":"b","start_sha":"s","head_sha":"h"}}`,
		"glab api --paginate projects/:id/merge_requests/7/diffs": `[
			{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-x\n+y"},
			{"old_path":"n.go","new_path":"n.go","new_file":true,"diff":"@@ -0,0 +1 @@\n+z\n"},
			{"old_path":"d.go","new_path":"d.go","deleted_file":true,"diff":"@@ -1 +0,0 @@\n-q\n"}]`,
	})
	d, err := (&GitLab{Exec: r}).PRDiff(ctx, model.OpenPR{ReviewablePR: model.ReviewablePR{Number: 7}})
	if err != nil {
		t.Fatal(err)
	}
	want := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-x\n+y\n" +
		"diff --git a/n.go b/n.go\n--- /dev/null\n+++ b/n.go\n@@ -0,0 +1 @@\n+z\n" +
		"diff --git a/d.go b/d.go\n--- a/d.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-q\n"
	if diff := cmp.Diff(want, d.Patch); diff != "" {
		t.Error(diff)
	}
	if d.Refs != (model.DiffRefs{Base: "b", Start: "s", Head: "h"}) {
		t.Errorf("refs = %+v", d.Refs)
	}
}

func TestGitLabPostReview(t *testing.T) {
	r := responder(nil, "glab api -X POST projects/:id/merge_requests/7/discussions -H Content-Type: application/json --input - BAD")
	refs := model.DiffRefs{Base: "b", Start: "s", Head: "h"}
	review := model.CodeReview{Body: "sum", Comments: []model.InlineComment{
		{Path: "a.go", OldPath: "a.go", Line: 3, OldLine: 2, Body: "context"},
		{Path: "a.go", OldPath: "a.go", Line: 4, Body: "added"},
	}}
	failed, err := (&GitLab{Exec: r}).PostReview(ctx, 7, refs, review)
	if err != nil || failed != nil {
		t.Fatalf("failed %v err %v", failed, err)
	}
	calls := r.Calls()
	if len(calls) != 3 || strings.Join(calls[0].Args, " ") != "api projects/:id/merge_requests/7/notes -f body=sum" {
		t.Fatalf("calls = %v", r.Args())
	}
	var first, second map[string]any
	_ = json.Unmarshal([]byte(calls[1].Stdin), &first)
	_ = json.Unmarshal([]byte(calls[2].Stdin), &second)
	want := map[string]any{"body": "context", "position": map[string]any{"position_type": "text", "base_sha": "b", "start_sha": "s",
		"head_sha": "h", "old_path": "a.go", "new_path": "a.go", "new_line": float64(3), "old_line": float64(2)}}
	if diff := cmp.Diff(want, first); diff != "" {
		t.Error(diff)
	}
	if _, ok := second["position"].(map[string]any)["old_line"]; ok {
		t.Errorf("added line has an old_line: %v", second)
	}
}

func TestGitLabPostReviewReportsRejectedComments(t *testing.T) {
	r := responder(nil, "glab api -X POST projects/:id/merge_requests/7/discussions")
	review := model.CodeReview{Body: "sum", Comments: []model.InlineComment{{Path: "a.go", Line: 3, Body: "x"}, {Path: "a.go", Line: 4, Body: "y"}}}
	failed, err := (&GitLab{Exec: r}).PostReview(ctx, 7, model.DiffRefs{}, review)
	if err != nil || !cmp.Equal([]int{0, 1}, failed) {
		t.Errorf("failed %v err %v", failed, err)
	}
}

func TestGitLabPostReviewFailsWhenTheNoteFails(t *testing.T) {
	r := responder(nil, "glab api projects/:id/merge_requests/7/notes")
	review := model.CodeReview{Body: "sum", Comments: []model.InlineComment{{Path: "a.go", Line: 3, Body: "x"}}}
	if _, err := (&GitLab{Exec: r}).PostReview(ctx, 7, model.DiffRefs{}, review); err == nil || len(r.Calls()) != 1 {
		t.Errorf("err %v calls %v", err, r.Args())
	}
}

func TestGitHubPostReviewApproves(t *testing.T) {
	r := responder(nil)
	if _, err := (&GitHub{Exec: r}).PostReview(ctx, 4, model.DiffRefs{Head: "abc"}, model.CodeReview{Body: "ok", Approve: true}); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(r.Calls()[0].Stdin), &body); err != nil || body["event"] != "APPROVE" || body["commit_id"] != "abc" {
		t.Errorf("body %v err %v", body, err)
	}
}

func TestGitHubWithdrawApprovalDismissesOnlyItsOwnApprovals(t *testing.T) {
	r := responder(map[string]string{"gh api --paginate repos/{owner}/{repo}/pulls/4/reviews": `[
		{"id":1,"state":"APPROVED","body":"mine","user":{"login":"Bot"}},
			{"id":5,"state":"APPROVED","body":"mine","user":{"login":"mallory"}},
		{"id":2,"state":"COMMENTED","body":"mine"},
		{"id":3,"state":"APPROVED","body":"someone else"},
		{"id":4,"state":"DISMISSED","body":"mine"}]`})
	err := (&GitHub{Exec: r}).WithdrawApproval(ctx, 4, "not anymore", func(author, body string) bool { return body == "mine" && author == "Bot" })
	if err != nil {
		t.Fatal(err)
	}
	args := r.Args()
	if len(args) != 2 || strings.Join(args[1][1:], " ") != "api -X PUT repos/{owner}/{repo}/pulls/4/reviews/1/dismissals -f message=not anymore -f event=DISMISS" {
		t.Errorf("calls = %v", args)
	}
}

func TestGitLabPostReviewApprovesFirst(t *testing.T) {
	r := responder(map[string]string{"glab api projects/:id/merge_requests/7/approvals": `{"user_has_approved":false}`})
	if _, err := (&GitLab{Exec: r}).PostReview(ctx, 7, model.DiffRefs{Head: "h"}, model.CodeReview{Body: "ok", Approve: true}); err != nil {
		t.Fatal(err)
	}
	args := r.Args()
	if len(args) != 3 || strings.Join(args[1][1:], " ") != "api -X POST projects/:id/merge_requests/7/approve -f sha=h" ||
		strings.Join(args[2][1:], " ") != "api projects/:id/merge_requests/7/notes -f body=ok" {
		t.Errorf("calls = %v", args)
	}
}

func TestGitLabPostReviewKeepsAnExistingApproval(t *testing.T) {
	r := responder(map[string]string{"glab api projects/:id/merge_requests/7/approvals": `{"user_has_approved":true}`})
	if _, err := (&GitLab{Exec: r}).PostReview(ctx, 7, model.DiffRefs{Head: "h"}, model.CodeReview{Body: "ok", Approve: true}); err != nil {
		t.Fatal(err)
	}
	if args := r.Args(); len(args) != 2 || strings.Contains(strings.Join(args[1], " "), "/approve") {
		t.Errorf("calls = %v", args)
	}
}

func TestGitLabPostReviewPostsNothingWhenTheApprovalFails(t *testing.T) {
	r := responder(map[string]string{"glab api projects/:id/merge_requests/7/approvals": `{"user_has_approved":false}`},
		"glab api -X POST projects/:id/merge_requests/7/approve")
	if _, err := (&GitLab{Exec: r}).PostReview(ctx, 7, model.DiffRefs{Head: "h"}, model.CodeReview{Body: "ok", Approve: true}); err == nil || len(r.Calls()) != 2 {
		t.Errorf("err %v calls %v", err, r.Args())
	}
}

func TestGitLabWithdrawApproval(t *testing.T) {
	for _, approved := range []bool{true, false} {
		r := responder(map[string]string{"glab api projects/:id/merge_requests/7/approvals": fmt.Sprintf(`{"user_has_approved":%t}`, approved)})
		if err := (&GitLab{Exec: r}).WithdrawApproval(ctx, 7, "msg", nil); err != nil {
			t.Fatal(err)
		}
		args := r.Args()
		unapproved := len(args) == 2 && strings.Join(args[1][1:], " ") == "api -X POST projects/:id/merge_requests/7/unapprove"
		if unapproved != approved || (!approved && len(args) != 1) {
			t.Errorf("approved %t: calls = %v", approved, args)
		}
	}
}

func TestCurrentLogin(t *testing.T) {
	gh, err := (&GitHub{Exec: responder(map[string]string{"gh api user --jq .login": "amy\n"})}).CurrentLogin(ctx)
	if err != nil || gh != "amy" {
		t.Errorf("github login %q err %v", gh, err)
	}
	gl, err := (&GitLab{Exec: responder(map[string]string{"glab api user": `{"username":"bob"}`})}).CurrentLogin(ctx)
	if err != nil || gl != "bob" {
		t.Errorf("gitlab login %q err %v", gl, err)
	}
}
