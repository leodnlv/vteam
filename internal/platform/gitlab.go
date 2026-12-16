package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

type GitLab struct {
	Exec execx.Runner
	Dir  string
}

func (g *GitLab) glab(ctx context.Context, args ...string) (string, error) {
	return run(ctx, g.Exec, g.Dir, "glab", args...)
}

func (g *GitLab) mrPath(number int, rest string) string {
	return fmt.Sprintf("projects/:id/merge_requests/%d%s", number, rest)
}

func (g *GitLab) FindReviewablePR(ctx context.Context, labels []string) (*model.ReviewablePR, error) {
	path := "projects/:id/merge_requests?state=opened"
	if len(labels) > 0 {
		escaped := make([]string, len(labels))
		for i, l := range labels {
			escaped[i] = url.QueryEscape(l)
		}
		path += "&labels=" + strings.Join(escaped, ",")
	}
	out, err := g.glab(ctx, "api", path)
	if err != nil {
		return nil, err
	}
	var mrs []struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		SourceBranch string `json:"source_branch"`
		WebURL       string `json:"web_url"`
	}
	if err := decode(out, "glab merge requests", &mrs); err != nil || len(mrs) == 0 {
		return nil, err
	}
	mr := mrs[0]
	return &model.ReviewablePR{Number: mr.IID, Title: mr.Title, Branch: mr.SourceBranch, URL: mr.WebURL}, nil
}

func (g *GitLab) RepoSlug(ctx context.Context) (string, error) {
	out, err := g.glab(ctx, "api", "projects/:id")
	if err != nil {
		return "", err
	}
	var project struct {
		PathWithNamespace string `json:"path_with_namespace"`
	}
	err = decode(out, "glab project", &project)
	return project.PathWithNamespace, err
}

type glNote struct {
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
	Body       string `json:"body"`
	System     bool   `json:"system"`
	Resolvable bool   `json:"resolvable"`
	Resolved   bool   `json:"resolved"`
	Position   *struct {
		NewPath string `json:"new_path"`
		NewLine *int   `json:"new_line"`
	} `json:"position"`
	CreatedAt string `json:"created_at"`
}

type glDiscussion struct {
	ID    string   `json:"id"`
	Notes []glNote `json:"notes"`
}

func (g *GitLab) discussions(ctx context.Context, number int) ([]glDiscussion, error) {
	out, err := g.glab(ctx, "api", "--paginate", g.mrPath(number, "/discussions?per_page=100"))
	if err != nil {
		return nil, err
	}
	return decodeList[glDiscussion](out, "glab discussions")
}

func (g *GitLab) ReviewComments(ctx context.Context, number int) ([]model.ReviewComment, error) {
	discussions, err := g.discussions(ctx, number)
	if err != nil {
		return nil, err
	}
	var comments []model.ReviewComment
	for _, d := range discussions {
		for _, n := range d.Notes {
			if n.System {
				continue
			}
			c := model.ReviewComment{Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt}
			if n.Position != nil {
				c.Path, c.Line = n.Position.NewPath, firstLine(n.Position.NewLine)
			}
			comments = append(comments, c)
		}
	}
	return sortByCreated(comments), nil
}

var mrNumber = regexp.MustCompile(`/merge_requests/(\d+)`)

