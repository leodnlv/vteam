package prompt

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/review"
)

// MaxReviewPatch is the largest diff, in bytes, put into a review prompt; a larger one is listed by file instead.
const MaxReviewPatch = 100_000

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func codeReviewSection(c model.CodeReviewContext) string {
	pr := c.PR
	description := strings.TrimSpace(pr.Body)
	if description == "" {
		description = "(no description)"
	}
	lines := []string{
		"## Pull Request Under Review", "",
		"You are reviewing a teammate's pull request. The working directory is a read-only checkout of its head commit: do not edit, commit, or push anything, and do not post comments, reviews, or approvals yourself (no gh or glab commands that write). The orchestrator posts your review from your output.",
		"",
		fmt.Sprintf("Number: #%d", pr.Number),
		"Title: " + pr.Title,
		"Author: " + pr.Author,
		"URL: " + pr.URL,
		fmt.Sprintf("Branch: %s → %s", pr.Branch, pr.BaseBranch),
		"Head: " + c.Refs.Head,
		"",
		"### Description", "",
		description,
	}
	if c.PreviousSHA != "" {
		lines = append(lines, "", "### Since Your Last Review", "",
			fmt.Sprintf("You reviewed this pull request before, at `%s`. Focus on what changed since then (`git diff %s..HEAD`; if that commit is gone after a force push, review the whole diff). Do not repeat comments you already made: the unresolved ones are listed under Open Review Threads.", shortSHA(c.PreviousSHA), c.PreviousSHA))
	}
	lines = append(lines, "", codeReviewThreads(c.Threads), "", codeReviewDiff(c), "", commentableLines(c.Patch))
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace)
}

func codeReviewThreads(threads []model.ReviewThread) string {
	lines := []string{"### Open Review Threads", ""}
	if len(threads) == 0 {
		lines = append(lines, "There are no unresolved review threads.")
		return strings.Join(lines, "\n")
	}
	lines = append(lines, "Unresolved threads from earlier reviews, by people and by you. Do not raise a point that one of them already makes.", "")
	for _, th := range threads {
		loc := "General"
		if th.Path != "" {
			loc = "`" + location(th.Path, th.Line) + "`"
		}
		lines = append(lines, "#### "+loc, "")
		for _, c := range th.Comments {
			lines = append(lines, fmt.Sprintf("**%s:** %s", c.Author, c.Body), "")
		}
	}
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace)
}

func codeReviewDiff(c model.CodeReviewContext) string {
	anchor := "Inline comments can only sit on lines of the new version that appear in this diff (added lines and the unchanged lines around them), numbered as in the new file. They are listed under Commentable Lines below."
	if len(c.Patch) <= MaxReviewPatch {
		return "### Diff\n\n" + anchor + "\n\n```diff\n" + strings.TrimRight(c.Patch, "\n") + "\n```"
	}
	files := review.ParseDiff(c.Patch).Files()
	lines := []string{"### Diff", "",
		fmt.Sprintf("The diff is too large to include here (%d bytes). Read it yourself: `git fetch origin %s` and then `git diff origin/%s...HEAD`. %s", len(c.Patch), c.PR.BaseBranch, c.PR.BaseBranch, anchor),
		"", "Changed files:", ""}
	for _, f := range files {
		lines = append(lines, "- `"+f+"`")
	}
	return strings.Join(lines, "\n")
}

func commentableLines(patch string) string {
	lines := []string{"### Commentable Lines", "",
		"Every inline comment must sit on one of these lines. When a problem lies outside them (an unchanged line further away, or a file the pull request does not touch), put the comment on the line of the diff that causes it or that the fix starts from, and name the other location in the comment.",
		""}
	ranges := review.ParseDiff(patch).Ranges()
	if len(ranges) == 0 {
		return strings.Join(append(lines, "(none: the diff has no added or unchanged lines)"), "\n")
	}
	for _, f := range ranges {
		lines = append(lines, fmt.Sprintf("- `%s`: %s", f.Path, f.Lines))
	}
	return strings.Join(lines, "\n")
}

func reviewContentInstruction(agent *config.Agent) string {
	approve := ""
	if agent.Approve {
		approve = ",\n      \"approve\": true|false"
	}
	return `  "content": {
    "type": "review",
    "body": {
      "comments": [
        { "path": "path/in/repo.go", "line": 42, "body": "the problem, why it matters, and the fix, in markdown" }
      ]` + approve + `
    }
  }`
}

func reviewFields(agent *config.Agent) (field, hint string) {
	if agent.Memory != nil {
		field = ",\n  \"memoryUpdate\": \"optional: brief notes about this review to remember for future runs\"" + memoryFactsField
		hint = memoryFactsNote
	}
	return field, hint
}

const reviewNotesCommon = `- Put your review in "content" with status "completed". Every finding that concerns code is an entry in "comments", on a line from Commentable Lines; nothing else of the review is posted, so a finding that is not in "comments" is lost. "comments" may be empty when there is nothing to flag.
- Use "blocked" or "failed" (with "blockerReason") only when you could not review the pull request. Nothing is posted then, and the pull request is picked again next run.`

func reviewNotes(agent *config.Agent) string {
	if agent.Approve {
		return reviewNotesCommon + `
- Set "approve" to true only when the pull request is ready to merge as it is: nothing in "comments" has to be fixed first. The review then approves the head commit; with status "partial" it never does. Otherwise set it to false and the review is posted as a comment. If you approved an earlier head, a review with "approve": false withdraws that approval. It never requests changes.`
	}
	return reviewNotesCommon + `
- The review is posted as a comment. It never approves or requests changes.`
}

func reviewOutputInstruction(agent *config.Agent) string {
	memoryField, memoryHint := reviewFields(agent)
	return `## Output Format

Return your review as a JSON object as the LAST thing you produce. Do NOT post it yourself — the orchestrator posts it to the pull request. Output ONLY valid JSON with no markdown fencing.

{
  "status": "completed|partial|blocked|failed",
  "summary": "one line on what you reviewed and what you found",
` + reviewContentInstruction(agent) + `,
  "blockerReason": "only if status is blocked or failed"` + memoryField + `
}

` + reviewNotes(agent) + memoryHint
}

func interactiveReviewOutputInstruction(agent *config.Agent, submitCommand string) string {
	memoryField, memoryHint := reviewFields(agent)
	return `## Interactive Session

This is an interactive session: the user is here with you. Review the pull request above together with them, and let them steer what goes into the review.

Do not submit on your own. When the user tells you they are done (or runs /vteam-submit), submit the review by piping a JSON object to this command:

` + "```" + `
` + submitCommand + ` <<'VTEAM_OUTPUT'
{ ...the JSON object below... }
VTEAM_OUTPUT
` + "```" + `

If the command reports an error, fix the JSON (or the problem it names) and run it again. When it succeeds, vteam posts the review to the pull request and closes this session. Do NOT post comments yourself, and do not edit or commit files: nothing in this checkout is kept.

{
  "status": "completed|partial|blocked|failed",
  "summary": "one line on what you reviewed and what you found",
` + reviewContentInstruction(agent) + `,
  "blockerReason": "only if status is blocked or failed"` + memoryField + `
}

` + reviewNotes(agent) + memoryHint
}
