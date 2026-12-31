package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
)

// baseMerge is how merging the base branch into the worktree went, zero when nothing was merged.
type baseMerge struct {
	// clean is the base branch when it merged without conflicts, which is worth a push even without other changes.
	clean string
	// unresolved are the files that still have conflict markers, which must not be committed.
	unresolved []string
}

// deliver publishes the agent's changes, or settles the task without them when the agent never pushes.
// published finishes the job once the commit is pushed, including settling the task.
func (r *runner) deliver(out model.AgentOutput, merge baseMerge, published func(sha string) error) error {
	if r.worktree != nil {
		switch {
		case r.agent.ReadOnly:
			r.Log.Step("read-only agent, nothing committed")
		case r.scratch:
			r.Log.Step("agent without a worktree, nothing committed")
		default:
			if err := r.publish(out, merge, published); err != nil {
				return err
			}
		}
	}
	if r.holdsTask() && (!r.agent.Worktree || r.agent.ReadOnly) {
		return r.settleWithoutPR(out)
	}
	return nil
}

// publish commits the agent's changes (or takes the session's commits or a clean base merge) and pushes.
func (r *runner) publish(out model.AgentOutput, merge baseMerge, published func(sha string) error) error {
	wt := r.worktree
	switch {
	case r.commitsAgentChanges(out, merge.unresolved):
		if err := r.Git.CommitAll(r.ctx, wt.Path, out.CommitMessage.Subject, out.CommitMessage.Body); err != nil {
			return err
		}
		r.Log.OK("committed " + out.CommitMessage.Subject)
	case len(merge.unresolved) == 0 && r.committedInSession(out):
		r.Log.Step("pushing the commits made in the session")
	case merge.clean != "":
		r.Log.Step("no changes, pushing the merge of " + merge.clean)
	default:
		return r.recordNoChanges(out, merge.unresolved)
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
	return published(sha)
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
	if !r.holdsTask() {
		return nil
	}
	retries, err := r.settleForRetry()
	if err != nil {
		return err
	}
	r.Log.Field("retries", retries)
	return nil
}
