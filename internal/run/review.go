package run

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/review"
)

// codeReview is someone else's PR to review.
type codeReview struct{ pr *model.CodeReviewContext }

func (w codeReview) checkout(string) checkout {
	return checkout{prBranch: w.pr.PR.Branch, dirPrefix: "review"}
}

func (codeReview) prepare(*runner) error { return nil }

func (w codeReview) context() workContext {
	pr := w.pr.PR
	return workContext{
		codeReview: w.pr,
		reviewedPR: &pr.ReviewablePR,
		logHeading: fmt.Sprintf("reviewed #%d %q by @%s", pr.Number, pr.Title, pr.Author),
	}
}

func (w codeReview) check(out model.AgentOutput) error { return misplacedComments(w.pr, out) }

func (w codeReview) apply(r *runner, out model.AgentOutput) (applied, error) {
	return applied{}, r.postReview(w.pr, out)
}

// reviewerLogin is the login the agent's reviews are posted under: its identity's bot or token user, else the
// platform CLI's own account. Only reviews by it count as the agent's earlier reviews.
func (r *runner) reviewerLogin() (string, error) {
	if r.Identity != nil {
		login, err := r.Identity.Login(r.ctx)
		if err != nil {
			return "", fmt.Errorf("identity %q: %w", r.agent.Identity, err)
		}
		if fields := strings.Fields(login); len(fields) > 0 {
			return fields[0], nil
		}
	}
	login, err := r.Platform(r.ctx).CurrentLogin(r.ctx)
	if err != nil {
		return "", fmt.Errorf("look up the reviewing account: %w", err)
	}
	if login == "" {
		return "", errors.New("look up the reviewing account: the platform returned no login")
	}
	return login, nil
}

// ownBodies keeps the review texts written by login. The marker is plain text anyone can post, so a marker from
// another account must not mark a PR as reviewed.
func ownBodies(bodies []model.ReviewBody, login string) []string {
	var own []string
	for _, b := range bodies {
		if strings.EqualFold(b.Author, login) {
			own = append(own, b.Body)
		}
	}
	return own
}

// pickPRToReview returns the oldest open PR the agent's reviewFilter accepts whose head it has not reviewed yet,
// or nil when there is none. Earlier reviews are found by the marker they end with, so the platform is the record.
func (r *runner) pickPRToReview() (*model.CodeReviewContext, error) {
	open, err := r.Platform(r.ctx).OpenPRs(r.ctx)
	if err != nil {
		return nil, err
	}
	candidates := review.Candidates(open, r.agent.ReviewFilter)
	var login string
	if len(candidates) > 0 {
		if login, err = r.reviewerLogin(); err != nil {
			return nil, err
		}
	}
	var failures []error
	skip := func(pr model.OpenPR, err error) error {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		r.Log.Warn(fmt.Sprintf("skipping PR #%d: %v", pr.Number, err))
		failures = append(failures, fmt.Errorf("PR #%d: %w", pr.Number, err))
		return nil
	}
	for _, pr := range candidates {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		bodies, err := r.Platform(r.ctx).ReviewBodies(r.ctx, pr.Number)
		if err != nil {
			if stop := skip(pr, err); stop != nil {
				return nil, stop
			}
			continue
		}
		reviewed := review.Reviewed(ownBodies(bodies, login), r.agent.Name)
		head := strings.ToLower(pr.HeadSHA)
		if slices.ContainsFunc(reviewed, func(rec review.Record) bool { return rec.SHA == head }) {
			continue
		}
		diff, err := r.Platform(r.ctx).PRDiff(r.ctx, pr)
		if err != nil {
			if stop := skip(pr, err); stop != nil {
				return nil, stop
			}
			continue
		}
		threads, err := r.Platform(r.ctx).OpenReviewThreads(r.ctx, pr.Number)
		if err != nil {
			if stop := skip(pr, err); stop != nil {
				return nil, stop
			}
			continue
		}
		cr := &model.CodeReviewContext{PR: pr, Refs: diff.Refs, Patch: diff.Patch, Threads: threads}
		picked := fmt.Sprintf("picked PR #%d by %s: %s", pr.Number, pr.Author, pr.Title)
		if n := len(reviewed); n > 0 {
			cr.PreviousSHA, cr.PreviousApproved = reviewed[n-1].SHA, reviewed[n-1].Approved
			picked += ", re-review since " + short(cr.PreviousSHA)
			if cr.PreviousApproved {
				picked += " (approved)"
			}
		}
		r.Log.Step(picked)
		r.Log.Field("PR", pr.URL)
		r.Log.Field("head", short(diff.Refs.Head))
		return cr, nil
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("no pull request could be prepared for review: %w", errors.Join(failures...))
	}
	r.Log.Step(fmt.Sprintf("no pull requests to review (%d open, %d match the filter, all reviewed at their head)", len(open), len(candidates)))
	return nil, nil
}

