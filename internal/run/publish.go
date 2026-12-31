package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
)

// publish commits the agent's changes (or pushes a clean base merge), pushes, and settles PR and task.
func (r *runner) publish(out model.AgentOutput, commitMessage *model.CommitMessage) error {
	wt := r.worktree
	if commitMessage != nil {
		if err := r.Git.CommitAll(r.ctx, wt.Path, commitMessage.Subject, commitMessage.Body); err != nil {
			return err
		}
		r.Log.OK("committed " + commitMessage.Subject)
	} else if r.sessionCommits {
		r.Log.Step("pushing the commits made in the session")
	} else {
		r.Log.Step("no changes, pushing the merge of " + r.followUp.BaseMerge.BaseBranch)
	}
	sha, err := r.Git.CommitSHA(r.ctx, wt.Path)
	if err != nil {
		return err
	}
	r.state.CommitSHA = sha
	if err := r.push(sha); err != nil {
		return err
	}
	r.pushedSHA = sha
	r.Log.OK("pushed " + wt.Branch)

	var prErr error
	switch {
	case r.followUp != nil:
		r.Log.OK("updated PR " + r.followUp.PR.URL)
		if posted, total := r.postThreadReplies(out.ThreadReplies, sha); total > 0 {
			note := fmt.Sprintf("Replied to %d of %d review threads.", posted, total)
			r.extraNotes = append(r.extraNotes, note)
			r.Log.Step(note)
		}
	case r.agent.AutoPR:
		prErr = r.createPR(out)
	}

	if r.task != nil && prErr != nil {
		return r.parkTaskWithoutPR(prErr)
	}
	if r.task != nil {
		u := tasks.Update{
			Status:         model.StatusDone,
			Metadata:       map[string]string{model.MetaCompleted: model.ISOTime(r.Now()), model.MetaBranch: wt.Branch, model.MetaPRURL: r.prURL},
			RemoveMetadata: r.claimKeys(),
			AddLabels:      tasks.AgentLabels(r.Config.Tasks, r.agent.Name),
		}
		if r.prURL != "" {
			u.Status = model.StatusActive
			u.AddLabels = append(u.AddLabels, tasks.ReviewLabel)
		}
		if err := r.Tasks.Update(r.ctx, r.task.Ref, u); err != nil {
			return err
		}
		r.settled = true
		if r.prURL != "" {
			r.Log.OK(fmt.Sprintf("task %s in review", r.task.Ref))
		} else {
			r.Log.OK(fmt.Sprintf("task %s done", r.task.Ref))
		}
		r.notifyPublished(taskLine(r.task.Ref, r.task.Title))
	} else if r.prURL != "" {
		ref := r.recordPRTask(out)
		if ref != "" {
			r.state.TasksCreated = append(r.state.TasksCreated, ref)
		}
		r.notifyPublished(taskLine(ref, prTaskTitle(out)))
	}
	return nil
}

func (r *runner) commitsAgentChanges(out model.AgentOutput, unresolved []string) bool {
	return out.CommitMessage != nil &&
		(out.Status == model.OutputCompleted || out.Status == model.OutputPartial) &&
		len(unresolved) == 0 &&
		r.Git.HasUncommittedChanges(r.ctx, r.worktree.Path)
}

// committedInSession reports whether an interactive session committed on its own (the user, typically) since hand-off.
func (r *runner) committedInSession(out model.AgentOutput) bool {
	if r.startSHA == "" || (out.Status != model.OutputCompleted && out.Status != model.OutputPartial) {
		return false
	}
	head, err := r.Git.CommitSHA(r.ctx, r.worktree.Path)
	return err == nil && head != r.startSHA
}

func (r *runner) mergedBaseCleanly() bool {
	return r.followUp != nil && r.followUp.BaseMerge != nil && len(r.followUp.BaseMerge.ConflictedFiles) == 0
}

func (r *runner) recordNoChanges(out model.AgentOutput, unresolved []string) error {
	r.Log.Warn(fmt.Sprintf("%s produced no changes (%s)", r.agent.Name, out.Status))
	if out.Status == model.OutputBlocked || out.Status == model.OutputFailed {
		reason := out.BlockerReason
		if reason == "" {
			reason = out.Summary
		}
		r.Log.Field("reason", reason)
	}
	if len(unresolved) > 0 {
		r.Log.Field("conflicts", strings.Join(unresolved, ", "))
	}
	if r.task == nil {
		return nil
	}
	retries := r.task.RetryCount + 1
	err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
		Status:         model.StatusTodo,
		Metadata:       map[string]string{model.MetaRetryCount: fmt.Sprint(retries)},
		RemoveMetadata: r.claimKeys(),
	})
	if err != nil {
		return err
	}
	r.settled = true
	r.Log.Field("retries", fmt.Sprintf("%d/%d", retries, r.Config.Tasks.MaxRetries))
	return nil
}
