package run

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/review"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/tasks"
)

func (r *runner) prClaims() followup.Claims {
	return followup.Claims{State: r.State, AskLabel: r.Config.MergeEnsurer.Label, MaxFailures: r.Config.Tasks.MaxRetries, IsAlive: lock.IsProcessAlive}
}

// pickFollowUp claims the next open pull request that asks for a follow-up, nil when there is none. A platform that cannot
// be reached is only a warning, because the tasks can still be worked on.
func (r *runner) pickFollowUp() (work, error) {
	open, err := r.Platform(r.ctx).OpenPRs(r.ctx)
	if err != nil {
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		r.Log.Warn("cannot look for pull requests to follow up on, going on with the tasks: " + err.Error())
		return nil, nil
	}
	label := r.Config.MergeEnsurer.Label
	for _, pr := range open {
		if pr.Fork && slices.Contains(pr.Labels, label) {
			r.Log.Warn(fmt.Sprintf("skipping PR #%d: its branch is in a fork, which vteam cannot push to", pr.Number))
		}
	}
	requests := followup.Requests(open, label)
	for len(requests) > 0 {
		i, task, err := r.claimPR(requests)
		if err != nil || i < 0 {
			return nil, err
		}
		if picked, err := r.startFollowUp(requests[i], task); picked != nil || err != nil {
			return picked, err
		}
		requests = requests[i+1:]
	}
	return nil, nil
}

// claimPR claims the first of requests that is routed to the agent and free, and returns its index (-1 for none) and its
// task, if it has one. The task stays in review and is not claimed: the claim is on the pull request.
func (r *runner) claimPR(requests []followup.Request) (int, *model.Task, error) {
	claimLock, err := lock.Acquire(r.ctx, runstate.ClaimLock(r.State), r.agent.Name, r.LockTimeout)
	if err != nil {
		return -1, nil, err
	}
	defer claimLock.Release()
	linked, err := r.tasksByPR()
	if err != nil {
		return -1, nil, err
	}
	for i, req := range requests {
		task := linked[followup.Key(req.PR.URL)]
		if !r.takesRequest(req, task) {
			continue
		}
		claim, ok, err := r.prClaims().Take(req, r.agent.Name, r.runID, r.PID)
		if err != nil {
			return -1, nil, err
		}
		if !ok {
			continue
		}
		r.prClaim = &claim
		if task != nil && task.Status == model.StatusTodo {
			if err := r.putInReview(task); err != nil {
				return -1, nil, err
			}
		}
		return i, task, nil
	}
	return -1, nil, nil
}

// tasksByPR maps the Key of a pull request to the task it belongs to, among the tasks an agent works on or could pick.
func (r *runner) tasksByPR() (map[string]*model.Task, error) {
	ready, err := r.Tasks.ListReady(r.ctx)
	if err != nil {
		return nil, err
	}
	active, err := r.Tasks.ListActive(r.ctx)
	if err != nil {
		return nil, err
	}
	linked := map[string]*model.Task{}
	for _, t := range slices.Concat(ready, active) {
		if url := t.Metadata[model.MetaPRURL]; url != "" {
			linked[followup.Key(url)] = &t
		}
	}
	return linked, nil
}

// takesRequest reports whether the pull request is routed to the agent: by the taskFilter when it has a task, by the
// reviewFilter when it has none. One without a task is only taken when a person asked, because someone may still be
// working on it.
func (r *runner) takesRequest(req followup.Request, task *model.Task) bool {
	if task == nil {
		return req.Labelled && r.agent.ReviewFilter != nil && review.Accepts(*r.agent.ReviewFilter, req.PR)
	}
	switch {
	case task.Status == model.StatusActive && !tasks.InReview(*task):
		return false
	case task.Status == model.StatusTodo && !req.Labelled:
		return false
	}
	return tasks.MatchesFilter(*task, r.agent.TaskFilter)
}

