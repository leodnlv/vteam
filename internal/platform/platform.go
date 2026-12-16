// Package platform talks to GitHub (gh) and GitLab (glab) about pull requests.
package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

type PRRequest struct {
	Branch     string
	BaseBranch string
	Title      string
	Body       string
	Labels     []string
}

type Platform interface {
	// FindReviewablePR returns the first open PR with all labels, or nil when there is none.
	FindReviewablePR(ctx context.Context, labels []string) (*model.ReviewablePR, error)
	ReviewComments(ctx context.Context, number int) ([]model.ReviewComment, error)
	RepoSlug(ctx context.Context) (string, error)
	PullRequest(ctx context.Context, url string) (model.PullRequestInfo, error)
	// OpenReviewThreads returns the unresolved review threads; resolved threads and top-level comments are left out.
	OpenReviewThreads(ctx context.Context, number int) ([]model.ReviewThread, error)
	ReplyToThread(ctx context.Context, number int, threadID, body string) error
	ResolveThread(ctx context.Context, number int, threadID string) error
	PostComment(ctx context.Context, number int, body string) error
	RemoveLabel(ctx context.Context, number int, label string) error
	CreatePR(ctx context.Context, req PRRequest) (string, error)
	// OpenPRs lists every open pull request, for code review agents to pick from.
	OpenPRs(ctx context.Context) ([]model.OpenPR, error)
	// ReviewBodies returns the PR's reviews (GitHub) or notes (GitLab) with their authors, oldest first.
	ReviewBodies(ctx context.Context, number int) ([]model.ReviewBody, error)
	// CurrentLogin returns the login of the account the platform CLI acts as, which is the author of the reviews it posts.
	CurrentLogin(ctx context.Context) (string, error)
	// PRDiff returns the PR's diff as the platform shows it and the commits a review comment is anchored to.
	PRDiff(ctx context.Context, pr model.OpenPR) (model.PRDiff, error)
	// PostReview posts a review, which approves refs.Head when review.Approve is set and is a comment otherwise. An
	// error means no review text was posted; failed are the indexes of inline comments the platform rejected after it
	// went up.
	PostReview(ctx context.Context, number int, refs model.DiffRefs, review model.CodeReview) (failed []int, err error)
	// WithdrawApproval takes back the account's approval of the PR. On GitHub it dismisses the approving reviews whose
	// author and body mine accepts, with message; GitLab has one approval per user and ignores both.
	WithdrawApproval(ctx context.Context, number int, message string, mine func(author, body string) bool) error
}

// New returns the client for p, or one that detects the platform from the origin remote when p is empty.
func New(p model.Platform, dir string) Platform {
	return NewWith(p, execx.OS{}, dir)
}

// NewWith is New with the runner gh, glab, and git run through.
func NewWith(p model.Platform, r execx.Runner, dir string) Platform {
	if p == "" {
		return &auto{exec: r, dir: dir}
	}
	return forPlatform(p, r, dir)
}

func forPlatform(p model.Platform, r execx.Runner, dir string) Platform {
	if p == model.GitLab {
		return &GitLab{Exec: r, Dir: dir}
	}
	return &GitHub{Exec: r, Dir: dir}
}

func run(ctx context.Context, r execx.Runner, dir, name string, args ...string) (string, error) {
	return r.Run(ctx, execx.Cmd{Name: name, Args: args, Dir: dir})
}

func decode(out, what string, v any) error {
	out = strings.TrimSpace(out)
	if out == "" {
		out = "null"
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("parse %s: %w", what, err)
	}
	return nil
}

// decodeList decodes one JSON array or several in a row, which is what paginated gh and glab api calls print.
func decodeList[T any](out, what string) ([]T, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var all []T
	for dec.More() {
		var page []T
		if err := dec.Decode(&page); err != nil {
			return nil, fmt.Errorf("parse %s: %w", what, err)
		}
		all = append(all, page...)
	}
	return all, nil
}

func sortByCreated(comments []model.ReviewComment) []model.ReviewComment {
	slices.SortStableFunc(comments, func(a, b model.ReviewComment) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	return comments
}
