package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

var ctx = context.Background()

// responder answers each command with the first response whose key prefixes "name arg1 arg2 ...".
func responder(responses map[string]string, failures ...string) *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		line := c.Name + " " + strings.Join(c.Args, " ")
		for _, f := range failures {
			if strings.HasPrefix(line, f) {
				return "", execx.Failure(c, "boom")
			}
		}
		best := ""
		for key := range responses {
			if strings.HasPrefix(line, key) && len(key) > len(best) {
				best = key
			}
		}
		if best == "" {
			return "", nil
		}
		return responses[best], nil
	}}
}

func TestNewPicksThePlatform(t *testing.T) {
	if _, ok := New(model.GitHub, "/r")(ctx).(*GitHub); !ok {
		t.Error("github")
	}
	if gl, ok := New(model.GitLab, "/r")(ctx).(*GitLab); !ok || gl.Dir != "/r" {
		t.Error("gitlab")
	}
}

func TestGitHubReviewStatus(t *testing.T) {
	for decision, want := range map[string]model.PRReviewStatus{
		"APPROVED": "approved", "CHANGES_REQUESTED": "changes_requested", "REVIEW_REQUIRED": "review_required",
	} {
		if got := GitHubReviewStatus(decision, []string{"APPROVED"}); got != want {
			t.Errorf("%s -> %s, want %s", decision, got, want)
		}
	}
	cases := []struct {
		states []string
		want   model.PRReviewStatus
	}{
		{[]string{"APPROVED"}, "approved"},
		{[]string{"APPROVED", "CHANGES_REQUESTED"}, "changes_requested"},
		{[]string{"COMMENTED"}, "none"},
		{nil, "none"},
	}
	for _, c := range cases {
		if got := GitHubReviewStatus("", c.states); got != c.want {
			t.Errorf("fallback %v -> %s, want %s", c.states, got, c.want)
		}
	}
}

func TestGitLabReviewStatus(t *testing.T) {
	someone := []any{map[string]any{}}
	cases := []struct {
		name   string
		status string
		a      Approvals
		want   model.PRReviewStatus
	}{
		{"reports requested changes first", "requested_changes", Approvals{true, someone}, "changes_requested"},
		{"approved when someone approved and the rules are met", "mergeable", Approvals{true, someone}, "approved"},
		{"review required when rules are not met", "not_approved", Approvals{false, someone}, "review_required"},
		{"review required without approvals", "not_approved", Approvals{false, nil}, "review_required"},
		{"none when no approvals are needed or given", "mergeable", Approvals{true, nil}, "none"},
	}
	for _, c := range cases {
		if got := GitLabReviewStatus(c.status, c.a); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestGitHubOpenReviewThreadsAcrossPages(t *testing.T) {
	page := func(id string, next bool, cursor string) string {
		return fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":%t,"endCursor":%q},"nodes":[{"id":%q,"isResolved":false,"path":"a.ts","line":1,"comments":{"nodes":[]}}]}}}}}`, next, cursor, id)
	}
	fake := &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		line := strings.Join(c.Args, " ")
		switch {
		case c.Name == "gh" && c.Args[0] == "repo":
			return "o/r\n", nil
		case strings.Contains(line, "after=C1"):
			return page("T_2", false, ""), nil
		}
		return page("T_1", true, "C1"), nil
	}}
	threads, err := (&GitHub{Exec: fake}).OpenReviewThreads(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 2 || threads[0].ID != "T_1" || threads[1].ID != "T_2" {
		t.Errorf("threads = %+v", threads)
	}
}

func TestGitHubPullRequest(t *testing.T) {
	fake := responder(map[string]string{"gh pr view": `{"number":3,"title":"T","headRefName":"vteam/x","baseRefName":"main","url":"https://github.com/o/r/pull/3",
		"state":"OPEN","labels":[{"name":"vteam"},{"name":"vteam:changes-requested"}],"mergeable":"CONFLICTING","reviewDecision":"","latestReviews":[{"state":"APPROVED"}]}`})
	pr, err := (&GitHub{Exec: fake}).PullRequest(ctx, "https://github.com/o/r/pull/3")
	if err != nil {
		t.Fatal(err)
	}
	want := model.PullRequestInfo{
		ReviewablePR: model.ReviewablePR{Number: 3, Title: "T", Branch: "vteam/x", URL: "https://github.com/o/r/pull/3"},
		State:        "open", BaseBranch: "main", Labels: []string{"vteam", "vteam:changes-requested"},
		Mergeable: "conflicting", Review: "approved",
	}
	if diff := cmp.Diff(want, pr); diff != "" {
		t.Error(diff)
	}
	if args := fake.Calls()[0].Args; args[2] != "https://github.com/o/r/pull/3" || !strings.Contains(args[4], "latestReviews") {
		t.Errorf("args = %v", args)
	}
}

func TestGitHubOpenReviewThreads(t *testing.T) {
	fake := responder(map[string]string{
		"gh repo view": "acme/app\n",
		"gh api graphql": `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
			{"id":"T_1","isResolved":false,"path":"a.ts","line":null,"originalLine":4,"comments":{"nodes":[{"author":{"login":"amy"},"body":"fix"},{"author":null,"body":"gone"}]}},
			{"id":"T_2","isResolved":true,"path":"b.ts","line":1,"comments":{"nodes":[]}}
		]}}}}}`,
	})
	threads, err := (&GitHub{Exec: fake}).OpenReviewThreads(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ReviewThread{{ID: "T_1", Path: "a.ts", Line: 4, Comments: []model.ReviewComment{
		{Author: "amy", Body: "fix"}, {Author: "ghost", Body: "gone"},
	}}}
	if diff := cmp.Diff(want, threads); diff != "" {
		t.Error(diff)
	}
	args := fake.Calls()[1].Args
	if diff := cmp.Diff([]string{"-f", "owner=acme", "-f", "name=app", "-F", "number=12"}, args[4:]); diff != "" {
		t.Errorf("graphql variables:\n%s", diff)
	}
}

func TestGitHubMutations(t *testing.T) {
	fake := responder(nil)
	gh := &GitHub{Exec: fake}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(gh.ReplyToThread(ctx, 1, "T_1", "done"))
	must(gh.ResolveThread(ctx, 1, "T_1"))
	must(gh.PostComment(ctx, 4, "it's `done`"))
	must(gh.RemoveLabel(ctx, 4, "needs work/now"))
	must(gh.AddLabel(ctx, 4, "vteam:stuck"))

	calls := fake.Calls()
	if a := calls[0].Args; !strings.Contains(a[3], "addPullRequestReviewThreadReply") || a[5] != "id=T_1" || a[7] != "body=done" {
		t.Errorf("reply args = %v", a)
	}
	if a := calls[1].Args; !strings.Contains(a[3], "resolveReviewThread") || a[5] != "id=T_1" {
		t.Errorf("resolve args = %v", a)
	}
	if diff := cmp.Diff([]string{"pr", "comment", "4", "--body", "it's `done`"}, calls[2].Args); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{"api", "-X", "DELETE", "repos/{owner}/{repo}/issues/4/labels/needs%20work%2Fnow"}, calls[3].Args); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{"api", "-X", "POST", "repos/{owner}/{repo}/issues/4/labels", "-f", "labels[]=vteam:stuck"}, calls[4].Args); diff != "" {
		t.Error(diff)
	}
}