// putInReview moves a task that was reopened by hand back in review, now that its pull request is worked on anyway.
func (r *runner) putInReview(task *model.Task) error {
	u := tasks.Update{Status: model.StatusActive, AddLabels: []string{tasks.ReviewLabel}}
	if task.Metadata[model.MetaRetryCount] != "" {
		u.RemoveMetadata = []string{model.MetaRetryCount}
	}
	if err := r.Tasks.Update(r.ctx, task.Ref, u); err != nil {
		return err
	}
	task.Status = model.StatusActive
	return nil
}

// startFollowUp loads the claimed pull request and takes its label off. It returns nil when the pull request no longer
// asks for anything; the claim is then released.
func (r *runner) startFollowUp(req followup.Request, task *model.Task) (work, error) {
	p := r.Platform(r.ctx)
	pr, err := p.PullRequest(r.ctx, req.PR.URL)
	if err != nil {
		return nil, err
	}
	label := r.Config.MergeEnsurer.Label
	labelled, stuck := slices.Contains(pr.Labels, label), slices.Contains(pr.Labels, followup.StuckLabel)
	conflicting := pr.Mergeable == model.Conflicting
	if pr.State != model.PROpen || (!labelled && (task == nil || stuck || !conflicting)) {
		r.releasePR(false)
		return nil, nil
	}
	if labelled {
		// Recorded first, so the label is put back even when vteam is killed right after taking it off.
		r.prClaim.Label = label
		if err := r.prClaims().Save(*r.prClaim); err != nil {
			return nil, err
		}
		if err := p.RemoveLabel(r.ctx, pr.Number, label); err != nil {
			if r.ctx.Err() != nil {
				return nil, r.ctx.Err()
			}
			r.Log.Warn(fmt.Sprintf("skipping PR #%d: failed to remove its %q label: %s", pr.Number, label, err))
			r.releasePR(false)
			return nil, nil
		}
	}
	if stuck {
		if err := p.RemoveLabel(r.ctx, pr.Number, followup.StuckLabel); err != nil {
			r.Log.Warn(fmt.Sprintf("failed to remove the %q label from PR #%d: %s", followup.StuckLabel, pr.Number, err))
		}
	}

	why := "conflicts with " + pr.BaseBranch
	if labelled {
		why = fmt.Sprintf("has the %q label", label)
	}
	r.Log.Step(fmt.Sprintf("picked PR #%d by %s: %s", pr.Number, req.PR.Author, pr.Title))
	r.Log.Field("PR", pr.URL)
	r.Log.Field("why", why)
	if task != nil {
		r.Log.Field("task", task.Ref+" "+task.Title)
	}

	// Read after the label is off: whoever comments from here on and adds the label again gets another follow-up.
	about, err := r.loadFollowUp(pr)
	if err != nil {
		return nil, err
	}
	if task == nil {
		asked := len(about.Threads) > 0 || slices.ContainsFunc(about.Comments, func(c model.ReviewComment) bool { return !followup.IsStuckComment(c.Body) })
		if !asked && !conflicting && r.opts.Focus == "" && !r.opts.Interactive {
			r.giveUpOnPR(pr.Title, "There are no unresolved review threads or comments, so nothing says what to change.")
			return nil, nil
		}
		about.Description = req.PR.Body
		diff, err := p.PRDiff(r.ctx, req.PR)
		if err != nil {
			r.Log.Warn("going on without the diff of the pull request: " + err.Error())
		}
		about.Patch = diff.Patch
	}
	// The run holds the pull request, not its task.
	r.task, r.settled = task, true
	return followUp{task: task, pr: about, picked: true}, nil
}

// loadFollowUp reads what is asked for on the pull request.
func (r *runner) loadFollowUp(pr model.PullRequestInfo) (*model.PRFollowUpContext, error) {
	p := r.Platform(r.ctx)
	threads, err := p.OpenReviewThreads(r.ctx, pr.Number)
	if err != nil {
		return nil, err
	}
	comments, err := p.Comments(r.ctx, pr.Number)
	if err != nil {
		return nil, err
	}
	about := &model.PRFollowUpContext{PR: pr, Threads: threads}
	for _, c := range comments {
		if c.Body = review.Remarks(c.Body); c.Body != "" {
			about.Comments = append(about.Comments, c)
		}
	}
	r.Log.Step(fmt.Sprintf("following up on PR #%d (%d open review threads, %d comments)", pr.Number, len(threads), len(about.Comments)))
	return about, nil
}