func (g *GitLab) PullRequest(ctx context.Context, mrURL string) (model.PullRequestInfo, error) {
	m := mrNumber.FindStringSubmatch(mrURL)
	if m == nil {
		return model.PullRequestInfo{}, fmt.Errorf("not a GitLab merge request URL: %s", mrURL)
	}
	number, _ := strconv.Atoi(m[1])
	out, err := g.glab(ctx, "api", g.mrPath(number, ""))
	if err != nil {
		return model.PullRequestInfo{}, err
	}
	var mr struct {
		IID                 int      `json:"iid"`
		Title               string   `json:"title"`
		SourceBranch        string   `json:"source_branch"`
		TargetBranch        string   `json:"target_branch"`
		WebURL              string   `json:"web_url"`
		State               string   `json:"state"`
		Labels              []string `json:"labels"`
		HasConflicts        bool     `json:"has_conflicts"`
		MergeStatus         string   `json:"merge_status"`
		DetailedMergeStatus string   `json:"detailed_merge_status"`
	}
	if err := decode(out, "glab merge request", &mr); err != nil {
		return model.PullRequestInfo{}, err
	}
	out, err = g.glab(ctx, "api", g.mrPath(number, "/approvals"))
	if err != nil {
		return model.PullRequestInfo{}, err
	}
	var approvals Approvals
	if err := decode(out, "glab approvals", &approvals); err != nil {
		return model.PullRequestInfo{}, err
	}
	state := model.PRClosed
	switch mr.State {
	case "opened":
		state = model.PROpen
	case "merged":
		state = model.PRMerged
	}
	labels := mr.Labels
	if labels == nil {
		labels = []string{}
	}
	return model.PullRequestInfo{
		ReviewablePR: model.ReviewablePR{Number: mr.IID, Title: mr.Title, Branch: mr.SourceBranch, URL: mr.WebURL},
		State:        state,
		BaseBranch:   mr.TargetBranch,
		Labels:       labels,
		Mergeable:    gitLabMergeability(mr.HasConflicts, mr.MergeStatus),
		Review:       GitLabReviewStatus(mr.DetailedMergeStatus, approvals),
	}, nil
}

func gitLabMergeability(hasConflicts bool, mergeStatus string) model.PRMergeability {
	if hasConflicts {
		return model.Conflicting
	}
	if slices.Contains([]string{"unchecked", "checking", "cannot_be_merged_recheck"}, mergeStatus) {
		return model.MergeabilityUnknown
	}
	return model.Mergeable
}

type Approvals struct {
	Approved   bool  `json:"approved"`
	ApprovedBy []any `json:"approved_by"`
}

func GitLabReviewStatus(detailedMergeStatus string, a Approvals) model.PRReviewStatus {
	switch {
	case detailedMergeStatus == "requested_changes":
		return model.ReviewChangesRequested
	case len(a.ApprovedBy) > 0 && a.Approved:
		return model.ReviewApproved
	case a.Approved:
		return model.ReviewNone
	}
	return model.ReviewRequired
}

func (g *GitLab) OpenReviewThreads(ctx context.Context, number int) ([]model.ReviewThread, error) {
	discussions, err := g.discussions(ctx, number)
	if err != nil {
		return nil, err
	}
	threads := []model.ReviewThread{}
	for _, d := range discussions {
		open := slices.ContainsFunc(d.Notes, func(n glNote) bool { return n.Resolvable && !n.Resolved })
		if !open {
			continue
		}
		thread := model.ReviewThread{ID: d.ID}
		if p := d.Notes[0].Position; p != nil {
			thread.Path, thread.Line = p.NewPath, firstLine(p.NewLine)
		}
		for _, n := range d.Notes {
			if !n.System {
				thread.Comments = append(thread.Comments, model.ReviewComment{Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt})
			}
		}
		threads = append(threads, thread)
	}
	return threads, nil
}

func (g *GitLab) ReplyToThread(ctx context.Context, number int, threadID, body string) error {
	_, err := g.glab(ctx, "api", g.mrPath(number, "/discussions/"+threadID+"/notes"), "-f", "body="+body)
	return err
}

func (g *GitLab) ResolveThread(ctx context.Context, number int, threadID string) error {
	_, err := g.glab(ctx, "api", "-X", "PUT", g.mrPath(number, "/discussions/"+threadID), "-f", "resolved=true")
	return err
}

func (g *GitLab) PostComment(ctx context.Context, number int, body string) error {
	_, err := g.glab(ctx, "mr", "note", strconv.Itoa(number), "-m", body)
	return err
}

func (g *GitLab) RemoveLabel(ctx context.Context, number int, label string) error {
	_, err := g.glab(ctx, "mr", "update", strconv.Itoa(number), "--unlabel", label)
	return err
}

var urlPattern = regexp.MustCompile(`https?://\S+`)

