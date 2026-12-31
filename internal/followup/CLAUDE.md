# internal/followup

Which open PRs ask an `input: "task"` agent for changes, and the claims on them. The run side is `pickpr.go` in `internal/run`.
Behavior users see: [PR follow-ups](https://vteam.leodnlv.com/guides/review-follow-ups/).

- The claim is a local file (`<state>/prs/<number>.json`), not an aven claim: the task stays in review, so tasks that depend on it do not become ready. Like `task-claim`, it works on one machine only.
- It is held while its process is alive, or while the interactive session with its run ID is open or submitting.
- `Release` and `GiveUp` keep the hold until their platform calls are done. Once let go, the claim can be someone else's.
- A claim outlives its run while the PR is still owed something (the label, `vteam:stuck`, a comment). `Recover`, run by the merge ensurer, finishes it.
- The label is recorded in the claim, then removed, before Claude runs. So a label that cannot be removed never starts follow-ups over and over, one added during the run is a new request, and a killed run still gets it back.
- A PR without a task needs both the label and a `reviewFilter` that accepts it: an unlabelled manual PR may still be someone's work in progress.
- `IsStuckComment` recognizes comments already posted on PRs by their wording, so a change to `stuckIntro` must still recognize the old one.
- The comment on a stuck PR never includes the run's error, which may have local details.