func TestGitHubRemoveLabelAcceptsAMissingLabel(t *testing.T) {
	failing := func(stderr string) *GitHub {
		return &GitHub{Exec: &execx.Fake{Handler: func(c execx.Cmd) (string, error) { return "", execx.Failure(c, stderr) }}}
	}
	if err := failing("gh: Label does not exist (HTTP 404)").RemoveLabel(ctx, 4, "x"); err != nil {
		t.Errorf("err = %v", err)
	}
	if err := failing("gh: Resource not accessible by integration (HTTP 403)").RemoveLabel(ctx, 4, "x"); err == nil {
		t.Error("a rejected removal must be an error")
	}
}

func TestGitHubComments(t *testing.T) {
	fake := responder(map[string]string{"gh pr view 4 --json reviews,comments": `{
		"reviews":[{"author":{"login":"amy"},"body":"please rename","submittedAt":"2026-01-02T00:00:00Z"},{"author":{"login":"amy"},"body":" ","submittedAt":"2026-01-01T00:00:00Z"}],
		"comments":[{"author":{"login":"bob"},"body":"first","createdAt":"2026-01-01T00:00:00Z"},
			{"author":{"login":"spam"},"body":"hidden","createdAt":"2026-01-03T00:00:00Z","isMinimized":true},
			{"author":{"login":"app/acme"},"body":"last","createdAt":"2026-01-04T00:00:00Z"}]}`})
	got, err := (&GitHub{Exec: fake}).Comments(ctx, 4)
	want := []model.ReviewComment{{Author: "bob", Body: "first"}, {Author: "amy", Body: "please rename"}, {Author: "acme[bot]", Body: "last"}}
	if diff := cmp.Diff(want, got); diff != "" || err != nil {
		t.Errorf("err %v\n%s", err, diff)
	}
}

