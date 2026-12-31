# internal/ensuremerge

`vteam ensure-merge`: a deterministic sweep without Claude. Behavior: [`ensure-merge`](https://vteam.leodnlv.com/reference/commands/ensure-merge/).

- Order: finalizes, abandoned sessions, leftover worktrees, tasks of killed runs, then PRs. Worktrees come before their tasks because the `killed` note says what became of the worktree.
- The PR label is removed before the task is reopened. The other way round, a failed removal would reopen the task after every push.
- A stop is checked between PRs; the one being handled is finished.
- A failure on one task is logged and the sweep goes on.
- It runs as the user, never as an agent's identity.
- Review comments alone never reopen a task. The label is the human's approval.
