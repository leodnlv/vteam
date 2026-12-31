// Package ensuremerge moves tasks in review to their end: it marks tasks whose PR merged done and cancels tasks whose PR
// was closed. It also marks interactive sessions whose window was closed as abandoned and releases their tasks, and
// restarts the finalize of submitted sessions whose finalize died. It returns the tasks of killed runs to todo, puts the
// label back on pull requests whose follow-up never finished, and removes the worktrees runs left behind when nothing in
// them is unsaved.
package ensuremerge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/reconcile"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/workmux"
)

const Name = "merge-ensurer"

type Deps struct {
	Cwd string
	// State is the project state directory (statedir.Project.Dir), which holds the interactive sessions.
	State    string
	Config   *config.Config
	Log      *log.Logger
	Tasks    tasks.Manager
	Platform platform.Lazy
	Workmux  workmux.Client
	// Finalize starts a detached finalize of a submitted session; nil leaves such sessions alone.
	Finalize func(session.Session) error
	// Git removes the worktrees of unfinished runs; nil leaves them alone.
	Git     reconcile.WorktreeGit
	IsAlive func(pid int) bool
	Host    string
	// LockTimeout bounds the wait for the claim lock.
	LockTimeout time.Duration
}

type Result struct {
	Merged, Canceled, Waiting, Failed []model.Task
	Abandoned                         []session.Session
	// Released are the tasks of killed runs returned to todo, RemovedWorktrees the worktrees
	// unfinished runs left behind.
	Released         []model.Task
	RemovedWorktrees []string
	// ReturnedPRs are the pull requests whose follow-up never finished and that can be picked again.
	ReturnedPRs []followup.Claim
}

type outcome int

const (
	merged outcome = iota
	canceled
	waiting
)

func Sweep(ctx context.Context, d Deps) (Result, error) {
	var res Result
	res.Abandoned = sweepSessions(ctx, d)
	if ctx.Err() != nil {
		return res, nil
	}
	unfinishedRuns := sync.OnceFunc(func() { d.Log.Section("Unfinished runs") })
	worktrees := recoverWorktrees(ctx, d, unfinishedRuns)
	for _, w := range worktrees {
		if w.Kept == "" {
			res.RemovedWorktrees = append(res.RemovedWorktrees, w.Path)
		}
	}
	if ctx.Err() != nil {
		return res, nil
	}
	res.ReturnedPRs = recoverPRs(ctx, d, unfinishedRuns)
	if ctx.Err() != nil {
		return res, nil
	}
	active, err := d.Tasks.ListActive(ctx)
	if err != nil {
		return res, err
	}
	res.Released, res.Failed = releaseTasks(ctx, d, active, worktrees, unfinishedRuns)
	if ctx.Err() != nil {
		return res, nil
	}
	pending := slices.DeleteFunc(active, func(t model.Task) bool { return !tasks.InReview(t) })
	if len(pending) == 0 {
		d.Log.Step("no tasks in review, nothing to do")
		return res, nil
	}
	d.Log.Step(fmt.Sprintf("checking %d task(s) in review", len(pending)))
	d.Log.Section("Pull requests")

	for _, t := range pending {
		if ctx.Err() != nil {
			d.Log.Warn("stopped before checking the remaining PRs")
			break
		}
		// One PR is handled in full even when a stop arrives, so its task never gets the status without the note.
		o, err := ensure(context.WithoutCancel(ctx), d, t)
		if err != nil {
			d.Log.Fail(fmt.Sprintf("%s %s", t.Ref, t.Title))
			d.Log.Field("PR", t.Metadata[model.MetaPRURL])
			d.Log.Field("error", err.Error())
			res.Failed = append(res.Failed, t)
			continue
		}
		switch o {
		case merged:
			res.Merged = append(res.Merged, t)
		case canceled:
			res.Canceled = append(res.Canceled, t)
		case waiting:
			res.Waiting = append(res.Waiting, t)
		}
	}
	return res, nil
}

var reviewText = map[model.PRReviewStatus]string{
	model.ReviewApproved:         "approved",
	model.ReviewChangesRequested: "changes requested",
	model.ReviewRequired:         "awaiting approval",
	model.ReviewNone:             "no reviews yet",
}

var mergeabilityText = map[model.PRMergeability]string{
	model.Mergeable:           "no conflicts",
	model.MergeabilityUnknown: "mergeability not computed yet",
}

