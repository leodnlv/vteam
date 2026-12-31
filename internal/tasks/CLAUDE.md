# internal/tasks

Everything vteam does with tasks goes through `Manager`. `Aven` runs the `aven` CLI and never touches its SQLite file.
Fields and metadata: [tasks in aven](https://vteam.leodnlv.com/concepts/aven-tasks/). Routing: [triage and routing](https://vteam.leodnlv.com/guides/routing/).

## How aven behaves

- No compare-and-swap. The `task-claim` lock is what stops two agents claiming one task, and it works on one machine only.
- `aven add` promotes inbox tasks of medium priority or higher to `todo`, so `Create` moves them back to `inbox`. If that second step fails, `Create` returns the ref together with the error.
- `aven list --json` leaves out description, metadata, and notes, so `GetIndex` and `ListReady` cost one `aven show` per task (8 at a time).
- Adding a note does not change `updated_at`. That is why only the TUI's Overview uses `DetailCache`; everything else reads fresh.
- `aven edit --label` and `--remove-label` reject unknown labels, so labels are created before use.
- An unknown project or label is an empty list, not an error: aven creates them on first use.

## Rules

- In review means `active` + `pr-url` + no `claimed-by` (`InReview`). The `review` label is a hint for people and decides nothing.
- Every way out of a claim removes the claim metadata.
- vteam writes `found-by` but no other routing key; people set the rest (e.g. `actor`).
- Canceled tasks stay in the index given to agents: canceling means "do not report this again".
- `run`, `vteam status`, and the TUI's task picker share `Candidates` and `PickNext`, so they agree on what comes next.
- The note formats in `notes.go` are read back by the pipeline stats in `internal/status`. Notes already in users' databases have the old format, so a change must still read them.

`aven_test.go` has a round trip against the real `aven` with a temporary `--db`; it is skipped when `aven` is not installed.