func (g *GitLab) CreatePR(ctx context.Context, req PRRequest) (string, error) {
	args := []string{"mr", "create", "--source-branch", req.Branch, "--target-branch", req.BaseBranch,
		"--title", req.Title, "--description", req.Body, "--no-editor"}
	for _, l := range req.Labels {
		// Fails when the label exists, which is fine.
		_, _ = g.glab(ctx, "label", "create", l, "--color", "#EDEDED")
		args = append(args, "--label", l)
	}
	out, err := g.glab(ctx, args...)
	if err != nil {
		return "", err
	}
	if u := urlPattern.FindString(out); u != "" {
		return u, nil
	}
	return strings.TrimSpace(out), nil
}

func (g *GitLab) OpenPRs(ctx context.Context) ([]model.OpenPR, error) {
	out, err := g.glab(ctx, "api", "--paginate", "projects/:id/merge_requests?state=opened&per_page=100")
	if err != nil {
		return nil, err
	}
	mrs, err := decodeList[struct {
		IID         int    `json:"iid"`
		Title       string `json:"title"`
		WebURL      string `json:"web_url"`
		Description string `json:"description"`
		Author      struct {
			Username string `json:"username"`
		} `json:"author"`
		SourceBranch    string   `json:"source_branch"`
		TargetBranch    string   `json:"target_branch"`
		SHA             string   `json:"sha"`
		Draft           bool     `json:"draft"`
		WorkInProgress  bool     `json:"work_in_progress"`
		Labels          []string `json:"labels"`
		SourceProjectID int      `json:"source_project_id"`
		TargetProjectID int      `json:"target_project_id"`
		CreatedAt       string   `json:"created_at"`
	}](out, "glab merge requests")
	if err != nil {
		return nil, err
	}
	prs := make([]model.OpenPR, len(mrs))
	for i, mr := range mrs {
		prs[i] = model.OpenPR{
			ReviewablePR: model.ReviewablePR{Number: mr.IID, Title: mr.Title, Branch: mr.SourceBranch, URL: mr.WebURL},
			Author:       mr.Author.Username, Body: mr.Description, BaseBranch: mr.TargetBranch, HeadSHA: mr.SHA,
			Draft: mr.Draft || mr.WorkInProgress, Labels: mr.Labels, Fork: mr.SourceProjectID != mr.TargetProjectID,
			CreatedAt: mr.CreatedAt,
		}
	}
	return prs, nil
}

func (g *GitLab) CurrentLogin(ctx context.Context) (string, error) {
	out, err := g.glab(ctx, "api", "user")
	if err != nil {
		return "", err
	}
	var user struct {
		Username string `json:"username"`
	}
	if err := decode(out, "glab user", &user); err != nil {
		return "", err
	}
	return user.Username, nil
}

func (g *GitLab) ReviewBodies(ctx context.Context, number int) ([]model.ReviewBody, error) {
	out, err := g.glab(ctx, "api", "--paginate", g.mrPath(number, "/notes?per_page=100&sort=asc&order_by=created_at"))
	if err != nil {
		return nil, err
	}
	notes, err := decodeList[glNote](out, "glab notes")
	if err != nil {
		return nil, err
	}
	var bodies []model.ReviewBody
	for _, n := range notes {
		if !n.System {
			bodies = append(bodies, model.ReviewBody{Author: n.Author.Username, Body: n.Body})
		}
	}
	return bodies, nil
}