func ensure(ctx context.Context, d Deps, t model.Task) (outcome, error) {
	pr, err := d.Platform(ctx).PullRequest(ctx, t.Metadata[model.MetaPRURL])
	if err != nil {
		return 0, err
	}
	label := d.Config.MergeEnsurer.Label

	switch pr.State {
	case model.PRMerged:
		if err := d.Tasks.Update(ctx, t.Ref, tasks.Update{Status: model.StatusDone, Metadata: map[string]string{model.MetaMerged: "true"}, RemoveLabels: reviewLabelOf(t)}); err != nil {
			return 0, err
		}
		report(d.Log.OK, d.Log, t, pr, "merged", "task done")
		return merged, nil
	case model.PRClosed:
		if err := d.Tasks.Update(ctx, t.Ref, tasks.Update{Status: model.StatusCanceled, RemoveLabels: reviewLabelOf(t)}); err != nil {
			return 0, err
		}
		addNote(ctx, d, t, tasks.NoteHeadline(Name, "canceled")+fmt.Sprintf("\n\nPR %s was closed without merging.", pr.URL))
		report(d.Log.Warn, d.Log, t, pr, "closed without merging", "task canceled")
		return canceled, nil
	}

	state := []string{"open", reviewText[pr.Review]}
	labelled, stuck, conflicting := slices.Contains(pr.Labels, label), slices.Contains(pr.Labels, followup.StuckLabel), pr.Mergeable == model.Conflicting
	action := "none, waiting"
	if labelled {
		state = append(state, fmt.Sprintf("has the %q label", label))
	} else {
		state = append(state, fmt.Sprintf("no %q label", label))
	}
	if conflicting {
		state = append(state, "conflicts with "+pr.BaseBranch)
	} else {
		state = append(state, mergeabilityText[pr.Mergeable])
	}
	switch {
	case labelled, conflicting && !stuck:
		action = "none, waiting for a follow-up run"
	case stuck:
		state = append(state, fmt.Sprintf("has the %q label", followup.StuckLabel))
		action = fmt.Sprintf("none, left alone until it gets the %q label", label)
	}
	var restoreErr error
	if !tasks.HasReviewLabel(t) {
		// A human removed the label; put it back so aven keeps showing the task as in review.
		restoreErr = d.Tasks.Update(ctx, t.Ref, tasks.Update{AddLabels: []string{tasks.ReviewLabel}})
		if restoreErr == nil {
			action += fmt.Sprintf(" · restored the %q label", tasks.ReviewLabel)
		}
	}
	report(d.Log.Step, d.Log, t, pr, strings.Join(state, " · "), action)
	if restoreErr != nil {
		d.Log.Warn(fmt.Sprintf("failed to restore the %q label: %s", tasks.ReviewLabel, restoreErr))
	}
	return waiting, nil
}

// reviewLabelOf returns the review label to remove when t leaves review, if it still has one.
func reviewLabelOf(t model.Task) []string {
	if tasks.HasReviewLabel(t) {
		return []string{tasks.ReviewLabel}
	}
	return nil
}

func report(headline func(string), l *log.Logger, t model.Task, pr model.PullRequestInfo, state, action string) {
	headline(ansi.Bold(t.Ref) + " " + t.Title)
	l.Field("PR", fmt.Sprintf("#%d %s", pr.Number, pr.URL))
	l.Field("state", state)
	l.Field("action", action)
}

func addNote(ctx context.Context, d Deps, t model.Task, text string) {
	if err := d.Tasks.AddNote(ctx, t.Ref, text); err != nil {
		d.Log.Warn(fmt.Sprintf("failed to add note to task %s: %s", t.Ref, err))
	}
}

// sweepSessions restarts dead finalizes and abandons sessions whose window is gone. Failures are logged; they never
// fail the sweep.
func sweepSessions(ctx context.Context, d Deps) []session.Session {
	section := sync.OnceFunc(func() { d.Log.Section("Interactive sessions") })
	if d.Finalize != nil {
		for _, c := range reconcile.RestartDeadFinalizes(ctx, d.State, d.Finalize) {
			section()
			reportFinalize(d.Log, c)
		}
	}
	if d.Workmux == nil {
		return nil
	}
	checks, err := reconcile.AbandonClosedSessions(ctx, d.Cwd, d.State, d.Workmux, d.Tasks)
	var abandoned []session.Session
	for _, c := range checks {
		section()
		reportWindow(d.Log, c)
		if !c.WindowOpen && !c.Submitting && c.Err == nil {
			abandoned = append(abandoned, c.Session)
		}
	}
	if err != nil {
		section()
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			d.Log.Warn("stopped before checking the remaining sessions")
		} else {
			d.Log.Warn(err.Error())
		}
	}
	return abandoned
}

