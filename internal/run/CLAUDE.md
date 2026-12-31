# internal/run

The orchestration behind `vteam run`, `vteam submit`, and `vteam session finalize`.
Behavior users see: [task lifecycle](https://vteam.leodnlv.com/concepts/task-lifecycle/), [interactive mode](https://vteam.leodnlv.com/guides/interactive-mode/), [reviewer](https://vteam.leodnlv.com/agents/reviewer/), [memory](https://vteam.leodnlv.com/configuration/memory/).

## Work items

- What a run works on is a `work` (`work.go`): `newTask`, `followUp`, `codeReview`, or `taskless`. The rest of the run goes through its methods and never asks which one it has.
- A new kind of work needs a type, and a case in both `pickWork` (new runs) and `restoreWork` (saved sessions).
- `check` runs only on a submit, where the user's session can still correct the output.

## Order of a run

1. Agent lock, then the identity's `Login`: a broken identity must fail before a task is claimed.
2. Pick and claim under the project-wide `task-claim` lock, which is released before Claude starts. PRs that ask for a follow-up go first; their claim is on the PR (`internal/followup`), not on the task.
3. Worktree and branch. The run state is written before either exists: `vteam clean` knows a live run's worktree by the path in its state, and its branch by the run ID.
4. `work.prepare`: a conflicting follow-up merges the PR's base branch. It comes before the prompt, which lists the conflicted files.
5. Prompt, then Claude.
6. `applyOutput` on `context.WithoutCancel`: once Claude has answered, a stop never splits commit → push → PR → task update.
7. `finish`, also not cancellable: release an unsettled task or PR claim, hook, memory, worktree and local branch, pruning. The agent lock is held to the end, because it marks the worktree and branch as in use.

The local branch goes with the worktree only when it is at the commit the run started from or pushed. On a PR branch the worktree has a detached HEAD, so a local branch of that name is the user's and stays.

## How a task is settled

| Ending | Task |
| --- | --- |
| Pushed, with a new or existing PR | in review |
| Pushed, `autoPR` off | `done` |
| Pushed, creating the PR failed | in review with the branch's open PR if there is one, else `backlog` with `branch`. Not `todo`: a retry would redo the work on a new branch |
| Worktree agent changed nothing, or left conflict markers | `todo`, retry + 1 |
| Agent that never pushes | `done` when its status is `completed`, else `todo`, retry + 1 |
| Error, crash, stop | `todo`, retries unchanged |
| `todo` task whose PR is merged or closed | `backlog`; Claude does not run |

A run that picked a PR holds no task, so none of this applies: a push leaves the task in review, nothing to push marks the PR `vteam:stuck`, and any other ending puts the label back. Stops, interactive runs, and failures of Claude itself (e.g. a usage limit) do not count towards `maxRetries`.

- Everything goes through `settle`, which removes the claim in the same update.
- Every PR vteam opens needs a task, because the merge ensurer finds PRs only through tasks. `recordPRTask` creates one for runs without a task.
- Notes, notifications, thread replies, the hook, and memory never fail a run.

## Run states

- A run that fails or is stopped while waiting for the agent lock writes no run state: another run of that agent is working.
- A run that finds no work writes none either, except `idle` after a failure, which ends the failure streak `vteam status` reports.

## Interactive sessions

- Session status: `open` → `submitting` → `submitted`, or `open` → `abandoned` → `removed`.
- A failed submit leaves the session `open` and the task claimed, so everything a submit does must be safe to repeat:
  - `createdTasks` records each task as soon as it exists, so a resubmit does not create it twice.
  - `repliedThreads` records each review thread once its reply is posted. A resubmit does not reply again and only retries a failed resolve.
  - `pushingSha` is saved before a push and becomes `remoteSha`, the lease of the next submit, once it landed. If it is still set, origin is asked. The lease moves only when the branch is at exactly that commit, so someone else's push is never overwritten.
- HEAD past `startSha` publishes even without a `commitMessage`: the user committed by hand.
- Finalize is a detached process because it closes the tmux window that `vteam submit` runs in. It holds a lock in the session directory and records `hookDone` and `memoryDone`, so the merge ensurer can restart one that died.
- A window in the dedicated `vteam-<project>` tmux session is left open: killing a session's last window detaches whoever is attached.
- Follow-ups and reviews use a unique `vteam-session/<runId>` branch, so an abandoned worktree never blocks the PR branch.

## Reviews

- The hidden marker in the posted review (`internal/review`) is the only record that a head was reviewed. There is no local state, and only markers written by the account the agent posts as count.
- `postReview` tries in this order: approving with inline comments, approving with the comments in the body, then the same two without approval. This relies on `PostReview` having posted no review text when it returns an error. On GitLab an approval can survive the fallback to the attempts without approval.
- GitHub and GitLab both reject approving your own PR, so an approving reviewer needs another identity than the agent that opened it.

## Memory

Facts are appended, then the log entry, and only then is an over-budget log compacted. A failed compaction loses nothing. No LLM ever rewrites `facts.md`.

## Tests

`run_test.go` is the integration test for agent → ON_FINISH → MEMORY and the task lifecycle, on `taskstest.Fake`.
Update it when you add a hook or an output field, or change where output goes.
