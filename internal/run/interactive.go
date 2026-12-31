package run

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/prompt"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/slugify"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/workmux"
)

// prepareSession creates the branch and the workmux worktree an interactive session runs in. Follow-ups and PR
// reviews work on a uniquely named local branch that pushes to the PR branch, so an abandoned worktree still
// holding the PR branch never blocks the next session.
func (r *runner) prepareSession() error {
	var branch, pushBranch, from string
	switch {
	case r.followUp != nil:
		pushBranch = r.followUp.PR.Branch
	case r.codeReview != nil:
		pushBranch = r.codeReview.PR.Branch
	}
	if pushBranch != "" {
		branch, from = "vteam-session/"+r.runID, pushBranch
		r.Log.Step("checking out PR branch " + pushBranch)
	} else {
		slug := r.agent.Name + "-" + r.runID
		if r.task != nil {
			slug = r.task.Title + "-" + r.runID
		}
		branch, from = "vteam/"+slugify.Slugify(slug), r.Config.BaseBranch
		pushBranch = branch
	}
	sha, err := r.Git.CreateBranch(r.ctx, r.Cwd, branch, from)
	if err != nil {
		return err
	}
	remoteSHA := ""
	if pushBranch != branch {
		remoteSHA = sha
	}
	wt, err := r.Workmux.Add(r.ctx, r.Cwd, branch)
	if err != nil {
		return err
	}
	r.handle, r.localBranch = wt.Handle, branch
	r.scratch = !r.agent.Worktree
	r.worktree = &git.Session{Path: wt.Path, Branch: pushBranch, RemoteSHA: remoteSHA}
	if err := r.mergeBaseIfConflicting(); err != nil {
		return err
	}
	if r.startSHA, err = r.Git.CommitSHA(r.ctx, wt.Path); err != nil {
		return err
	}
	r.worktreeReady()
	return nil
}

func (r *runner) submitCommand() string {
	return fmt.Sprintf("%s submit --project %s --session %s", claude.ShellQuote(r.Bin), claude.ShellQuote(r.Cwd), r.runID)
}

func (r *runner) session(status session.Status) session.Session {
	s := session.Session{
		RunID: r.runID, Agent: r.agent.Name, Status: status, StartedAt: r.startedAt, Handle: r.handle,
		Task: r.task, FollowUp: r.followUp, CodeReview: r.codeReview, Focus: r.focus, LogPath: r.logPath,
		StartSHA: r.startSHA, Scratch: r.scratch, Branch: r.localBranch,
	}
	if r.worktree != nil {
		s.WorktreePath, s.PushBranch, s.RemoteSHA = r.worktree.Path, r.worktree.Branch, r.worktree.RemoteSHA
	}
	return s
}

// handOff builds the prompt and opens it in an interactive Claude session. The run ends with the session open:
// the task stays claimed and the worktree stays until `vteam submit` settles it.
func (r *runner) handOff() error {
	idx, err := r.Tasks.GetIndex(r.ctx)
	if err != nil {
		return err
	}
	facts, recent := r.readMemory()
	parts, err := prompt.Build(prompt.Input{
		Agent: r.agent, Existing: idx.All, Task: r.task, FollowUp: r.followUp, CodeReview: r.codeReview,
		Focus: r.focus, MemoryFacts: facts, MemoryLog: recent, SubmitCommand: r.submitCommand(),
	})
	if err != nil {
		return err
	}
	r.Log.Step("prompt built")

	if err := session.EnsureDir(r.State, r.runID); err != nil {
		return err
	}
	systemFile := session.SystemPromptPath(r.State, r.runID)
	promptFile := session.PromptPath(r.State, r.runID)
	configFile := session.WorkmuxConfigPath(r.State, r.runID)
	command := claude.InteractiveCommand(systemFile, claude.Options{
		Model: r.agent.Model, AllowedTools: r.agent.AllowedTools, DisallowedTools: r.agent.DisallowedTools,
	})
	files := map[string]string{systemFile: parts.SystemPrompt, promptFile: parts.UserPrompt, configFile: workmux.AgentConfig(command)}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			return err
		}
	}
	sess := r.session(session.Open)
	sess.InUserSession = r.InTmux
	if err := session.Save(r.State, sess); err != nil {
		return err
	}

	r.Log.Section(sectionTitle("Interactive session: "+r.agent.Name, r.agent.Model))
	open := workmux.OpenOptions{Handle: r.handle, PromptFile: promptFile, ConfigFile: configFile}
	if !r.InTmux {
		open.ParentSession = TmuxSession(r.Config)
	}
	if err := r.Workmux.Open(r.ctx, r.Cwd, open); err != nil {
		return err
	}
	r.handedOff = true
	r.state.Status = model.RunInteractive
	r.writeState()
	r.Log.OK("session open in workmux window " + r.handle)
	if open.ParentSession != "" {
		r.Log.Field("tmux", "session "+open.ParentSession+" (attach with 'tmux attach -t "+open.ParentSession+"')")
	}
	r.Log.Field("submit", "/vteam-submit in the session")
	r.Log.Field("abandon", "close the window; the merge ensurer releases the task")
	return nil
}

