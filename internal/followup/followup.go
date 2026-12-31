// Package followup finds the open pull requests that ask an input: task agent for changes, and keeps a local claim on
// each one a run works on. A claim outlives its run for as long as the pull request is still owed its label.
package followup

import (
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/model"
)

// StuckLabel marks a pull request a follow-up gave up on. Its conflicts are left alone until a person asks again with
// the changes-requested label.
const StuckLabel = "vteam:stuck"

// Request is an open pull request that asks for a follow-up.
type Request struct {
	PR model.OpenPR
	// Labelled means a person asked with the changes-requested label. Otherwise the PR conflicts with its base branch.
	Labelled bool
}

// Requests returns the pull requests that ask for a follow-up in pick order: labelled ones first, then conflicting ones,
// oldest first. Fork PRs are left out, because their branch cannot be pushed to through origin.
func Requests(open []model.OpenPR, label string) []Request {
	var labelled, conflicting []Request
	for _, pr := range open {
		switch {
		case pr.Fork:
		case slices.Contains(pr.Labels, label):
			labelled = append(labelled, Request{PR: pr, Labelled: true})
		case pr.Mergeable == model.Conflicting && !slices.Contains(pr.Labels, StuckLabel):
			conflicting = append(conflicting, Request{PR: pr})
		}
	}
	oldestFirst := func(a, b Request) int { return strings.Compare(a.PR.CreatedAt, b.PR.CreatedAt) }
	slices.SortStableFunc(labelled, oldestFirst)
	slices.SortStableFunc(conflicting, oldestFirst)
	return append(labelled, conflicting...)
}

// Key identifies a pull request by its URL, whichever way a person typed it into a task's pr-url.
func Key(url string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(url), "/"))
}
