package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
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
		if err := r.settleFinished(wt.Branch, r.prURL); err != nil {
			return err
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
	retries, err := r.settleForRetry()
	if err != nil {
		return err
	}
	r.Log.Field("retries", retries)
	return nil
}