// fromSession rebuilds the runner of an interactive run from its saved session.
func fromSession(ctx context.Context, d Deps, agent *config.Agent, s session.Session) *runner {
	r := &runner{
		Deps: d, ctx: context.WithoutCancel(ctx), stopCtx: ctx, agent: agent, focus: s.Focus, logPath: s.LogPath,
		interactive: true, handle: s.Handle, localBranch: s.Branch, startSHA: s.StartSHA, scratch: s.Scratch,
		runID: s.RunID, startedAt: s.StartedAt, task: s.Task, followUp: s.FollowUp, codeReview: s.CodeReview,
		worktree: &git.Session{Path: s.WorktreePath, Branch: s.PushBranch, RemoteSHA: s.RemoteSHA},
	}
	r.state = model.RunState{
		RunID: s.RunID, Agent: agent.Name, Status: model.RunProcessing, StartedAt: s.StartedAt,
		WorktreePath: s.WorktreePath, BranchName: s.PushBranch,
	}
	if s.Task != nil {
		r.state.TaskRef = s.Task.Ref
	}
	if s.FollowUp != nil {
		r.prURL = s.FollowUp.PR.URL
	}
	return r
}

// Submit applies the output of an interactive session: tasks, commit, push, PR, and the task update. On an error
// the session stays open with its task claimed, so it can be submitted again. It returns the session ready for
// Finalize.
func Submit(ctx context.Context, d Deps, agent *config.Agent, s session.Session, out model.AgentOutput) (session.Session, error) {
	r := fromSession(ctx, d, agent, s)
	r.submitted = &s
	r.Log.Section("Submit")
	if r.codeReview != nil {
		if err := misplacedComments(r.codeReview, out); err != nil {
			r.Log.Fail(err.Error())
			return s, err
		}
	}
	r.memUpdate, r.memFacts = out.MemoryUpdate, out.MemoryFacts
	r.state.ClaudeOutput = &out
	r.state.CommitMessage = out.CommitMessage
	if err := r.applyOutput(out); err != nil {
		r.Log.Fail(err.Error())
		return s, err
	}
	r.releaseTask()
	s.Status = session.Submitting
	s.Outcome = r.outcome
	s.MemoryUpdate, s.MemoryFacts = out.MemoryUpdate, out.MemoryFacts
	return s, session.Save(d.State, s)
}

// createdEarlier finds, for each finding, the index in CreatedTasks of the task an earlier submit created for it, or -1. The output
// is written anew for each submit, so findings can move, change, or come and go: they are matched by title, the same key
// agents deduplicate tasks by. Files only tell findings with one title apart, because their line numbers may change.
// Each task is matched once, so a second finding with the same title still gets its own task.
func (r *runner) createdEarlier(findings []model.TaskContentBody) []int {
	matches := slices.Repeat([]int{-1}, len(findings))
	if r.submitted == nil {
		return matches
	}
	used := map[int]bool{}
	match := func(same func(session.CreatedTask, model.TaskContentBody) bool) {
		for i, body := range findings {
			for j, created := range r.submitted.CreatedTasks {
				if matches[i] < 0 && !used[j] && same(created, body) {
					matches[i], used[j] = j, true
				}
			}
		}
	}
	sameTitle := func(c session.CreatedTask, body model.TaskContentBody) bool {
		return normalizeTitle(c.Title) == normalizeTitle(body.Title)
	}
	match(func(c session.CreatedTask, body model.TaskContentBody) bool {
		return sameTitle(c, body) && slices.Equal(c.Files, body.Files)
	})
	match(sameTitle)
	return matches
}

func normalizeTitle(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(title), " "))
}

func (r *runner) keepCreatedTask(index int) error {
	created := &r.submitted.CreatedTasks[index]
	if created.NotInInbox {
		if err := r.Tasks.Update(r.ctx, created.Ref, tasks.Update{Status: model.StatusInbox}); err != nil {
			return err
		}
		created.NotInInbox = false
		r.saveProgress()
	}
	r.state.TasksCreated = append(r.state.TasksCreated, created.Ref)
	r.Log.Step(fmt.Sprintf("task %s was created by an earlier submit: %s", created.Ref, created.Title))
	return nil
}