// recoverWorktrees removes the worktrees of unfinished runs that hold nothing unsaved.
func recoverWorktrees(ctx context.Context, d Deps, section func()) []reconcile.WorktreeCheck {
	if d.Git == nil {
		return nil
	}
	checks, err := reconcile.RecoverWorktrees(ctx, d.Cwd, d.State, d.Git)
	for _, c := range checks {
		section()
		name := ansi.Bold(statedir.Short(c.Path))
		if c.Kept != "" {
			d.Log.Warn(name)
			d.Log.Field("run", c.RunID)
			d.Log.Field("reason", c.Kept)
			d.Log.Field("action", "worktree kept, 'vteam clean' removes it with everything in it")
			continue
		}
		d.Log.OK(name)
		d.Log.Field("run", c.RunID)
		switch {
		case c.Branch == "":
			d.Log.Field("action", "worktree removed")
		case c.BranchKept == "":
			d.Log.Field("action", "worktree removed, local branch deleted")
		default:
			d.Log.Field("action", "worktree removed")
			d.Log.Field("branch", c.Branch+" kept, "+c.BranchKept)
		}
	}
	if err != nil {
		section()
		if ctx.Err() != nil {
			d.Log.Warn("stopped before checking the remaining worktrees")
		} else {
			d.Log.Warn("skipped the worktrees of unfinished runs: " + err.Error())
		}
	}
	return checks
}

// recoverPRs gives back the pull requests of follow-ups that were killed or abandoned, and finishes what a run could not do
// on the platform when it ended.
func recoverPRs(ctx context.Context, d Deps, section func()) []followup.Claim {
	claims := followup.Claims{State: d.State, AskLabel: d.Config.MergeEnsurer.Label, MaxFailures: d.Config.Tasks.MaxRetries, IsAlive: d.IsAlive}
	recovered, err := claims.Recover(ctx, d.Platform, d.LockTimeout)
	var returned []followup.Claim
	for _, r := range recovered {
		section()
		name := ansi.Bold(fmt.Sprintf("PR #%d", r.Number)) + " " + r.URL
		reason := "its follow-up was not finished"
		if r.Killed {
			reason = "the run following up on it was killed"
		}
		var action string
		switch {
		case r.Err != nil:
			d.Log.Fail(name)
			d.Log.Field("error", r.Err.Error())
			continue
		case r.Closed:
			d.Log.Step(name)
			action = "none, it is no longer open"
		case r.GaveUp:
			d.Log.Warn(name)
			action = fmt.Sprintf("added the %q label", followup.StuckLabel)
		default:
			d.Log.OK(name)
			returned = append(returned, r.Claim)
			action = "can be picked again"
			if r.Label != "" {
				action = fmt.Sprintf("put the %q label back", r.Label)
			}
		}
		d.Log.Field("reason", reason)
		d.Log.Field("action", action)
	}
	if err != nil {
		section()
		d.Log.Warn("stopped before checking the remaining pull requests of unfinished runs")
	}
	return returned
}

// releaseTasks returns the tasks of killed runs to todo. Each counts as a retry, or a task whose run is killed every time
// would be picked on every tick forever.
func releaseTasks(ctx context.Context, d Deps, active []model.Task, worktrees []reconcile.WorktreeCheck, section func()) (released, failed []model.Task) {
	sweep, err := reconcile.ReleaseOrphaned(ctx, d.Tasks, active, d.IsAlive, d.Host, reconcile.ReleaseAsRetry)
	for _, t := range sweep.Released {
		section()
		runID := t.Metadata[model.MetaClaimedBy]
		retries := fmt.Sprintf("%d/%d", t.RetryCount, d.Config.Tasks.MaxRetries)
		addNote(context.WithoutCancel(ctx), d, t, killedNote(runID, worktreeFate(d.State, runID, worktrees), retries))
		d.Log.OK(ansi.Bold(t.Ref) + " " + t.Title)
		d.Log.Field("run", runID)
		d.Log.Field("action", "task moved to todo")
		d.Log.Field("retries", retries)
	}
	for _, f := range sweep.Failed {
		section()
		d.Log.Fail(ansi.Bold(f.Task.Ref) + " " + f.Task.Title)
		d.Log.Field("error", f.Err.Error())
		failed = append(failed, f.Task)
	}
	if err != nil {
		section()
		d.Log.Warn("stopped before returning the remaining tasks")
	}
	return sweep.Released, failed
}