// postReview posts the agent's review. It approves the head only when the agent has approve: true, its verdict is
// approve, and it completed the review; otherwise it is a comment. A comment on a line outside the diff moves to the
// nearest diff line of its file; only comments on files outside the diff go into the review body. If the platform
// rejects the review, it is posted again with every comment in the body, then without the approval. A review that does
// not approve withdraws the approval of the agent's previous review. Nothing is posted for a blocked or failed run, so
// the PR is picked again next run.
func (r *runner) postReview(cr *model.CodeReviewContext, out model.AgentOutput) error {
	number := cr.PR.Number
	if out.Status == model.OutputBlocked || out.Status == model.OutputFailed {
		r.Log.Warn("no review posted, the PR is picked again next run")
		return nil
	}
	if out.Content == nil || out.Content.Type != model.ContentReview {
		r.Log.Warn("the agent returned no review, nothing posted")
		return nil
	}
	body := out.Content.Review
	diff := review.ParseDiff(cr.Patch)
	var inline []model.InlineComment
	var anchored, outside []model.ReviewLineComment
	moved := 0
	for _, c := range body.Comments {
		ic, exact, ok := diff.Place(c)
		if !ok {
			outside = append(outside, c)
			continue
		}
		text := c.Body
		if !exact {
			moved++
			text = fmt.Sprintf("**Line %d:** %s", c.Line, strings.TrimSpace(c.Body))
		}
		ic.Body = review.CommentBody(r.agent.Name, text)
		inline = append(inline, ic)
		anchored = append(anchored, c)
	}
	approve := r.agent.Approve && body.Approve && out.Status == model.OutputCompleted
	if r.agent.Approve && body.Approve && !approve {
		r.Log.Warn("the agent approved a partial review, posting it as a comment")
	}

	type attempt struct{ approve, fold bool }
	attempts := []attempt{{approve, false}}
	if len(inline) > 0 {
		attempts = append(attempts, attempt{approve, true})
	}
	if approve {
		attempts = append(attempts, attempt{false, false})
		if len(inline) > 0 {
			attempts = append(attempts, attempt{false, true})
		}
	}
	var (
		failed []int
		err    error
		used   attempt
		folded []model.ReviewLineComment
	)
	for i, a := range attempts {
		used, folded = a, outside
		post := model.CodeReview{Approve: a.approve, Comments: inline}
		if a.fold {
			folded, post.Comments = append(append([]model.ReviewLineComment(nil), outside...), anchored...), nil
		}
		post.Body = review.Body(r.agent.Name, cr.Refs.Head, len(post.Comments), folded, a.approve)
		failed, err = r.Platform(r.ctx).PostReview(r.ctx, number, cr.Refs, post)
		if err == nil || i == len(attempts)-1 {
			break
		}
		next := attempts[i+1]
		retry := "posting it with every comment in the review body"
		if a.approve && !next.approve {
			retry = "posting it without the approval"
		}
		r.Log.Warn(fmt.Sprintf("the review was rejected (%s), %s", err, retry))
	}
	if err != nil {
		return fmt.Errorf("post the review on PR #%d: %w", number, err)
	}
	if used.fold {
		anchored, failed = nil, nil
	}
	posted := len(anchored) - len(failed)
	if used.approve {
		r.Log.OK(fmt.Sprintf("approved PR #%d (%d inline comments)", number, posted))
	} else {
		r.Log.OK(fmt.Sprintf("posted review on PR #%d (%d inline comments)", number, posted))
	}
	if moved > 0 && !used.fold {
		r.Log.Step(fmt.Sprintf("%d comments were on lines outside the diff, placed on the nearest diff line", moved))
	}
	if len(outside) > 0 {
		r.Log.Warn(fmt.Sprintf("%d comments were on files outside the diff, moved into the review body", len(outside)))
	}
	if len(failed) > 0 {
		lost := make([]model.ReviewLineComment, len(failed))
		for i, idx := range failed {
			lost[i] = anchored[idx]
		}
		r.Log.Warn(fmt.Sprintf("%d inline comments were rejected", len(failed)))
		if err := r.Platform(r.ctx).PostComment(r.ctx, number, review.FailedCommentsNote(r.agent.Name, lost)); err != nil {
			r.Log.Warn("failed to post them as a comment: " + err.Error())
		} else {
			r.Log.Step("posted them as a comment")
		}
	}
	if cr.PreviousApproved && !used.approve {
		r.withdrawApproval(cr)
	}
	title := "vteam " + r.agent.Name + ": PR reviewed"
	if used.approve {
		title = "vteam " + r.agent.Name + ": PR approved"
	}
	r.notify(title, fmt.Sprintf("#%d %s", number, cr.PR.Title))
	return nil
}