// consumeLabel takes the label off a pull request whose task was claimed from todo: the claimed task carries the request
// now, and a label left behind would start another follow-up after this one.
func (r *runner) consumeLabel(pr model.PullRequestInfo) {
	label := r.Config.MergeEnsurer.Label
	if !slices.Contains(pr.Labels, label) {
		return
	}
	if err := r.Platform(r.ctx).RemoveLabel(r.ctx, pr.Number, label); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to remove the %q label from PR #%d: %s", label, pr.Number, err))
	}
}

// settlePR ends the claim once the follow-up is pushed.
func (r *runner) settlePR() {
	if r.prClaim == nil {
		return
	}
	if err := r.prClaims().Drop(r.prClaim.Number); err != nil {
		r.Log.Warn("failed to end the claim on the pull request: " + err.Error())
	}
	r.prClaim = nil
}

// releasePR gives a claimed pull request back when the run ends before settling it.
func (r *runner) releasePR(failed bool) {
	if r.prClaim == nil {
		return
	}
	claim := *r.prClaim
	r.prClaim = nil
	ctx := context.WithoutCancel(r.stopCtx)
	gaveUp, err := r.prClaims().Release(ctx, r.Platform(ctx), claim, failed)
	switch {
	case err != nil:
		r.Log.Warn(err.Error() + "; the merge ensurer tries again")
	case gaveUp:
		title := ""
		if pr := r.work.context().followUp; pr != nil {
			title = pr.PR.Title
		}
		r.reportStuck(claim.Number, title)
	case claim.Label != "":
		r.Log.Step(fmt.Sprintf("put the %q label back on PR #%d", claim.Label, claim.Number))
	}
}

// giveUpOnPR marks the claimed pull request stuck, so it is not picked again until a person asks.
func (r *runner) giveUpOnPR(title, reason string) {
	if r.prClaim == nil {
		return
	}
	claim := *r.prClaim
	r.prClaim = nil
	if err := r.prClaims().GiveUp(r.ctx, r.Platform(r.ctx), claim, reason); err != nil {
		r.Log.Warn("failed to mark the pull request stuck: " + err.Error() + "; the merge ensurer tries again")
		return
	}
	r.reportStuck(claim.Number, title)
}

func (r *runner) reportStuck(number int, title string) {
	r.Log.Warn(fmt.Sprintf("PR #%d is now %q and is left alone until it gets the %q label", number, followup.StuckLabel, r.Config.MergeEnsurer.Label))
	r.notify("vteam "+r.agent.Name+": PR stuck", prLine(number, title))
}

func stuckReason(out model.AgentOutput, unresolved []string) string {
	parts := []string{strings.TrimSpace(out.Summary)}
	if out.BlockerReason != "" {
		parts = append(parts, "Blocker: "+strings.TrimSpace(out.BlockerReason))
	}
	if len(unresolved) > 0 {
		parts = append(parts, "Unresolved merge conflicts in: "+strings.Join(unresolved, ", ")+".")
	}
	return strings.Join(parts, "\n\n")
}

func prLine(number int, title string) string {
	return strings.TrimSpace(fmt.Sprintf("#%d %s", number, title))
}

// updatePickedPRsTask records a pushed follow-up on the task of the picked pull request. Its status is left alone: the task
// was in review all along, and the merge ensurer may have closed it meanwhile.
func (r *runner) updatePickedPRsTask() error {
	err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
		Metadata:  map[string]string{model.MetaCompleted: model.ISOTime(r.Now())},
		AddLabels: tasks.AgentLabels(r.Config.Tasks, r.agent.Name),
	})
	if err == nil {
		r.Log.OK(fmt.Sprintf("task %s stays in review", r.task.Ref))
	}
	return err
}
