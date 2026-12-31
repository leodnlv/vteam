package run

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/tasks"
)

var vteamPrefix = regexp.MustCompile(`(?i)^vteam:\s*`)

// createPR opens a PR for the pushed branch, or takes over the open one it already has (from an earlier submit of the
// same session, or a create call that failed halfway). body is only used when the commit message has none.
func (r *runner) createPR(summary, body string, out model.AgentOutput) (string, error) {
	if out.CommitMessage != nil && out.CommitMessage.Body != "" {
		body = out.CommitMessage.Body
	}
	title := "vteam: " + r.agent.Name
	if summary != "" {
		title += ": " + summary
	}
	url, err := r.Platform(r.ctx).CreatePR(r.ctx, platform.PRRequest{
		Branch: r.worktree.Branch, BaseBranch: r.Config.BaseBranch, Title: title, Body: body, Labels: r.agent.PRCreateLabels,
	})
	if err == nil && url == "" {
		err = errors.New("the platform returned no PR URL")
	}
	if err != nil {
		if existing := r.openPRForBranch(r.worktree.Branch); existing != "" {
			r.Log.OK("found the open PR " + existing)
			return existing, nil
		}
		r.Log.Warn("PR creation failed: " + err.Error())
		r.Log.Warn("the branch was pushed, create the PR manually")
		return "", err
	}
	r.Log.OK("created PR " + url)
	return url, nil
}

func (r *runner) openPRForBranch(branch string) string {
	prs, err := r.Platform(r.ctx).OpenPRs(r.ctx)
	if err != nil {
		r.Log.Warn("failed to look for an open PR: " + err.Error())
		return ""
	}
	for _, pr := range prs {
		if pr.Branch == branch && !pr.Fork {
			return pr.URL
		}
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func commitSummary(out model.AgentOutput) string {
	if out.CommitMessage == nil {
		return ""
	}
	return vteamPrefix.ReplaceAllString(out.CommitMessage.Subject, "")
}

func prTaskTitle(out model.AgentOutput) string {
	if summary := commitSummary(out); summary != "" {
		return summary
	}
	return out.Summary
}

// recordPRTask creates a task in review for a PR opened without one, because the merge ensurer only tracks PRs through tasks.
func (r *runner) recordPRTask(prURL string, out model.AgentOutput) string {
	title, description := prTaskTitle(out), out.Summary
	if out.CommitMessage != nil {
		if out.CommitMessage.Body != "" {
			description = out.CommitMessage.Body
		}
	}
	files := out.FilesChanged
	if files == nil {
		files = []string{}
	}
	ref, err := r.Tasks.Create(r.ctx, model.TaskContentBody{Title: title, Severity: model.SeverityLow, Description: description, Files: files},
		r.agent.Name, tasks.AgentLabels(r.Config.Tasks, r.agent.Name))
	if err == nil {
		err = r.Tasks.Update(r.ctx, ref, r.finished(r.worktree.Branch, prURL))
	}
	if err != nil {
		r.Log.Warn(fmt.Sprintf("failed to record a task for %s, the merge ensurer will not track it: %s", prURL, err))
		return ""
	}
	r.Log.OK(fmt.Sprintf("recorded task %s for %s", ref, prURL))
	r.addNote(ref, formatRunNote(r.agent.Name, out, prURL, nil))
	return ref
}