// withdrawApproval takes back the approval of the agent's previous review, which a review that does not approve the
// new head contradicts. A failure is only logged: the review itself went up.
func (r *runner) withdrawApproval(cr *model.CodeReviewContext) {
	message := fmt.Sprintf("🤖 vteam %s: the review of %s does not approve it", r.agent.Name, short(cr.Refs.Head))
	login, err := r.reviewerLogin()
	if err != nil {
		r.Log.Warn(fmt.Sprintf("failed to withdraw the approval of %s: %s", short(cr.PreviousSHA), err))
		return
	}
	mine := func(author, body string) bool {
		return strings.EqualFold(author, login) && review.IsMarkedBy(body, r.agent.Name)
	}
	if err := r.Platform(r.ctx).WithdrawApproval(r.ctx, cr.PR.Number, message, mine); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to withdraw the approval of %s: %s", short(cr.PreviousSHA), err))
		return
	}
	r.Log.Step("withdrew the approval of " + short(cr.PreviousSHA))
}

// misplacedComments lists the review comments that do not sit exactly on a commentable line of the diff, with the
// lines they could use, so an interactive session can be asked to fix them.
func misplacedComments(cr *model.CodeReviewContext, out model.AgentOutput) error {
	if out.Content == nil || out.Content.Type != model.ContentReview {
		return nil
	}
	diff := review.ParseDiff(cr.Patch)
	var bad []string
	for _, c := range out.Content.Review.Comments {
		if _, ok := diff.Anchor(c); !ok {
			bad = append(bad, fmt.Sprintf("%s:%d", c.Path, c.Line))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	var ranges []string
	for _, f := range diff.Ranges() {
		ranges = append(ranges, fmt.Sprintf("  %s: %s", f.Path, f.Lines))
	}
	return fmt.Errorf("review comments not on a commentable line of the diff: %s. Move each to a line from this list "+
		"(on the line that causes the problem if it lies elsewhere), naming the line it is about in the comment:\n%s",
		strings.Join(bad, ", "), strings.Join(ranges, "\n"))
}
