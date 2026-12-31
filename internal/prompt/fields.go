package prompt

import "strings"

// Each field of the agent's output JSON is described here once, with its note, and the output instructions pick the
// ones they offer. Arguments carry the wording that differs between them.

const statusField = `  "status": "completed|partial|blocked|failed"`

func summaryField(hint string) string {
	return `  "summary": "` + hint + `"`
}

func contentField(contentType, body string) string {
	return `  "content": {
    "type": "` + contentType + `",
    "body": ` + indent(body, "    ") + `
  }`
}

const genericBody = `"your primary output as a string (analysis, review, report, etc.)"`

const taskBody = `{
  "title": "short descriptive title",
  "severity": "critical|high|medium|low",
  "description": "detailed description of the issue and its impact",
  "suggestedFix": "how to fix it",
  "files": ["file:line"]
}`

func taskListBody() string {
	return "[\n  " + indent(taskBody, "  ") + "\n]"
}

func reviewBody(approve bool) string {
	verdict := ""
	if approve {
		verdict = `,
  "approve": true|false`
	}
	return `{
  "comments": [
    { "path": "path/in/repo.go", "line": 42, "body": "the problem, why it matters, and the fix, in markdown" }
  ]` + verdict + `
}`
}

const commitFields = `  "filesChanged": ["path/to/file1.ts"],
  "commitMessage": {
    "subject": "vteam: <short subject>",
    "body": "PR-ready description of the change"
  }`

func commitNote(when string) string {
	return `- "filesChanged" and "commitMessage" are optional. Include them only when ` + when + `.`
}

const blockerReasonField = `  "blockerReason": "only if status is blocked or failed"`

const blockerReasonNote = `- "blockerReason" is optional. Include it only when status is "blocked" or "failed".`

const memoryExamples = " (patterns noticed, decisions made, areas covered)"

func memoryFields(scope, examples string) string {
	return `  "memoryUpdate": "optional: brief notes about ` + scope + ` to remember for future runs` + examples + `",
  "memoryFacts": ["optional: one durable fact per entry"]`
}

const memoryNote = `- "memoryUpdate" and "memoryFacts" are optional. "memoryUpdate" goes into a rolling log that is trimmed over time: put what you did in this run there. vteam heads it with the date, status, task, and pull request, so leave those out. "memoryFacts" are kept until a human removes them: add only things that stay true across runs (a project convention, a finding that was rejected and why, a mechanism the project already has), one per entry, and none already listed under "Durable Facts".`

const threadRepliesField = `  "threadReplies": [{ "thread": "T1", "body": "what you changed to address this thread" }]`

func threadRepliesNote(addressed, posting string) string {
	return `- "threadReplies" is optional. Add one entry per review thread ` + addressed + `, using the thread's label (T1, T2, ...) from "Open Review Threads". ` + posting
}

func outputJSON(fields, notes []string) string {
	return "{\n" + strings.Join(fields, ",\n") + "\n}\n\n" + strings.Join(notes, "\n")
}

// interactiveSession frames the output of an interactive session, which is submitted with a command once the user is
// done rather than returned as the final answer.
func interactiveSession(submitCommand, collaboration, result, onSuccess string) string {
	return `## Interactive Session

This is an interactive session: the user is here with you. ` + collaboration + `

Do not submit on your own. When the user tells you they are done (or runs /vteam-submit), submit ` + result + ` by piping a JSON object to this command:

` + "```" + `
` + submitCommand + ` <<'VTEAM_OUTPUT'
{ ...the JSON object below... }
VTEAM_OUTPUT
` + "```" + `

If the command reports an error, fix the JSON (or the problem it names) and run it again. When it succeeds, vteam ` + onSuccess
}

func indent(text, by string) string {
	return strings.ReplaceAll(text, "\n", "\n"+by)
}
