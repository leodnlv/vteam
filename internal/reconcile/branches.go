package reconcile

import (
	"context"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/slugify"
)

// BranchGit is the git work DeleteLeftoverBranches does; *git.Git implements it.
type BranchGit interface {
	LeftoverBranches(ctx context.Context, repoRoot string) ([]string, error)
	UnpushedBranches(ctx context.Context, repoRoot string, branches []string) ([]string, error)
	DeleteBranch(ctx context.Context, repoRoot, branch string) error
}

type BranchFailure struct {
	Branch string
	Err    error
}

type BranchSweep struct {
	Deleted []string
	// Unpushed were kept because they have commits that are missing on the remote.
	Unpushed []string
	// Unchecked were kept because CheckErr left open whether their commits are on the remote.
	Unchecked []string
	CheckErr  error
	Failed    []BranchFailure
}

// DeleteLeftoverBranches deletes the local branches earlier runs left behind whose commits are all on the remote.
// Branches of live runs and unsettled sessions are not even reported.
func DeleteLeftoverBranches(ctx context.Context, repoRoot, state string, g BranchGit) (BranchSweep, error) {
	leftovers, err := g.LeftoverBranches(ctx, repoRoot)
	if err != nil {
		return BranchSweep{}, err
	}
	// After listing: a run records its state before it creates its branch, so every listed branch of a live run is known.
	leftovers = slices.DeleteFunc(leftovers, branchInUse(state))
	if len(leftovers) == 0 {
		return BranchSweep{}, nil
	}
	unpushed, err := g.UnpushedBranches(ctx, repoRoot, leftovers)
	if err != nil {
		return BranchSweep{Unchecked: leftovers, CheckErr: err}, nil
	}
	sweep := BranchSweep{Unpushed: unpushed}
	for _, branch := range leftovers {
		if slices.Contains(unpushed, branch) {
			continue
		}
		if err := g.DeleteBranch(ctx, repoRoot, branch); err != nil {
			sweep.Failed = append(sweep.Failed, BranchFailure{Branch: branch, Err: err})
		} else {
			sweep.Deleted = append(sweep.Deleted, branch)
		}
	}
	return sweep, nil
}

// branchInUse matches the branches of live runs by run ID, because a run creates its branch before it records it. Live
// runs are read before sessions, so one that hands off in between is found as a session.
func branchInUse(state string) func(branch string) bool {
	var runIDs, branches []string
	for _, run := range runstate.FindLive(state) {
		if run.State != nil {
			runIDs = append(runIDs, run.State.RunID)
		}
	}
	for _, s := range session.List(state) {
		if s.HoldsWorktree() {
			branches = append(branches, s.Branch)
		}
	}
	return func(branch string) bool {
		return slices.Contains(branches, branch) || slices.ContainsFunc(runIDs, func(id string) bool {
			slug := slugify.Slugify(id)
			return branch == "vteam-session/"+id || branch == "vteam/"+slug || strings.HasSuffix(branch, "-"+slug)
		})
	}
}
