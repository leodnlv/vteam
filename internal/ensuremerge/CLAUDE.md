# internal/ensuremerge

`vteam ensure-merge`: a deterministic sweep without Claude. Behavior: [`ensure-merge`](https://vteam.leodnlv.com/reference/commands/ensure-merge/).

- Order: finalizes, abandoned sessions, leftover worktrees, PR claims nobody holds, tasks of killed runs, then PRs. Worktrees come before their tasks because the `killed` note says what became of the worktree.
- It never reopens a task. PRs that need changes are picked by the agents themselves (`internal/followup`).
- A stop is checked between PRs; the one being handled is finished.
- A failure on one task is logged and the sweep goes on.
- It runs as the user, never as an agent's identity.
