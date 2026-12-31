# internal/reconcile

Recovery rules with three callers that apply them differently on purpose:

| | `vteam clean` | Merge ensurer | TUI (Overview, `c`) |
| --- | --- | --- | --- |
| Unused worktrees | removes all, with their contents | only those of unfinished runs with nothing uncommitted or unpushed | only those of abandoned sessions, asking before unsaved work is lost |
| Local branches | any in vteam's name format that is unused and fully on the remote; lists the ones that are not | that of a worktree it removes, if still at the commit checked out there | with the session's worktree |
| Tasks of dead runs | `todo`, retries unchanged, no note | `todo`, retry + 1, `killed` note | – |
| Interactive sessions | left alone | restarts dead finalizes, abandons those whose window is gone, unless their submit is running | removes abandoned ones |
| Stale locks | breaks them | – | – |

- The merge ensurer counts a retry so that a task whose run is killed every time stops being picked. `vteam clean` is run by a person who decides that.
- Tasks claimed on another host or by a session, `active` tasks without a claim, and tasks in review are never released as orphans.
- A task is read again right before it is released, because its claim may have changed.
- The merge ensurer never removes a worktree the user asked to keep. A run stopped late with "keep worktree" can end as `completed` or `failed`, so its status proves nothing: only `worktreeKept` in the run state protects that worktree.
- A live run is the one whose ID is in its agent's lock (`runstate.FindLive`). Its worktree and branch count as in use, and so do those of sessions that are not settled.
- `vteam clean` removes worktrees before branches, because a branch that is checked out is skipped.
- Abandoning takes the session's `submit` lock and reads the session again: closing the window does not end a submit that is running.

What users see: [`clean`](https://vteam.leodnlv.com/reference/commands/clean/), [`ensure-merge`](https://vteam.leodnlv.com/reference/commands/ensure-merge/).
