package run

import (
	"fmt"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

// pickWork claims a task or finds a PR to review. done is true when there is nothing to do.
func (r *runner) pickWork() (done bool, err error) {
	switch r.agent.Input {
	case config.InputTask:
		task, err := r.claimTask()
		if err != nil {
			return true, err
		}
		if task == nil {
			r.Log.Step("no eligible tasks, nothing to do")
			return true, nil
		}
		r.task = task
		picked := fmt.Sprintf("picked task %s: %s (%s)", task.Ref, task.Title, task.Severity)
		if r.chosenTask != "" {
			picked += ", chosen with --task"
		}
		r.Log.Step(picked)

		existing := task.Metadata[model.MetaPRURL]
		if !r.agent.Worktree || existing == "" {
			return false, nil
		}
		pr, err := r.Platform(r.ctx).PullRequest(r.ctx, existing)
		if err != nil {
			return true, err
		}
		if pr.State != model.PROpen {
			return true, r.parkTaskWithClosedPR(pr)
		}
		threads, err := r.Platform(r.ctx).OpenReviewThreads(r.ctx, pr.Number)
		if err != nil {
			return true, err
		}
		r.followUp = &model.PRFollowUpContext{PR: pr, Threads: threads}
		r.prURL = pr.URL
		r.Log.Step(fmt.Sprintf("following up on PR #%d (%d open review threads)", pr.Number, len(threads)))

	case config.InputReview:
		cr, err := r.pickPRToReview()
		if err != nil || cr == nil {
			return true, err
		}
		r.codeReview = cr
	}
	return false, nil
}
