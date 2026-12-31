package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
)

func (r *runner) applyOutput(out model.AgentOutput) error {
	r.reportOutput(out)
	if err := r.createTasks(out); err != nil {
		return err
	}
	done, err := r.work.apply(r, out)
	if err != nil {
		return err
	}
	if r.task != nil {
		r.addNote(r.task.Ref, formatRunNote(r.agent.Name, out, done.prURL, done.notes))
	}

	completedAt := model.ISOTime(r.Now())
	r.state.Status = model.RunCompleted
	r.state.CompletedAt = completedAt
	r.writeState()
	r.outcome = r.newOutcome("completed", completedAt)
	r.outcome.AgentStatus, r.outcome.PRURL, r.outcome.Content = out.Status, done.prURL, out.Content
	r.outcome.TasksCreated, r.outcome.CommitMessage = r.state.TasksCreated, r.state.CommitMessage
	return nil
}

func (r *runner) createTasks(out model.AgentOutput) error {
	if out.Content == nil {
		return nil
	}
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
