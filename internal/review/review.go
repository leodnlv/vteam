// Package review holds the deterministic side of code review agents: which pull requests to review, which diff
// lines a comment can sit on, and the marker that records a review so the same head is never reviewed twice.
package review

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

// Candidates returns the pull requests the filter accepts, oldest first. Fork PRs are left out because their
// head branch is not on origin. A nil filter accepts every non-draft PR.
func Candidates(prs []model.OpenPR, f *config.ReviewFilter) []model.OpenPR {
	if f == nil {
		f = &config.ReviewFilter{}
	}
	var out []model.OpenPR
	for _, pr := range prs {
		if !pr.Fork && Accepts(*f, pr) {
			out = append(out, pr)
		}
	}
	slices.SortStableFunc(out, func(a, b model.OpenPR) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	return out
}

func Accepts(f config.ReviewFilter, pr model.OpenPR) bool {
	switch {
	case pr.Draft && !f.Drafts:
		return false
	case len(f.Authors) > 0 && !containsFold(f.Authors, pr.Author):
		return false
	}
	return !slices.ContainsFunc(pr.Labels, func(l string) bool { return containsFold(f.SkipLabels, l) })
}

func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(item string) bool { return strings.EqualFold(item, s) })
}

var markerPattern = regexp.MustCompile(`<!-- vteam-review agent=(\S+) sha=([0-9a-fA-F]+)( approved)? -->`)

// Marker is the hidden line every posted review ends with. It records which agent reviewed which head commit, and
// whether the review approved it.
func Marker(agent, sha string, approved bool) string {
	if approved {
		return fmt.Sprintf("<!-- vteam-review agent=%s sha=%s approved -->", agent, sha)
	}
	return fmt.Sprintf("<!-- vteam-review agent=%s sha=%s -->", agent, sha)
}

// Record is one earlier review of the agent's, read back from its marker.
type Record struct {
	SHA      string
	Approved bool
}

var headlinePattern = regexp.MustCompile(`^🤖 \*\*vteam \S+\*\* reviewed .*`)

// Remarks is what is left of a review or comment without the headline and marker of a vteam review: "" when all of that
// review's findings are inline comments.
func Remarks(body string) string {
	if markerPattern.MatchString(body) {
		body = markerPattern.ReplaceAllString(headlinePattern.ReplaceAllString(body, ""), "")
	}
	return strings.TrimSpace(body)
}

// Reviewed returns the agent's earlier reviews, in the order of bodies.
func Reviewed(bodies []string, agent string) []Record {
	var records []Record
	for _, body := range bodies {
		for _, m := range markerPattern.FindAllStringSubmatch(body, -1) {
			if m[1] == agent {
				records = append(records, Record{SHA: strings.ToLower(m[2]), Approved: m[3] != ""})
			}
		}
	}
	return records
}

// IsMarkedBy reports whether body ends a review the agent posted, so it can tell its own reviews from others'.
func IsMarkedBy(body, agent string) bool {
	for _, m := range markerPattern.FindAllStringSubmatch(body, -1) {
		if m[1] == agent {
			return true
		}
	}
	return false
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func location(c model.ReviewLineComment) string {
	if c.Line > 0 {
		return fmt.Sprintf("%s:%d", c.Path, c.Line)
	}
	return c.Path
}

func foldedList(comments []model.ReviewLineComment) string {
	lines := make([]string, len(comments))
	for i, c := range comments {
		lines[i] = fmt.Sprintf("- `%s`: %s", location(c), strings.TrimSpace(c.Body))
	}
	return strings.Join(lines, "\n")
}

// Body is the review's top-level text: one line saying what was reviewed, comments on files outside the diff, and
// the marker. It is needed even with no findings, because the marker is what records the review.
func Body(agent, sha string, inline int, folded []model.ReviewLineComment, approved bool) string {
	headline := fmt.Sprintf("🤖 **vteam %s** reviewed `%s`: %s", agent, short(sha), commentCount(inline+len(folded)))
	if approved {
		headline += ", approved"
	}
	parts := []string{headline}
	if len(folded) > 0 {
		parts = append(parts, "**Comments on lines outside the diff**\n\n"+foldedList(folded))
	}
	parts = append(parts, Marker(agent, sha, approved))
	return strings.Join(parts, "\n\n")
}

func commentCount(n int) string {
	switch n {
	case 0:
		return "no comments"
	case 1:
		return "1 comment"
	}
	return fmt.Sprintf("%d comments", n)
}

// CommentBody is the text of one inline comment.
func CommentBody(agent, body string) string {
	return fmt.Sprintf("🤖 **vteam %s:** %s", agent, strings.TrimSpace(body))
}

// FailedCommentsNote is posted when some inline comments were rejected after the review itself went up.
func FailedCommentsNote(agent string, failed []model.ReviewLineComment) string {
	return fmt.Sprintf("🤖 **vteam %s:** these review comments could not be placed on the diff\n\n%s", agent, foldedList(failed))
}
