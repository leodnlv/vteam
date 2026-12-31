package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

type GitHub struct {
	Exec execx.Runner
	Dir  string
}

func (g *GitHub) gh(ctx context.Context, args ...string) (string, error) {
	return run(ctx, g.Exec, g.Dir, "gh", args...)
}

func (g *GitHub) repoSlug(ctx context.Context) (string, error) {
	out, err := g.gh(ctx, "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	return strings.TrimSpace(out), err
}

type ghAuthor struct {
	Login string `json:"login"`
}

// name is the author's GitHub login. gh prints a GitHub App's bot as "app/<slug>"; GitHub itself calls it "<slug>[bot]".
func (a ghAuthor) name() string {
	if slug, ok := strings.CutPrefix(a.Login, "app/"); ok {
		return slug + "[bot]"
	}
	return a.Login
}

func firstLine(lines ...*int) int {
	for _, l := range lines {
		if l != nil {
			return *l
		}
	}
	return 0
}

func (g *GitHub) PullRequest(ctx context.Context, url string) (model.PullRequestInfo, error) {
	out, err := g.gh(ctx, "pr", "view", url, "--json",
		"number,title,headRefName,baseRefName,url,state,labels,mergeable,reviewDecision,latestReviews")
	if err != nil {
		return model.PullRequestInfo{}, err
	}
	var pr struct {
		Number         int                      `json:"number"`
		Title          string                   `json:"title"`
		HeadRefName    string                   `json:"headRefName"`
		BaseRefName    string                   `json:"baseRefName"`
		URL            string                   `json:"url"`
		State          string                   `json:"state"`
		Labels         []struct{ Name string }  `json:"labels"`
		Mergeable      string                   `json:"mergeable"`
		ReviewDecision string                   `json:"reviewDecision"`
		LatestReviews  []struct{ State string } `json:"latestReviews"`
	}
	if err := decode(out, "gh pr view", &pr); err != nil {
		return model.PullRequestInfo{}, err
	}
	labels := make([]string, len(pr.Labels))
	for i, l := range pr.Labels {
		labels[i] = l.Name
	}
	states := make([]string, len(pr.LatestReviews))
	for i, r := range pr.LatestReviews {
		states[i] = r.State
	}
	return model.PullRequestInfo{
		ReviewablePR: model.ReviewablePR{Number: pr.Number, Title: pr.Title, Branch: pr.HeadRefName, URL: pr.URL},
		State:        model.PRState(strings.ToLower(pr.State)),
		BaseBranch:   pr.BaseRefName,
		Labels:       labels,
		Mergeable:    model.PRMergeability(strings.ToLower(pr.Mergeable)),
		Review:       GitHubReviewStatus(pr.ReviewDecision, states),
	}, nil
}

// GitHubReviewStatus uses reviewDecision when the base branch requires reviews, and otherwise
// falls back to each reviewer's latest review, since reviewDecision is then empty.
func GitHubReviewStatus(decision string, latestReviewStates []string) model.PRReviewStatus {
	if decision != "" {
		return model.PRReviewStatus(strings.ToLower(decision))
	}
	switch {
	case slices.Contains(latestReviewStates, "CHANGES_REQUESTED"):
		return model.ReviewChangesRequested
	case slices.Contains(latestReviewStates, "APPROVED"):
		return model.ReviewApproved
	}
	return model.ReviewNone
}

const reviewThreadsQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          isResolved
          path
          line
          originalLine
          comments(first: 100) {
            nodes { author { login } body }
          }
        }
      }
    }
  }
}`

type gqlVar struct {
	key   string
	value string
	raw   bool
}

func (g *GitHub) graphQL(ctx context.Context, query string, vars ...gqlVar) (string, error) {
	args := []string{"api", "graphql", "-f", "query=" + query}
	for _, v := range vars {
		flag := "-f"
		if v.raw {
			flag = "-F"
		}
		args = append(args, flag, v.key+"="+v.value)
	}
	return g.gh(ctx, args...)
}

func (g *GitHub) OpenReviewThreads(ctx context.Context, number int) ([]model.ReviewThread, error) {
	slug, err := g.repoSlug(ctx)
	if err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(slug, "/")
	type threadNode struct {
		ID           string `json:"id"`
		IsResolved   bool   `json:"isResolved"`
		Path         string `json:"path"`
		Line         *int   `json:"line"`
		OriginalLine *int   `json:"originalLine"`
		Comments     struct {
			Nodes []struct {
				Author *ghAuthor `json:"author"`
				Body   string    `json:"body"`
			} `json:"nodes"`
		} `json:"comments"`
	}
	var nodes []threadNode
	cursor := ""
	for {
		vars := []gqlVar{{key: "owner", value: owner}, {key: "name", value: name}, {key: "number", value: strconv.Itoa(number), raw: true}}
		if cursor != "" {
			vars = append(vars, gqlVar{key: "after", value: cursor})
		}
		out, err := g.graphQL(ctx, reviewThreadsQuery, vars...)
		if err != nil {
			return nil, err
		}
		var data struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []threadNode `json:"nodes"`
						} `json:"reviewThreads"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := decode(out, "review threads", &data); err != nil {
			return nil, err
		}
		page := data.Data.Repository.PullRequest.ReviewThreads
		nodes = append(nodes, page.Nodes...)
		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" {
			break
		}
		cursor = page.PageInfo.EndCursor
	}
	threads := []model.ReviewThread{}
	for _, n := range nodes {
		if n.IsResolved {
			continue
		}
		thread := model.ReviewThread{ID: n.ID, Path: n.Path, Line: firstLine(n.Line, n.OriginalLine)}
		for _, c := range n.Comments.Nodes {
			author := "ghost"
			if c.Author != nil {
				author = c.Author.Login
			}
			thread.Comments = append(thread.Comments, model.ReviewComment{Author: author, Body: c.Body})
		}
		threads = append(threads, thread)
	}
	return threads, nil
}