func TestGitLabCommentsLeavesOutThreadsAndSystemNotes(t *testing.T) {
	fake := responder(map[string]string{"glab api --paginate projects/:id/merge_requests/6/notes": `[
		{"author":{"username":"amy"},"body":"in a thread","resolvable":true},{"body":"added 1 commit","system":true},{"author":{"username":"bob"},"body":"top level"}]`})
	got, err := (&GitLab{Exec: fake}).Comments(ctx, 6)
	if diff := cmp.Diff([]model.ReviewComment{{Author: "bob", Body: "top level"}}, got); diff != "" || err != nil {
		t.Errorf("err %v\n%s", err, diff)
	}
}

func TestGitHubCreatePR(t *testing.T) {
	fake := responder(map[string]string{"gh pr create": "https://github.com/o/r/pull/9\n"}, "gh label create")
	url, err := (&GitHub{Exec: fake}).CreatePR(ctx, PRRequest{Branch: "vteam/x", BaseBranch: "main", Title: "vteam: coder: x", Body: "body", Labels: []string{"vteam", "bot"}})
	if err != nil || url != "https://github.com/o/r/pull/9" {
		t.Fatalf("url %q err %v", url, err)
	}
	want := [][]string{
		{"gh", "label", "create", "vteam", "--color", "EDEDED"},
		{"gh", "label", "create", "bot", "--color", "EDEDED"},
		{"gh", "pr", "create", "--head", "vteam/x", "--base", "main", "--title", "vteam: coder: x", "--body", "body", "--label", "vteam,bot"},
	}
	if diff := cmp.Diff(want, fake.Args()); diff != "" {
		t.Error(diff)
	}

	fake = responder(nil, "gh pr create")
	if _, err := (&GitHub{Exec: fake}).CreatePR(ctx, PRRequest{}); err == nil {
		t.Error("expected failure")
	}
}

const glDiscussions = `[
	{"id":"D1","notes":[{"author":{"username":"amy"},"body":"rename","system":false,"resolvable":true,"resolved":false,"position":{"new_path":"a.ts","new_line":3}},
		{"author":{"username":"bot"},"body":"changed line","system":true,"resolvable":false,"resolved":false}]},
	{"id":"D2","notes":[{"author":{"username":"bob"},"body":"done already","system":false,"resolvable":true,"resolved":true}]},
	{"id":"D3","notes":[{"author":{"username":"cat"},"body":"general","system":false,"resolvable":false,"resolved":false}]}
]`