func (r *runner) recordCreatedTask(ref string, body model.TaskContentBody, notInInbox bool) {
	if r.submitted == nil {
		return
	}
	r.submitted.CreatedTasks = append(r.submitted.CreatedTasks, session.CreatedTask{
		Ref: ref, Title: body.Title, Files: body.Files, NotInInbox: notInInbox,
	})
	r.saveProgress()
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

func (r *runner) repliedThread(id string) *session.RepliedThread {
	if r.submitted == nil {
		return nil
	}
	for i := range r.submitted.RepliedThreads {
		if replied := &r.submitted.RepliedThreads[i]; replied.ID == id {
			return replied
		}
	}
	return nil
}

func (r *runner) recordReply(id string) {
	if r.submitted == nil || r.repliedThread(id) != nil {
		return
	}
	r.submitted.RepliedThreads = append(r.submitted.RepliedThreads, session.RepliedThread{ID: id})
	r.saveProgress()
}

func (r *runner) recordResolved(id string) {
	if replied := r.repliedThread(id); replied != nil {
		replied.Resolved = true
		r.saveProgress()
	}
}

// push pushes sha, the worktree's HEAD. A submit records what it pushes before and after, so that the lease of the next
// submit expects the session's own push and still rejects anyone else's.
func (r *runner) push(sha string) error {
	wt := r.worktree
	if r.submitted == nil {
		return r.Git.Push(r.ctx, wt.Path, wt.Branch, wt.RemoteSHA)
	}
	if err := r.resolveInterruptedPush(); err != nil {
		return err
	}
	r.submitted.PushingSHA = sha
	r.saveProgress()
	if err := r.Git.Push(r.ctx, wt.Path, wt.Branch, r.submitted.RemoteSHA); err != nil {
		return err
	}
	r.submitted.RemoteSHA, r.submitted.PushingSHA = sha, ""
	r.saveProgress()
	return nil
}

// resolveInterruptedPush finds out whether a push that an earlier submit started but never recorded landed. Only the
// exact commit that submit was pushing counts; anything else on the branch is someone else's and keeps the old lease.
func (r *runner) resolveInterruptedPush() error {
	if r.submitted.PushingSHA == "" {
		return nil
	}
	remote, err := r.Git.RemoteBranchSHA(r.ctx, r.worktree.Path, r.worktree.Branch)
	if err != nil {
		return fmt.Errorf("cannot tell whether the earlier push landed: %w", err)
	}
	if remote == r.submitted.PushingSHA {
		r.submitted.RemoteSHA = remote
	}
	return nil
}

func (r *runner) saveProgress() {
	if err := session.Save(r.State, *r.submitted); err != nil {
		r.Log.Warn("failed to save the session's progress: " + err.Error())
	}
}

// Finalize runs the on-finish hook and memory curation of a submitted session, then removes its worktree and local
// branch. A window in the user's own tmux session is closed too; one in the dedicated vteam session stays for the
// user to close, because killing a session's last window ends the session and detaches whoever is attached.
// Finished steps are saved as it goes, so finalizing again after a crash or a stop repeats only the step it cut off.
// The caller holds session.FinalizeLock.
func Finalize(ctx context.Context, d Deps, agent *config.Agent, s session.Session) error {
	r := fromSession(ctx, d, agent, s)
	r.outcome, r.memUpdate, r.memFacts = s.Outcome, s.MemoryUpdate, s.MemoryFacts
	r.submitted = &s
	if r.outcome != nil && !s.HookDone {
		if !r.runOnFinishHook() {
			r.Log.Stopped(agent.Name)
			return log.ErrStopped
		}
		s.HookDone = true
		r.saveProgress()
	}
	if r.outcome != nil && !s.MemoryDone {
		r.recordMemory()
	}
	r.Log.Section("Cleanup")
	closed := false
	if s.InUserSession {
		if err := d.Workmux.Remove(r.ctx, d.Cwd, s.Handle); err != nil {
			r.Log.Warn("failed to close the session window: " + err.Error())
		} else {
			closed = true
			r.Log.Step("session window closed, worktree removed")
		}
	}
	if !closed {
		d.Git.RemoveWorktree(r.ctx, d.Cwd, s.WorktreePath)
		r.Log.Step("worktree removed, close the session's window when you are done")
		if s.Branch != "" {
			if err := d.Git.DeleteBranch(r.ctx, d.Cwd, s.Branch); err != nil {
				r.Log.Warn("failed to delete branch " + s.Branch + ": " + err.Error())
			}
		}
	}
	s.Status = session.Submitted
	if err := session.Save(d.State, s); err != nil {
		return err
	}
	failure := ""
	if r.outcome != nil && r.outcome.Status == "failed" {
		failure = r.outcome.Error
	}
	r.Log.Finished(agent.Name, failure)
	return nil
}
