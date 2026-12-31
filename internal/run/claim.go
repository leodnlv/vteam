package run

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/tasks"
)

func (r *runner) claimTask() (*model.Task, error) {
	claimLock, err := lock.Acquire(r.ctx, runstate.ClaimLock(r.State), r.agent.Name, r.LockTimeout)
	if err != nil {
		return nil, err
	}
	defer claimLock.Release()
	ready, err := r.Tasks.ListReady(r.ctx)
	if err != nil {
		return nil, err
	}
	held := r.prClaims().Held()
	ready = slices.DeleteFunc(ready, func(t model.Task) bool { return held[followup.Key(t.Metadata[model.MetaPRURL])] })
	task, ok, err := r.chooseTask(ready)
	if err != nil || !ok {
		return nil, err
	}
	claim := tasks.ClaimMetadata(r.runID, r.PID, r.Host)
	if r.opts.Interactive {
		claim = tasks.SessionClaimMetadata(r.runID, r.Host)
	}
	u := tasks.Update{Status: model.StatusActive, Metadata: claim}
	if tasks.HasReviewLabel(task) {
		u.RemoveLabels = []string{tasks.ReviewLabel}
	}
	if err := r.Tasks.Update(r.ctx, task.Ref, u); err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *runner) chooseTask(ready []model.Task) (model.Task, bool, error) {
	if r.opts.Task == "" {
		task, ok := tasks.PickNext(ready, r.agent.TaskFilter, r.Config.Tasks.MaxRetries)
		return task, ok, nil
	}
	i := slices.IndexFunc(ready, func(t model.Task) bool { return strings.EqualFold(t.Ref, r.opts.Task) })
	if i < 0 {
		return model.Task{}, false, fmt.Errorf("task %s is not ready: it must be a todo task labelled %q with no open dependencies, not claimed by another run", r.opts.Task, r.Config.Tasks.Label)
	}
	if !tasks.MatchesFilter(ready[i], r.agent.TaskFilter) {
		return model.Task{}, false, fmt.Errorf("task %s is not routed to %s: it does not match the agent's taskFilter", ready[i].Ref, r.agent.Name)
	}
	return ready[i], true, nil
}

func (r *runner) claimKeys() []string {
	if r.opts.Interactive {
		return tasks.SessionClaimKeys
	}
	return tasks.ClaimKeys
}

// holdsTask reports whether the run still has a claimed task to settle.
func (r *runner) holdsTask() bool { return r.task != nil && !r.settled }

// settle ends the run's hold on its task: u says where the task goes, and the claim is removed with it.
func (r *runner) settle(u tasks.Update) error {
	u.RemoveMetadata = append(slices.Clone(r.claimKeys()), u.RemoveMetadata...)
	if err := r.Tasks.Update(r.ctx, r.task.Ref, u); err != nil {
		return err
	}
	r.settled = true
	return nil
}

// finished is the update of a task whose work is delivered: in review when it has a PR, otherwise done.
func (r *runner) finished(branch, prURL string) tasks.Update {
	u := tasks.Update{
		Status:    model.StatusDone,
		Metadata:  map[string]string{model.MetaCompleted: model.ISOTime(r.Now()), model.MetaBranch: branch, model.MetaPRURL: prURL},
		AddLabels: tasks.AgentLabels(r.Config.Tasks, r.agent.Name),
	}
	if prURL != "" {
		u.Status = model.StatusActive
		u.AddLabels = append(u.AddLabels, tasks.ReviewLabel)
	}
	return u
}

func (r *runner) settleFinished(branch, prURL string) error {
	if err := r.settle(r.finished(branch, prURL)); err != nil {
		return err
	}
	outcome := "done"
	if prURL != "" {
		outcome = "in review"
	}
	r.Log.OK(fmt.Sprintf("task %s %s", r.task.Ref, outcome))
	return nil
}

// settleForRetry returns the task to todo with one more retry, so a task the agent keeps failing on stops being
// picked. It returns the retries used, for the log.
func (r *runner) settleForRetry() (string, error) {
	retries := r.task.RetryCount + 1
	err := r.settle(tasks.Update{Status: model.StatusTodo, Metadata: map[string]string{model.MetaRetryCount: fmt.Sprint(retries)}})
	return fmt.Sprintf("%d/%d", retries, r.Config.Tasks.MaxRetries), err
}

func (r *runner) parkTaskWithClosedPR(pr model.PullRequestInfo) error {
	r.Log.Warn(fmt.Sprintf("PR %s is %s, moving task to backlog", pr.URL, pr.State))
	if err := r.settle(tasks.Update{Status: model.StatusBacklog}); err != nil {
		return err
	}
	r.addNote(r.task.Ref, fmt.Sprintf("%s: skipped\n\nPR %s is %s, so there is no branch to push to. Remove the pr-url metadata and move the task to todo to start over on a new branch.", r.agent.Name, pr.URL, pr.State))
	return nil
}

// parkTaskWithoutPR moves the task to backlog, not todo, because a retry would redo the pushed work on a new branch.
// It returns the paragraphs that tell the user how to go on.
func (r *runner) parkTaskWithoutPR(prErr error) ([]string, error) {
	branch := r.worktree.Branch
	u := tasks.Update{Status: model.StatusBacklog, Metadata: map[string]string{model.MetaBranch: branch}}
	if r.task.Metadata[model.MetaCompleted] != "" {
		u.RemoveMetadata = []string{model.MetaCompleted}
	}
	if err := r.settle(u); err != nil {
		return nil, err
	}
	r.Log.Warn(fmt.Sprintf("task %s moved to backlog", r.task.Ref))
	reason := prErr.Error()
	var cmdErr *execx.Error
	if errors.As(prErr, &cmdErr) {
		reason = cmdErr.Output()
	}
	return []string{
		tasks.PRFailedParagraph(branch, reason),
		"Open the PR by hand, then set the pr-url metadata to its URL and the status to active, so the merge ensurer tracks it. Moving the task to todo without a pr-url starts over on a new branch.",
	}, nil
}

// settleWithoutPR settles the task of an agent that never pushes: done when it completed, otherwise back to todo.
func (r *runner) settleWithoutPR(out model.AgentOutput) error {
	if out.Status == model.OutputCompleted {
		return r.settleFinished("", "")
	}
	retries, err := r.settleForRetry()
	if err != nil {
		return err
	}
	r.Log.Warn(fmt.Sprintf("task %s back to todo (agent %s)", r.task.Ref, out.Status))
	r.Log.Field("retries", retries)
	return nil
}

func (r *runner) releaseTask() {
	if !r.holdsTask() {
		return
	}
	if err := r.settle(tasks.Update{Status: model.StatusTodo}); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to return task %s to todo: %s", r.task.Ref, err))
	}
	r.settled = true
}

func (r *runner) addNote(ref, text string) {
	if err := r.Tasks.AddNote(r.ctx, ref, text); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to add note to task %s: %s", ref, err))
	}
}

func formatRunNote(agent string, out model.AgentOutput, prURL string, extra []string) string {
	parts := []string{tasks.NoteHeadline(agent, string(out.Status)), out.Summary}
	if out.BlockerReason != "" {
		parts = append(parts, "Blocker: "+out.BlockerReason)
	}
	parts = append(parts, extra...)
	if prURL != "" {
		parts = append(parts, tasks.PRParagraph(prURL))
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}
