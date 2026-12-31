package run

import (
	"fmt"

	"github.com/leodnlv/vteam/internal/model"
)

// newTask is a task worked on from the base branch.
type newTask struct {
	workDefaults
	task *model.Task
}

func (w newTask) checkout(string) checkout { return checkout{newBranch: w.task.Title} }

func (w newTask) apply(r *runner, out model.AgentOutput) (applied, error) {
	var done applied
	err := r.deliver(out, baseMerge{}, func(string) error {
		if r.agent.AutoPR {
			url, prErr := r.createPR(w.task.Title, r.automatedBy()+"\n\nTask: "+w.task.Title, out)
			if prErr != nil {
				notes, err := r.parkTaskWithoutPR(prErr)
				done.notes = notes
				return err
			}
			done.prURL = url
		}
		if err := r.settleFinished(r.worktree.Branch, done.prURL); err != nil {
			return err
		}
		event := "task done"
		if done.prURL != "" {
			event = "PR created"
		}
		r.notifyPublished(event, taskLine(w.task.Ref, w.task.Title))
		return nil
	})
	return done, err
}

// taskless is a run without work to pick: a finder, or an agent that opens PRs on its own.
type taskless struct{ workDefaults }

func (taskless) checkout(agent string) checkout { return checkout{newBranch: agent} }

func (taskless) apply(r *runner, out model.AgentOutput) (applied, error) {
	var done applied
	err := r.deliver(out, baseMerge{}, func(string) error {
		if !r.agent.AutoPR {
			return nil
		}
		url, err := r.createPR(commitSummary(out), r.automatedBy(), out)
		if err != nil {
			// createPR logged it, and there is no task to park.
			return nil
		}
		done.prURL = url
		ref := r.recordPRTask(url, out)
		if ref != "" {
			r.state.TasksCreated = append(r.state.TasksCreated, ref)
		}
		r.notifyPublished("PR created", taskLine(ref, prTaskTitle(out)))
		return nil
	})
	return done, err
}

func (r *runner) automatedBy() string {
	return fmt.Sprintf("Automated by vteam (%s).", r.agent.Name)
}