func killedNote(runID, worktree, retries string) string {
	agent, _, ok := runstate.ParseFilename(runID + ".json")
	if !ok {
		agent = Name
	}
	return tasks.NoteHeadline(agent, "killed") + "\n\nThe run was killed before it finished. " + worktree +
		"\n\nThis counts as a retry (" + retries + ")."
}

// worktreeFate says what became of the run's worktree. One this sweep did not check may be gone already, or still there,
// e.g. because the checks failed.
func worktreeFate(state, runID string, checks []reconcile.WorktreeCheck) string {
	for _, c := range checks {
		switch {
		case c.RunID != runID:
		case c.Kept == "":
			return "Its worktree was removed."
		default:
			return "Its worktree was kept at " + c.Path + ": " + c.Kept + "."
		}
	}
	for _, run := range runstate.ListSince(state, time.Time{}) {
		if run.RunID != runID || run.WorktreePath == "" {
			continue
		}
		if _, err := os.Stat(run.WorktreePath); err == nil {
			return "Its worktree was kept at " + run.WorktreePath + "."
		}
	}
	return "It left no worktree behind."
}

func sessionName(s session.Session) string {
	return ansi.Bold(s.Handle) + " " + s.Agent + " session"
}

func reportFinalize(l *log.Logger, c reconcile.FinalizeCheck) {
	name := sessionName(c.Session)
	switch {
	case c.Finalizing:
		l.Step(name + " finalizing")
	case c.Err != nil:
		l.Fail(name + " was not finalized")
		l.Field("error", c.Err.Error())
	default:
		l.Warn(name + " was not finalized")
		l.Field("action", "finalize started again")
	}
}

func reportWindow(l *log.Logger, c reconcile.WindowCheck) {
	name := sessionName(c.Session)
	if c.WindowOpen {
		l.Step(name + " open")
		return
	}
	if c.Submitting {
		l.Step(name + " submitting, checking again on the next sweep")
		return
	}
	if c.NoteErr != nil {
		l.Warn(fmt.Sprintf("failed to add note to task %s: %s", c.Task.Ref, c.NoteErr))
	}
	if c.Err != nil {
		l.Fail(name)
		l.Field("error", c.Err.Error())
		return
	}
	action := "abandoned"
	switch {
	case c.PickedPR:
		action = fmt.Sprintf("abandoned, PR #%d can be picked again", c.FollowUp.PR.Number)
	case c.TaskReleased:
		action = "abandoned, task " + c.Task.Ref + " moved to todo"
	case c.Task != nil:
		action = "abandoned, task " + c.Task.Ref + " no longer held by it"
	}
	l.Warn(name + " window closed")
	l.Field("worktree", c.WorktreePath)
	l.Field("action", action)
}

func LogSummary(l *log.Logger, r Result) {
	l.Section("Result")
	l.OK(fmt.Sprintf("merged %d · canceled %d · waiting %d", len(r.Merged), len(r.Canceled), len(r.Waiting)))
	if len(r.Released)+len(r.RemovedWorktrees) > 0 {
		l.OK(fmt.Sprintf("recovered %d task(s) and %d worktree(s) of unfinished runs", len(r.Released), len(r.RemovedWorktrees)))
	}
	if len(r.ReturnedPRs) > 0 {
		l.OK(fmt.Sprintf("%d pull request(s) can be picked again", len(r.ReturnedPRs)))
	}
	if len(r.Abandoned) > 0 {
		l.Warn(fmt.Sprintf("abandoned %d interactive session(s); remove their worktrees with `workmux remove`", len(r.Abandoned)))
	}
	if len(r.Failed) > 0 {
		l.Fail(fmt.Sprintf("%d task(s) failed", len(r.Failed)))
	}
}
