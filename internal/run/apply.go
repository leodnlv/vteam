package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
)

func (r *runner) applyOutput(out model.AgentOutput) error {
	r.reportOutput(out)
	if out.Content != nil {
		var lines []string
		findings := out.Content.Findings()
		earlier := r.createdEarlier(findings)
		for i, body := range findings {
			if earlier[i] >= 0 {
				if err := r.keepCreatedTask(earlier[i]); err != nil {
					return err
				}
				continue
			}
			ref, err := r.Tasks.Create(r.ctx, body, r.agent.Name, tasks.AgentLabels(r.Config.Tasks, r.agent.Name))
			if ref != "" {
				r.recordCreatedTask(ref, body, err != nil)
			}
			if err != nil {
				r.notifyTasksCreated(lines)
				return err
			}
			r.state.TasksCreated = append(r.state.TasksCreated, ref)
			lines = append(lines, taskLine(ref, body.Title))
			r.Log.OK(fmt.Sprintf("created task %s: %s (%s)", ref, body.Title, body.Severity))
		}
		r.notifyTasksCreated(lines)
	}

	var unresolved []string
	if r.worktree != nil && r.followUp != nil && r.followUp.BaseMerge != nil {
		unresolved = git.FindUnresolvedConflicts(r.worktree.Path, r.followUp.BaseMerge.ConflictedFiles)
	}
	if len(unresolved) > 0 {
		r.extraNotes = append(r.extraNotes, fmt.Sprintf("Unresolved merge conflicts in: %s. Nothing was committed.", strings.Join(unresolved, ", ")))
	}
	var commitMessage *model.CommitMessage
	if r.worktree != nil && r.commitsAgentChanges(out, unresolved) {
		commitMessage = out.CommitMessage
	}

	r.sessionCommits = r.worktree != nil && len(unresolved) == 0 && r.committedInSession(out)
	switch {
	case r.codeReview != nil:
		if err := r.postReview(out); err != nil {
			return err
		}
	case r.worktree != nil && r.scratch && !r.agent.ReadOnly:
		r.Log.Step("agent without a worktree, nothing committed")
	case r.worktree != nil && r.agent.ReadOnly:
		r.Log.Step("read-only agent, nothing committed")
	case r.worktree != nil && (commitMessage != nil || r.mergedBaseCleanly() || r.sessionCommits):
		if err := r.publish(out, commitMessage); err != nil {
			return err
		}
	case r.worktree != nil:
		if err := r.recordNoChanges(out, unresolved); err != nil {
			return err
		}
	}
	if r.task != nil && !r.settled && (!r.agent.Worktree || r.agent.ReadOnly) {
		if err := r.settleWithoutPR(out); err != nil {
			return err
		}
	}

	if r.task != nil {
		r.addNote(r.task.Ref, formatRunNote(r.agent.Name, out, r.prURL, r.extraNotes))
	}

	completedAt := model.ISOTime(r.Now())
	r.state.Status = model.RunCompleted
	r.state.CompletedAt = completedAt
	r.writeState()
	r.outcome = &model.RunOutcome{
		Agent: r.agent.Name, Status: "completed", AgentStatus: out.Status, StartedAt: r.startedAt, CompletedAt: completedAt,
		Focus: r.focus, Task: r.taskRef(), Branch: r.branch(), PRURL: r.prURL, ReviewedPR: r.reviewedPR(),
		TasksCreated: r.state.TasksCreated, CommitMessage: r.state.CommitMessage, Content: out.Content,
	}
	return nil
}

func (r *runner) reportOutput(out model.AgentOutput) {
	if out.Status == model.OutputCompleted || out.Status == model.OutputPartial {
		r.Log.OK("agent " + string(out.Status))
	} else {
		r.Log.Warn("agent " + string(out.Status))
	}
	r.Log.Field("summary", strings.TrimSpace(out.Summary))
	if out.BlockerReason != "" {
		r.Log.Field("blocker", strings.TrimSpace(out.BlockerReason))
	}
	if r.agent.Output == config.OutputTask && (out.Content == nil || len(out.Content.Findings()) == 0) {
		r.Log.Step("no findings, no task created")
	}
}
