package run

import (
	"fmt"
	"strings"
)

func (r *runner) notify(title, message string) {
	if r.Notifier == nil {
		return
	}
	if err := r.Notifier.Notify(r.ctx, title, message); err != nil {
		r.Log.Warn("failed to send notification: " + err.Error())
	}
}

func taskLine(ref, title string) string {
	return strings.TrimSpace(ref + " " + title)
}

func (r *runner) notifyTasksCreated(lines []string) {
	switch len(lines) {
	case 0:
	case 1:
		r.notify("vteam "+r.agent.Name+": new task", lines[0])
	default:
		r.notify(fmt.Sprintf("vteam %s: %d new tasks", r.agent.Name, len(lines)), strings.Join(lines, "\n"))
	}
}

// notifyPublished reports a pushed run: a new PR, a PR updated for its review, or a task done on a branch without a PR.
func (r *runner) notifyPublished(line string) {
	switch {
	case r.prURL != "" && r.followUp == nil:
		r.notify("vteam "+r.agent.Name+": PR created", line)
	case r.followUp != nil:
		r.notify("vteam "+r.agent.Name+": PR updated", line)
	case r.task != nil:
		r.notify("vteam "+r.agent.Name+": task done", line)
	}
}
