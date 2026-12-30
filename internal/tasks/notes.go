package tasks

import "strings"

// Notes vteam writes start with a "<writer>: <outcome>" headline, and a run note ends with a "PR: <url>"
// paragraph when the run pushed to a PR, or has a PRFailedParagraph when creating the PR failed. The Overview's
// pipeline stats read them back, so writers use these.
const prParagraphPrefix = "PR: "

func NoteHeadline(writer, outcome string) string {
	return writer + ": " + outcome
}

func HasNoteHeadline(body, writer, outcome string) bool {
	first, _, _ := strings.Cut(body, "\n")
	return first == NoteHeadline(writer, outcome)
}

func PRParagraph(url string) string {
	return prParagraphPrefix + url
}

// PRFailedParagraph is in the note of a run that pushed branch but could not create its PR.
func PRFailedParagraph(branch, reason string) string {
	return prFailedPrefix(branch) + reason
}

func prFailedPrefix(branch string) string {
	return "The work is pushed to branch `" + branch + "`, but creating its PR failed: "
}

func HasPRParagraph(body string) bool {
	return hasParagraph(body, prParagraphPrefix)
}

func HasPRFailedParagraph(body, branch string) bool {
	return hasParagraph(body, prFailedPrefix(branch))
}

func hasParagraph(body, prefix string) bool {
	for _, p := range strings.Split(body, "\n\n") {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}