func (g *GitHub) ReplyToThread(ctx context.Context, _ int, threadID, body string) error {
	_, err := g.graphQL(ctx, `mutation($id: ID!, $body: String!) {
  addPullRequestReviewThreadReply(input: { pullRequestReviewThreadId: $id, body: $body }) { comment { id } }
}`, gqlVar{key: "id", value: threadID}, gqlVar{key: "body", value: body})
	return err
}

func (g *GitHub) ResolveThread(ctx context.Context, _ int, threadID string) error {
	_, err := g.graphQL(ctx, `mutation($id: ID!) {
  resolveReviewThread(input: { threadId: $id }) { thread { isResolved } }
}`, gqlVar{key: "id", value: threadID})
	return err
}

func (g *GitHub) PostComment(ctx context.Context, number int, body string) error {
	_, err := g.gh(ctx, "pr", "comment", strconv.Itoa(number), "--body", body)
	return err
}

func (g *GitHub) Comments(ctx context.Context, number int) ([]model.ReviewComment, error) {
	out, err := g.gh(ctx, "pr", "view", strconv.Itoa(number), "--json", "reviews,comments")
	if err != nil {
		return nil, err
	}
	var pr struct {
		Reviews []struct {
			Author      ghAuthor `json:"author"`
			Body        string   `json:"body"`
			SubmittedAt string   `json:"submittedAt"`
		} `json:"reviews"`
		Comments []struct {
			Author      ghAuthor `json:"author"`
			Body        string   `json:"body"`
			CreatedAt   string   `json:"createdAt"`
			IsMinimized bool     `json:"isMinimized"`
		} `json:"comments"`
	}
	if err := decode(out, "gh pr view", &pr); err != nil {
		return nil, err
	}
	type dated struct {
		at string
		model.ReviewComment
	}
	var all []dated
	for _, r := range pr.Reviews {
		all = append(all, dated{r.SubmittedAt, model.ReviewComment{Author: r.Author.name(), Body: r.Body}})
	}
	for _, c := range pr.Comments {
		if !c.IsMinimized {
			all = append(all, dated{c.CreatedAt, model.ReviewComment{Author: c.Author.name(), Body: c.Body}})
		}
	}
	slices.SortStableFunc(all, func(a, b dated) int { return strings.Compare(a.at, b.at) })
	var comments []model.ReviewComment
	for _, c := range all {
		if strings.TrimSpace(c.Body) != "" {
			comments = append(comments, c.ReviewComment)
		}
	}
	return comments, nil
}

// AddLabel and RemoveLabel use the REST API, because gh pr edit reads more of the PR than a GitHub App may be allowed to.
func (g *GitHub) AddLabel(ctx context.Context, number int, label string) error {
	_, err := g.gh(ctx, "api", "-X", "POST", fmt.Sprintf("repos/{owner}/{repo}/issues/%d/labels", number), "-f", "labels[]="+label)
	return err
}

func (g *GitHub) RemoveLabel(ctx context.Context, number int, label string) error {
	_, err := g.gh(ctx, "api", "-X", "DELETE", fmt.Sprintf("repos/{owner}/{repo}/issues/%d/labels/%s", number, url.PathEscape(label)))
	var execErr *execx.Error
	if errors.As(err, &execErr) && strings.Contains(execErr.Output(), "Label does not exist") {
		return nil
	}
	return err
}

func (g *GitHub) CreatePR(ctx context.Context, req PRRequest) (string, error) {
	args := []string{"pr", "create", "--head", req.Branch, "--base", req.BaseBranch, "--title", req.Title, "--body", req.Body}
	if len(req.Labels) > 0 {
		for _, l := range req.Labels {
			// Fails when the label exists, which is fine.
			_, _ = g.gh(ctx, "label", "create", l, "--color", "EDEDED")
		}
		args = append(args, "--label", strings.Join(req.Labels, ","))
	}
	out, err := g.gh(ctx, args...)
	return strings.TrimSpace(out), err
}

