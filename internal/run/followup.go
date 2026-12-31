package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/prompt"
)

// followUp is an open PR to change, worked on from its branch.
type followUp struct {
	workDefaults
	// task is the one the PR belongs to, nil for a PR vteam did not open.
	task *model.Task
	pr   *model.PRFollowUpContext
	// picked means the run holds a claim on the PR itself rather than on its task, which stays in review.
	picked bool
}

func (w followUp) checkout(string) checkout {
	return checkout{prBranch: w.pr.PR.Branch, dirPrefix: "followup"}
}

func (w followUp) context() workContext {
	about := workContext{followUp: w.pr, pickedPR: w.picked}
	if w.task == nil {
		about.logHeading = fmt.Sprintf("follow-up on #%d %q", w.pr.PR.Number, w.pr.PR.Title)
	}
	return about
}

// prepare merges the PR's base branch when the two conflict, for the agent to resolve.
func (w followUp) prepare(r *runner) error {
	if w.pr.PR.Mergeable != model.Conflicting {
		return nil
	}
	base := w.pr.PR.BaseBranch
	r.Log.Warn(fmt.Sprintf("PR conflicts with %s, merging origin/%s", base, base))
	conflicted, err := r.Git.MergeBaseBranch(r.ctx, r.worktree.Path, base)
	if err != nil {
		return err
	}
	w.pr.BaseMerge = &model.BaseBranchMerge{BaseBranch: base, ConflictedFiles: conflicted}
	if len(conflicted) > 0 {
		r.Log.Warn("conflicts in " + strings.Join(conflicted, ", "))
	} else {
		r.Log.OK("merged cleanly")
	}
	return nil
}

func (w followUp) apply(r *runner, out model.AgentOutput) (applied, error) {
	done := applied{prURL: w.pr.PR.URL}
	merge := w.baseMerge(r.worktree.Path)
	if len(merge.unresolved) > 0 {
		done.notes = append(done.notes, fmt.Sprintf("Unresolved merge conflicts in: %s. Nothing was committed.", strings.Join(merge.unresolved, ", ")))
	}
	pushed := false
	err := r.deliver(out, merge, func(sha string) error {
		pushed = true
		r.settlePR()
		r.Log.OK("updated PR " + w.pr.PR.URL)
		if posted, total := w.postThreadReplies(r, out.ThreadReplies, sha); total > 0 {
			note := fmt.Sprintf("Replied to %d of %d review threads.", posted, total)
			done.notes = append(done.notes, note)
			r.Log.Step(note)
		}
		if err := w.settleTask(r); err != nil {
			return err
		}
		r.notifyPublished("PR updated", w.line())
		return nil
	})
	if err == nil && w.picked && !pushed {
		r.giveUpOnPR(w.pr.PR.Title, stuckReason(out, merge.unresolved))
		done.notes = append(done.notes, fmt.Sprintf("Marked the PR %q. Add the %q label to it to try again.", followup.StuckLabel, r.Config.MergeEnsurer.Label))
	}
	return done, err
}

func (w followUp) settleTask(r *runner) error {
	switch {
	case !w.picked:
		return r.settleFinished(r.worktree.Branch, w.pr.PR.URL)
	case w.task != nil:
		return r.updatePickedPRsTask()
	}
	return nil
}

func (w followUp) line() string {
	if w.task != nil {
		return taskLine(w.task.Ref, w.task.Title)
	}
	return prLine(w.pr.PR.Number, w.pr.PR.Title)
}

func (w followUp) baseMerge(worktree string) baseMerge {
	m := w.pr.BaseMerge
	switch {
	case m == nil:
		return baseMerge{}
	case len(m.ConflictedFiles) == 0:
		return baseMerge{clean: m.BaseBranch}
	default:
		return baseMerge{unresolved: git.FindUnresolvedConflicts(worktree, m.ConflictedFiles)}
	}
}

// postThreadReplies returns how many threads have a reply and how many should. Both include the replies of earlier submits.
func (w followUp) postThreadReplies(r *runner, replies []model.ThreadReply, sha string) (posted, total int) {
	threads := map[string]model.ReviewThread{}
	for i, t := range w.pr.Threads {
		threads[prompt.ThreadRef(i)] = t
	}
	earlier := w.repliedEarlier(r)
	posted, total = len(earlier), len(earlier)
	for _, reply := range replies {
		if earlier[reply.Thread] {
			r.Log.Step(fmt.Sprintf("review thread %s was replied to by an earlier submit", reply.Thread))
			continue
		}
		total++
		thread, ok := threads[reply.Thread]
		if !ok {
			r.Log.Warn("skipping reply to unknown review thread " + reply.Thread)
			continue
		}
		body := fmt.Sprintf("🤖 **vteam %s:** %s\n\nFixed in %s.", r.agent.Name, reply.Body, short(sha))
		if err := r.Platform(r.ctx).ReplyToThread(r.ctx, w.pr.PR.Number, thread.ID, body); err != nil {
			r.Log.Warn(fmt.Sprintf("failed to reply to review thread %s: %s", reply.Thread, err))
			continue
		}
		posted++
		r.recordReply(thread.ID)
		w.resolveThread(r, reply.Thread, thread.ID)
	}
	return posted, total
}

// repliedEarlier returns the labels of the threads earlier submits replied to, and resolves those still unresolved.
func (w followUp) repliedEarlier(r *runner) map[string]bool {
	earlier := map[string]bool{}
	for i, t := range w.pr.Threads {
		replied := r.repliedThread(t.ID)
		if replied == nil {
			continue
		}
		label := prompt.ThreadRef(i)
		earlier[label] = true
		if !replied.Resolved {
			w.resolveThread(r, label, t.ID)
		}
	}
	return earlier
}

func (w followUp) resolveThread(r *runner, label, id string) {
	if !r.agent.ResolveThreads {
		return
	}
	if err := r.Platform(r.ctx).ResolveThread(r.ctx, w.pr.PR.Number, id); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to resolve review thread %s: %s", label, err))
		return
	}
	r.recordResolved(id)
}