func (g *GitLab) PRDiff(ctx context.Context, pr model.OpenPR) (model.PRDiff, error) {
	out, err := g.glab(ctx, "api", g.mrPath(pr.Number, ""))
	if err != nil {
		return model.PRDiff{}, err
	}
	var mr struct {
		DiffRefs struct {
			BaseSHA  string `json:"base_sha"`
			StartSHA string `json:"start_sha"`
			HeadSHA  string `json:"head_sha"`
		} `json:"diff_refs"`
	}
	if err := decode(out, "glab merge request", &mr); err != nil {
		return model.PRDiff{}, err
	}
	out, err = g.glab(ctx, "api", "--paginate", g.mrPath(pr.Number, "/diffs?per_page=100"))
	if err != nil {
		return model.PRDiff{}, err
	}
	files, err := decodeList[struct {
		OldPath     string `json:"old_path"`
		NewPath     string `json:"new_path"`
		Diff        string `json:"diff"`
		NewFile     bool   `json:"new_file"`
		DeletedFile bool   `json:"deleted_file"`
	}](out, "glab merge request diffs")
	if err != nil {
		return model.PRDiff{}, err
	}
	var patch strings.Builder
	for _, f := range files {
		from, to := "a/"+f.OldPath, "b/"+f.NewPath
		if f.NewFile {
			from = "/dev/null"
		}
		if f.DeletedFile {
			to = "/dev/null"
		}
		fmt.Fprintf(&patch, "diff --git a/%s b/%s\n--- %s\n+++ %s\n%s", f.OldPath, f.NewPath, from, to, f.Diff)
		if f.Diff != "" && !strings.HasSuffix(f.Diff, "\n") {
			patch.WriteString("\n")
		}
	}
	refs := model.DiffRefs{Base: mr.DiffRefs.BaseSHA, Start: mr.DiffRefs.StartSHA, Head: mr.DiffRefs.HeadSHA}
	if refs.Head == "" {
		refs.Head = pr.HeadSHA
	}
	return model.PRDiff{Refs: refs, Patch: patch.String()}, nil
}

// PostReview posts the review text as a note, then each inline comment as its own diff discussion, because GitLab
// has no single call for both. An approval goes first, guarded by the head SHA, so a rejected approval posts nothing.
func (g *GitLab) PostReview(ctx context.Context, number int, refs model.DiffRefs, review model.CodeReview) ([]int, error) {
	if review.Approve {
		if err := g.approve(ctx, number, refs.Head); err != nil {
			return nil, err
		}
	}
	if _, err := g.glab(ctx, "api", g.mrPath(number, "/notes"), "-f", "body="+review.Body); err != nil {
		return nil, err
	}
	var failed []int
	for i, c := range review.Comments {
		position := map[string]any{
			"position_type": "text", "base_sha": refs.Base, "start_sha": refs.Start, "head_sha": refs.Head,
			"old_path": c.OldPath, "new_path": c.Path, "new_line": c.Line,
		}
		if c.OldLine > 0 {
			position["old_line"] = c.OldLine
		}
		payload, err := json.Marshal(map[string]any{"body": c.Body, "position": position})
		if err == nil {
			_, err = g.Exec.Run(ctx, execx.Cmd{Name: "glab", Dir: g.Dir, Stdin: string(payload), Args: []string{
				"api", "-X", "POST", g.mrPath(number, "/discussions"), "-H", "Content-Type: application/json", "--input", "-"}})
		}
		if err != nil {
			failed = append(failed, i)
		}
	}
	return failed, nil
}

func (g *GitLab) hasApproved(ctx context.Context, number int) (bool, error) {
	out, err := g.glab(ctx, "api", g.mrPath(number, "/approvals"))
	if err != nil {
		return false, err
	}
	var approvals struct {
		UserHasApproved bool `json:"user_has_approved"`
	}
	err = decode(out, "glab merge request approvals", &approvals)
	return approvals.UserHasApproved, err
}

// approve approves the merge request at sha. An approval the account already gave is kept, because GitLab rejects
// approving twice.
func (g *GitLab) approve(ctx context.Context, number int, sha string) error {
	approved, err := g.hasApproved(ctx, number)
	if err != nil || approved {
		return err
	}
	_, err = g.glab(ctx, "api", "-X", "POST", g.mrPath(number, "/approve"), "-f", "sha="+sha)
	return err
}

func (g *GitLab) WithdrawApproval(ctx context.Context, number int, _ string, _ func(author, body string) bool) error {
	approved, err := g.hasApproved(ctx, number)
	if err != nil || !approved {
		return err
	}
	_, err = g.glab(ctx, "api", "-X", "POST", g.mrPath(number, "/unapprove"))
	return err
}
