package run

import (
	"fmt"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/prompt"
)

func (r *runner) mergeBaseIfConflicting() error {
	session := *r.worktree
	if r.followUp != nil && r.followUp.PR.Mergeable == model.Conflicting {
		base := r.followUp.PR.BaseBranch
		r.Log.Warn(fmt.Sprintf("PR conflicts with %s, merging origin/%s", base, base))
		conflicted, err := r.Git.MergeBaseBranch(r.ctx, session.Path, base)
		if err != nil {
			return err
		}
		r.followUp.BaseMerge = &model.BaseBranchMerge{BaseBranch: base, ConflictedFiles: conflicted}
		if len(conflicted) > 0 {
			r.Log.Warn("conflicts in " + strings.Join(conflicted, ", "))
		} else {
			r.Log.OK("merged cleanly")
		}
	}
	return nil
}

// postThreadReplies returns how many threads have a reply and how many should. Both include the replies of earlier submits.
func (r *runner) postThreadReplies(replies []model.ThreadReply, sha string) (posted, total int) {
	threads := map[string]model.ReviewThread{}
	for i, t := range r.followUp.Threads {
		threads[prompt.ThreadRef(i)] = t
	}
	earlier := r.repliedEarlier()
	posted, total = len(earlier), len(earlier)
	number := r.followUp.PR.Number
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
		if err := r.Platform(r.ctx).ReplyToThread(r.ctx, number, thread.ID, body); err != nil {
			r.Log.Warn(fmt.Sprintf("failed to reply to review thread %s: %s", reply.Thread, err))
			continue
		}
		posted++
		r.recordReply(thread.ID)
		r.resolveThread(reply.Thread, thread.ID)
	}
	return posted, total
}

// repliedEarlier returns the labels of the threads earlier submits replied to, and resolves those still unresolved.
func (r *runner) repliedEarlier() map[string]bool {
	earlier := map[string]bool{}
	for i, t := range r.followUp.Threads {
		replied := r.repliedThread(t.ID)
		if replied == nil {
			continue
		}
		label := prompt.ThreadRef(i)
		earlier[label] = true
		if !replied.Resolved {
			r.resolveThread(label, t.ID)
		}
	}
	return earlier
}

func (r *runner) resolveThread(label, id string) {
	if !r.agent.ResolveThreads {
		return
	}
	if err := r.Platform(r.ctx).ResolveThread(r.ctx, r.followUp.PR.Number, id); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to resolve review thread %s: %s", label, err))
		return
	}
	r.recordResolved(id)
}