func TestGitLabOpenReviewThreads(t *testing.T) {
	fake := responder(map[string]string{"glab api": glDiscussions})
	threads, err := (&GitLab{Exec: fake}).OpenReviewThreads(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ReviewThread{{ID: "D1", Path: "a.ts", Line: 3, Comments: []model.ReviewComment{{Author: "amy", Body: "rename"}}}}
	if diff := cmp.Diff(want, threads); diff != "" {
		t.Error(diff)
	}
	if got := fake.Calls()[0].Args[2]; got != "projects/:id/merge_requests/6/discussions?per_page=100" {
		t.Errorf("path = %q", got)
	}
}

func TestGitLabDiscussionsPaginated(t *testing.T) {
	fake := responder(map[string]string{"glab api --paginate": `[{"id":"D1","notes":[{"author":{"username":"a"},"body":"p1","resolvable":true}]}][{"id":"D2","notes":[{"author":{"username":"b"},"body":"p2","resolvable":true}]}]`})
	threads, err := (&GitLab{Exec: fake}).OpenReviewThreads(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ReviewThread{
		{ID: "D1", Comments: []model.ReviewComment{{Author: "a", Body: "p1"}}},
		{ID: "D2", Comments: []model.ReviewComment{{Author: "b", Body: "p2"}}},
	}
	if diff := cmp.Diff(want, threads); diff != "" {
		t.Error(diff)
	}
}

func TestGitLabPullRequest(t *testing.T) {
	mr := func(state, mergeStatus string, conflicts bool) string {
		return `{"iid":11,"title":"T","source_branch":"vteam/x","target_branch":"develop","web_url":"https://gitlab.com/o/r/-/merge_requests/11",
			"state":"` + state + `","labels":["vteam"],"has_conflicts":` + map[bool]string{true: "true", false: "false"}[conflicts] + `,
			"merge_status":"` + mergeStatus + `","detailed_merge_status":"mergeable"}`
	}
	cases := []struct {
		name, state, mergeStatus string
		conflicts                bool
		wantState                model.PRState
		wantMergeable            model.PRMergeability
	}{
		{"open and mergeable", "opened", "can_be_merged", false, "open", "mergeable"},
		{"conflicting", "opened", "cannot_be_merged", true, "open", "conflicting"},
		{"still checking", "opened", "checking", false, "open", "unknown"},
		{"merged", "merged", "can_be_merged", false, "merged", "mergeable"},
		{"locked counts as closed", "locked", "can_be_merged", false, "closed", "mergeable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := responder(map[string]string{
				"glab api projects/:id/merge_requests/11":           mr(c.state, c.mergeStatus, c.conflicts),
				"glab api projects/:id/merge_requests/11/approvals": `{"approved":true,"approved_by":[{"user":{}}]}`,
			})
			pr, err := (&GitLab{Exec: fake}).PullRequest(ctx, "https://gitlab.com/o/r/-/merge_requests/11")
			if err != nil {
				t.Fatal(err)
			}
			want := model.PullRequestInfo{
				ReviewablePR: model.ReviewablePR{Number: 11, Title: "T", Branch: "vteam/x", URL: "https://gitlab.com/o/r/-/merge_requests/11"},
				State:        c.wantState, BaseBranch: "develop", Labels: []string{"vteam"}, Mergeable: c.wantMergeable, Review: "approved",
			}
			if diff := cmp.Diff(want, pr); diff != "" {
				t.Error(diff)
			}
		})
	}

	t.Run("rejects URLs that are not merge requests", func(t *testing.T) {
		if _, err := (&GitLab{Exec: responder(nil)}).PullRequest(ctx, "https://github.com/o/r/pull/1"); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestGitLabMutations(t *testing.T) {
	fake := responder(nil)
	gl := &GitLab{Exec: fake}
	for _, err := range []error{
		gl.ReplyToThread(ctx, 6, "D1", "renamed"),
		gl.ResolveThread(ctx, 6, "D1"),
		gl.PostComment(ctx, 6, "note"),
		gl.RemoveLabel(ctx, 6, "vteam:changes-requested"),
		gl.AddLabel(ctx, 6, "vteam:stuck"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := [][]string{
		{"glab", "api", "projects/:id/merge_requests/6/discussions/D1/notes", "-f", "body=renamed"},
		{"glab", "api", "-X", "PUT", "projects/:id/merge_requests/6/discussions/D1", "-f", "resolved=true"},
		{"glab", "mr", "note", "6", "-m", "note"},
		{"glab", "mr", "update", "6", "--unlabel", "vteam:changes-requested"},
		{"glab", "mr", "update", "6", "--label", "vteam:stuck"},
	}
	if diff := cmp.Diff(want, fake.Args()); diff != "" {
		t.Error(diff)
	}
}

func TestGitLabCreatePR(t *testing.T) {
	fake := responder(map[string]string{"glab mr create": "Creating merge request...\n!12 vteam: x (vteam/x)\n https://gitlab.com/o/r/-/merge_requests/12\n"}, "glab label create")
	url, err := (&GitLab{Exec: fake}).CreatePR(ctx, PRRequest{Branch: "vteam/x", BaseBranch: "main", Title: "t", Body: "b", Labels: []string{"vteam"}})
	if err != nil || url != "https://gitlab.com/o/r/-/merge_requests/12" {
		t.Fatalf("url %q err %v", url, err)
	}
	want := [][]string{
		{"glab", "label", "create", "vteam", "--color", "#EDEDED"},
		{"glab", "mr", "create", "--source-branch", "vteam/x", "--target-branch", "main", "--title", "t", "--description", "b", "--no-editor", "--label", "vteam"},
	}
	if diff := cmp.Diff(want, fake.Args()); diff != "" {
		t.Error(diff)
	}

	fake = responder(map[string]string{"glab mr create": "  no url here  \n"})
	if url, _ := (&GitLab{Exec: fake}).CreatePR(ctx, PRRequest{}); url != "no url here" {
		t.Errorf("url = %q", url)
	}
}

func TestErrorsPropagate(t *testing.T) {
	gh := &GitHub{Exec: responder(nil, "gh")}
	gl := &GitLab{Exec: responder(nil, "glab")}
	var execErr *execx.Error
	for name, err := range map[string]error{
		"gh pr":      second(gh.PullRequest(ctx, "u")),
		"gh threads": second(gh.OpenReviewThreads(ctx, 1)),
		"gl pr":      second(gl.PullRequest(ctx, "/merge_requests/1")),
		"gl threads": second(gl.OpenReviewThreads(ctx, 1)),
		"gl create":  second(gl.CreatePR(ctx, PRRequest{})),
	} {
		if !errors.As(err, &execErr) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	bad := &GitHub{Exec: responder(map[string]string{"gh pr view": "not json"})}
	if _, err := bad.PullRequest(ctx, "u"); err == nil || !strings.Contains(err.Error(), "parse gh pr view") {
		t.Errorf("bad JSON err = %v", err)
	}
}

func second[T any](_ T, err error) error { return err }