func (g *GitHub) OpenPRs(ctx context.Context) ([]model.OpenPR, error) {
	out, err := g.gh(ctx, "pr", "list", "--state", "open", "--limit", "200", "--json",
		"number,title,url,author,body,headRefName,headRefOid,baseRefName,isDraft,labels,isCrossRepository,createdAt,mergeable")
	if err != nil {
		return nil, err
	}
	var items []struct {
		Number            int                     `json:"number"`
		Title             string                  `json:"title"`
		URL               string                  `json:"url"`
		Author            ghAuthor                `json:"author"`
		Body              string                  `json:"body"`
		HeadRefName       string                  `json:"headRefName"`
		HeadRefOid        string                  `json:"headRefOid"`
		BaseRefName       string                  `json:"baseRefName"`
		IsDraft           bool                    `json:"isDraft"`
		Labels            []struct{ Name string } `json:"labels"`
		IsCrossRepository bool                    `json:"isCrossRepository"`
		CreatedAt         string                  `json:"createdAt"`
		Mergeable         string                  `json:"mergeable"`
	}
	if err := decode(out, "gh pr list", &items); err != nil {
		return nil, err
	}
	prs := make([]model.OpenPR, len(items))
	for i, it := range items {
		labels := make([]string, len(it.Labels))
		for j, l := range it.Labels {
			labels[j] = l.Name
		}
		prs[i] = model.OpenPR{
			ReviewablePR: model.ReviewablePR{Number: it.Number, Title: it.Title, Branch: it.HeadRefName, URL: it.URL},
			Author:       it.Author.name(), Body: it.Body, BaseBranch: it.BaseRefName, HeadSHA: it.HeadRefOid,
			Draft: it.IsDraft, Labels: labels, Fork: it.IsCrossRepository, CreatedAt: it.CreatedAt,
			Mergeable: model.PRMergeability(strings.ToLower(it.Mergeable)),
		}
	}
	return prs, nil
}

type ghReview struct {
	ID    int64  `json:"id"`
	State string `json:"state"`
	Body  string `json:"body"`
	User  struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (g *GitHub) reviews(ctx context.Context, number int) ([]ghReview, error) {
	out, err := g.gh(ctx, "api", "--paginate", fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/reviews?per_page=100", number))
	if err != nil {
		return nil, err
	}
	return decodeList[ghReview](out, "gh api pull reviews")
}

func (g *GitHub) ReviewBodies(ctx context.Context, number int) ([]model.ReviewBody, error) {
	reviews, err := g.reviews(ctx, number)
	if err != nil {
		return nil, err
	}
	bodies := make([]model.ReviewBody, len(reviews))
	for i, r := range reviews {
		bodies[i] = model.ReviewBody{Author: r.User.Login, Body: r.Body}
	}
	return bodies, nil
}

func (g *GitHub) CurrentLogin(ctx context.Context) (string, error) {
	out, err := g.gh(ctx, "api", "user", "--jq", ".login")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

const allowEscapes = "--allow-escape-sequences"

func (g *GitHub) PRDiff(ctx context.Context, pr model.OpenPR) (model.PRDiff, error) {
	args := []string{"pr", "diff", strconv.Itoa(pr.Number), "--color", "never"}
	out, err := g.gh(ctx, args...)
	// Only a gh that refuses to print escape sequences knows the flag, so it cannot be passed up front.
	var refused *execx.Error
	if errors.As(err, &refused) && strings.Contains(refused.Stderr, allowEscapes) {
		out, err = g.gh(ctx, append(args, allowEscapes)...)
	}
	if err != nil {
		return model.PRDiff{}, err
	}
	return model.PRDiff{Refs: model.DiffRefs{Head: pr.HeadSHA}, Patch: out}, nil
}

func (g *GitHub) PostReview(ctx context.Context, number int, refs model.DiffRefs, review model.CodeReview) ([]int, error) {
	type comment struct {
		Path string `json:"path"`
		Line int    `json:"line"`
		Side string `json:"side"`
		Body string `json:"body"`
	}
	comments := make([]comment, len(review.Comments))
	for i, c := range review.Comments {
		comments[i] = comment{Path: c.Path, Line: c.Line, Side: "RIGHT", Body: c.Body}
	}
	event := "COMMENT"
	if review.Approve {
		event = "APPROVE"
	}
	payload, err := json.Marshal(map[string]any{"commit_id": refs.Head, "body": review.Body, "event": event, "comments": comments})
	if err != nil {
		return nil, err
	}
	_, err = g.Exec.Run(ctx, execx.Cmd{Name: "gh", Dir: g.Dir, Stdin: string(payload), Args: []string{
		"api", "-X", "POST", fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/reviews", number), "-H", "Content-Type: application/json", "--input", "-"}})
	return nil, err
}

func (g *GitHub) WithdrawApproval(ctx context.Context, number int, message string, mine func(author, body string) bool) error {
	reviews, err := g.reviews(ctx, number)
	if err != nil {
		return err
	}
	for _, r := range reviews {
		if r.State != "APPROVED" || !mine(r.User.Login, r.Body) {
			continue
		}
		if _, err := g.gh(ctx, "api", "-X", "PUT", fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/reviews/%d/dismissals", number, r.ID),
			"-f", "message="+message, "-f", "event=DISMISS"); err != nil {
			return err
		}
	}
	return nil
}
