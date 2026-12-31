# Technical debt plan

Findings from an architecture review of vteam (at `adb98db`), looking for unused functionality, legacy code, and convoluted data flows. Each item stands on its own, so different people or agents can take them.

## How to use this plan

- Take one item per branch and PR. Check its dependencies first, and tick it in the list below in the same PR.
- **Observed** means the problem was reproduced or is visible in real state files. **From code** means it was found by reading only: write a failing test first, and close the item if the test shows it is not a problem.
- Find code by function name. The code moves, so there are no line numbers here.
- Follow `CLAUDE.md`: `just test`, `just lint`, and `just build` must pass, and behavior changes need the matching docs, skill, and golden updates.

## Items

| Done | Item | Kind | Depends on |
| ---- | ---- | ---- | ---------- |
| [x] | [A1](#a1-detached-worktrees-are-invisible-to-cleanup) Detached worktrees are invisible to cleanup | Bug | |
| [x] | [A2](#a2-stopping-during-worktree-creation-leaks-the-worktree) Stopping during worktree creation leaks the worktree | Bug | A1 |
| [x] | [A3](#a3-a-failed-pr-creation-marks-the-task-done) A failed PR creation marks the task done | Bug | |
| [x] | [A4](#a4-interactive-sessions-can-get-stuck-or-file-duplicates) Interactive sessions can get stuck or file duplicates | Bug | |
| [x] | [A5](#a5-failed-and-stopped-runs-lose-their-context) Failed and stopped runs lose their context | Bug | |
| [x] | [A6](#a6-a-resubmit-with-a-new-commit-is-rejected-after-a-successful-push) A resubmit with a new commit is rejected after a successful push | Bug | A4 |
| [x] | [B1](#b1-recovery-is-scattered-over-four-places) Recovery is scattered over four places | Data flow | A1, A2, A4 |
| [x] | [B2](#b2-stuck-tasks-are-classified-three-times) Stuck tasks are classified three times | Data flow | |
| [ ] | [B3](#b3-the-runner-struct-mixes-every-mode) The runner struct mixes every mode | Data flow | A2 to A6, C1 |
| [x] | [B4](#b4-the-output-contract-is-written-by-hand-in-several-places) The output contract is written by hand in several places | Data flow | |
| [x] | [B5](#b5-the-overview-mixes-data-with-rendered-text) The Overview mixes data with rendered text | Data flow | |
| [x] | [B6](#b6-loading-tasks-costs-one-process-per-task) Loading tasks costs one process per task | Data flow | |
| [x] | [B7](#b7-platform-detection-is-repetitive) Platform detection is repetitive | Data flow | C1 |
| [x] | [C1](#c1-retire-input-pr) Retire `input: "pr"` | Unused | A1 to A6 |
| [x] | [C2](#c2-delete-code-only-tests-use) Delete code only tests use | Unused | |
| [x] | [D1](#d1-drop-support-for-in-repo-state) Drop support for in-repo state | Legacy | |
| [x] | [D2](#d2-share-one-atomic-write-helper) Share one atomic-write helper | Legacy | |
| [ ] | [D3](#d3-shrink-the-hand-synced-documentation-copies) Shrink the hand-synced documentation copies | Legacy | |
| [x] | [E1](#e1-repeated-failures-are-silent) Repeated failures are silent | Operations | |
| [x] | [E2](#e2-nothing-prunes-run-states-and-logs) Nothing prunes run states and logs | Operations | |
| [x] | [E3](#e3-no-ci-runs-the-tests) No CI runs the tests | Operations | |

## Suggested order

1. **Safety net:** E3, A1 to A6, E1.
2. **Shrink the code:** C1, C2, D1, D2, E2.
3. **Restructure:** B2, B4, B6, and B7 in parallel, B1 and B5 on top of B2, then B3 and D3. B3 touches most of `internal/run` and D3 most of `CLAUDE.md`, so do not run them alongside other work there.

## A. Bugs from convoluted flows

### A1. Detached worktrees are invisible to cleanup

**Observed.**

- **Where:** `CheckoutWorktree`, `ListWorktrees`, `FindOrphaned` in `internal/git/git.go`.
- **Problem:** `CheckoutWorktree` creates worktrees with `--detach`, for PR follow-ups and reviews. `ListWorktrees` only records an entry when it reads a `branch` line, which `git worktree list --porcelain` does not print for a detached HEAD. `vteam status` and `vteam clean` therefore never report or remove these worktrees. A 509 MB leftover review worktree went unreported by `vteam status --all`.
- **Fix:** record every `worktree` entry, with an empty branch when detached.
- **Done when:** a test creates a leftover with `CheckoutWorktree`, and `FindOrphaned` lists it and `CleanupOrphaned` removes it.

### A2. Stopping during worktree creation leaks the worktree

**Observed.**

- **Where:** `prepareWorktree` and `finish` in `internal/run/run.go`; `CreateWorktree`, `CheckoutWorktree`, `ensureCleanPath`, `RemoveWorktree` in `internal/git/git.go`.
- **Problem:** `r.worktree` is set only after creation succeeds, so a stop during `git worktree add` skips the cleanup in `finish`. The interrupted worktree is also left locked. `git worktree remove --force` refuses a locked worktree, and `git worktree prune` keeps its registration even after the directory is deleted.
- **Fix:** remove the path on a non-cancellable context when creation fails, and use `git worktree remove -f -f`. Remove the empty parent directories of a review worktree too.
- **Done when:** tests cover a creation cancelled midway and the removal of a locked worktree, and neither leaves a directory or a registration.

### A3. A failed PR creation marks the task done

**From code.** A test covers failed PR creation only for runs without a task.

- **Where:** `createPR` and `publish` in `internal/run/run.go`.
- **Problem:** `createPR` only warns on an error. `publish` treats the empty `prURL` as "this agent opens no PRs" and sets the task to `done`. The branch is pushed, but there is no PR and the merge ensurer does not track it. An interactive resubmit can hit this too: if the PR was opened but the task update failed, creating the PR again fails.
- **Fix:** tell "no PR wanted" from "PR creation failed". Look for an existing open PR for the branch before giving up. If there is none, do not mark the task done; leave a note naming the pushed branch.
- **Decide:** which status the task gets, given that a retry starts on a new branch.
- **Done when:** tests cover a task run whose PR creation fails and a resubmit whose PR already exists.

### A4. Interactive sessions can get stuck or file duplicates

**From code.**

- **Where:** `Submit` and `Finalize` in `internal/run/interactive.go`; `applyOutput` in `internal/run/run.go`; `internal/cli/session.go`; `sweepSessions` in `internal/ensuremerge`; `internal/session`.
- **Stuck sessions:** if the detached `vteam session finalize` fails or is killed, the session stays `submitting`. The sweep handles only `open` sessions, the TUI cleanup only `abandoned` ones, and `vteam clean` counts the worktree as in use.
- **Duplicates:** `applyOutput` creates tasks one by one. If a later one fails, the session stays open, and submitting again creates the earlier ones a second time.
- **Fix:** let a dead finalize be detected and retried without repeating finished steps. Save the ref of each created task in `session.json`, and skip those on a resubmit.
- **Done when:** tests cover a retried finalize and a resubmit after a partial failure.

### A5. Failed and stopped runs lose their context

**Observed.**

- **Where:** `fail` and `stop` in `internal/run/run.go`; `renderActivity` in `internal/status/pipeline.go`.
- **Problem:** both functions replace the whole `RunState`, which drops `taskRef`, the worktree path, and the branch. The Overview's "picked" count skips runs without a `taskRef`, so it misses every failed or stopped run. In local state, 0 of 1,784 failed or stopped runs had one, although at least 12 of them failed after claiming a task.
- **Fix:** update the status and error on the existing state.
- **Done when:** tests show that a run failing or stopped after the claim keeps its `taskRef` and worktree path.

### A6. A resubmit with a new commit is rejected after a successful push

**Observed** with plain git, while fixing A3.

- **Where:** `Submit` and `fromSession` in `internal/run/interactive.go`; `publish` in `internal/run/run.go`; `Push` in `internal/git/git.go`.
- **Problem:** if `vteam submit` pushes and a later step fails, the session stays open, but its `RemoteSHA` still holds the branch's state from the hand-off. Submitting the same commit again works. With another commit on top, the push lease rejects it.
- **Fix:** record what was pushed in `session.json` and lease the next push on that. Keep rejecting the push when someone else changed the branch.
- **Done when:** a test resubmits with a new commit after a landed push, and another shows that someone else's commit still blocks it.

## B. Convoluted data flows

### B1. Recovery is scattered over four places

- **Where:** `finish` in `internal/run/run.go`, `internal/clean`, `sweepSessions` in `internal/ensuremerge`, `Cleaner` in `internal/session/cleanup.go`.
- **Problem:** each place recovers a different kind of leftover. After a hard kill, a task stays `active` until someone runs `vteam clean`. Abandoned sessions are released only when the merge ensurer runs.
- **Fix:** move the rules into one `reconcile` package that these callers share, and run its safe subset on every merge-ensurer sweep. Never delete unsaved work automatically.
- **Done when:** a hard-killed run's task and worktree recover without a manual command, and each rule exists once.

### B2. Stuck tasks are classified three times

- **Where:** `ReleaseOrphaned` in `internal/tasks/claim.go`, `problems` in `internal/status/status.go`, `boardTasks` in `internal/status/board.go`.
- **Problem:** each one works out dead, missing, foreign-host, and session claims. The last two also both work out routing and exhausted retries.
- **Fix:** put one classifier in `internal/tasks` and use it in all three.
- **Done when:** a table test covers every case and the callers only map its result.

### B3. The runner struct mixes every mode

- **Where:** `runner` in `internal/run/run.go`.
- **Problem:** the struct has about 30 fields. `review`, `followUp`, and `codeReview` are mutually exclusive pointers that many functions switch on, and the names mislead: `review` is `input: "pr"`, while `codeReview` is `input: "review"`. `recordNoChanges` and `settleWithoutPR` duplicate the retry update. The doc comment of `finish` sits on `releaseTask`.
- **Fix:** use one work-item type per mode that owns its checkout, prompt context, and way of applying output. Put the task's settling in one function. Split `run.go` along those lines.
- **Done when:** the mode is chosen in one place and the existing run, review, and interactive tests pass with their assertions unchanged.

### B4. The output contract is written by hand in several places

- **Where:** `outputInstruction` and `interactiveOutputInstruction` in `internal/prompt/prompt.go`, `reviewOutputInstruction` and `interactiveReviewOutputInstruction` in `internal/prompt/review.go`, the schema and validator in `internal/output`, the structs in `internal/model`.
- **Problem:** adding a field means editing up to four prompt templates, the JSON Schema, the validator, and the structs, with nothing to catch a missed one.
- **Fix:** build the prompt templates from shared field definitions, and add a test that the schema and validator accept the same fields.
- **Done when:** a field is described once for all prompts, and the prompt goldens are unchanged.

### B5. The Overview mixes data with rendered text

- **Where:** `LoadOverview` in `internal/status/status.go`, `Board` and `BoardProject` in `internal/status/board.go`, `internal/tui/overview.go`.
- **Problem:** `BoardProject` carries colored strings (`Row`, `Bar`, `Sections`) next to data. Every refresh renders the sections for all projects together and again for each project, although only one scope is shown.
- **Fix:** split loading from rendering: return a snapshot, and render the requested scope from it.
- **Done when:** the board holds no rendered text, and switching scope needs no reload.

### B6. Loading tasks costs one process per task

**Observed.**

- **Where:** `list` in `internal/tasks/aven.go`; `load` in `internal/status/status.go`.
- **Problem:** `aven list --json` leaves out descriptions, metadata, and notes, so vteam runs `aven show` for every task. One `vteam status --all` over two projects made 87 `aven` calls, 83 of them `show`. The TUI repeats that every 30 seconds, and the count grows with every closed task.
- **Fix:** keep task details in memory in the TUI for a few minutes, and let `ctrl+r` read everything again. `updated_at` alone is not a safe cache key: in aven 0.1.51 it does not change when a note is added or a label is edited. `aven export` is not an alternative, because it writes the whole database to a file. A bulk `show` in aven would be simpler still.
- **Done when:** a second Overview refresh with no changes runs no `aven show` for tasks that have been quiet for a while.

### B7. Platform detection is repetitive

- **Where:** `internal/platform/detect.go`.
- **Problem:** `auto` forwards every `Platform` method by hand (13 since C1), so each new method needs another copy. `Detect` and `ReadOrigin` both read and parse the origin remote.
- **Fix:** resolve the client in one place, still only when it is first needed, and build `Detect` on `ReadOrigin`.
- **Done when:** a new `Platform` method needs no forwarding code, and commands that never call the platform still work without a detectable origin.

## C. Unused functionality

### C1. Retire `input: "pr"`

**Decided:** remove it. Start after the A items are merged, because it touches much of `internal/run`.

- **Where:** `InputPR` and `prTriggerLabel` in `internal/config`; `FindReviewablePR` and `ReviewComments` in `internal/platform`; `PRReviewContext` in `internal/model`; its branches in `internal/run`, `internal/prompt`, `internal/session`, and `internal/status`.
- **Problem:** no default template and none of the maintainer's projects use it. For PRs backed by a task, the merge ensurer and task follow-ups cover the same need. The docs suggest the same label for both (`vteam:changes-requested`), so running both would race for it. This mode also does not reject fork PRs, whose head branch is then looked up on origin by name.
- **Trade-off:** removing it loses label-driven fixes on PRs without a task, and breaks the config of anyone who uses it.
- **Fix:** delete the mode and its fields, keep a clear validation error, and update the docs, skills, and JSON Schema.
- **Done when:** no code, doc, or skill offers the mode, and a config that still uses it fails to load with a message saying what to use instead.

### C2. Delete code only tests use

**Observed** with `deadcode`.

- **Where:** `schedule.Merge`, `statedir.Find`, `statedir.Project.Worktrees`, `lock.Break`, `status.RenderAll`.
- **Fix:** delete them with their tests. For `RenderAll`, point its tests at `LoadOverview(...).Lines()`. Also merge `LabelsOnCreate` and `LabelsOnDone` in `internal/tasks/labels.go`, which are identical.
- **Keep:** the test helpers `deadcode` also lists (`execx.Fake`, `gittest`, `golden`, `taskstest`, `log.WithClock`).
- **Done when:** `go run golang.org/x/tools/cmd/deadcode@latest ./...` lists only those helpers.

## D. Legacy

### D1. Drop support for in-repo state

- **Where:** `LegacyWorktreesDir` and `WorktreeDirs` in `internal/statedir`, their callers in `internal/clean` and `internal/status`, `.gitignore`.
- **Problem:** state moved out of the repository, but `clean` and `status` still look in the old `worktreeDir`, and `.gitignore` still lists `.vteam-worktrees/` and the old `vteam/.*` directories.
- **Trade-off:** anyone upgrading from an older version has to remove old worktrees by hand. Say so in the PR.
- **Done when:** nothing in the code, docs, or skills mentions `worktreeDir` as a config key.

### D2. Share one atomic-write helper

- **Where:** `internal/session`, `internal/runstate`, `internal/statedir`, `internal/config/write.go`, `internal/schedule/state.go`, `internal/memory`.
- **Problem:** six packages have their own write-then-rename code. All but `memory` use a fixed `.tmp` name, so two writers of one file can collide.
- **Fix:** move `memory`'s version, which uses a unique temp file, into a small shared package. This prevents broken files, not lost updates: read-modify-write callers still need a lock where that matters.
- **Done when:** all six use the helper.

### D3. Shrink the hand-synced documentation copies

- **Where:** `CLAUDE.md` (84 KB), `skills/vteam/SKILL.md` (41 KB), `docs/src/content/docs/` (103 KB).
- **Problem:** the same behavior is described in all three and synced by hand. It has drifted: `CLAUDE.md` lists a `ListDone` method that does not exist (it is `ListInReview`). `CLAUDE.md` also takes up context in every Claude Code session in this repository.
- **Fix:** keep the rules, the conventions, and a map of the code in `CLAUDE.md`, and link to the docs site for behavior. Reduce the skill the same way, remembering that it is used outside this repository.
- **Done when:** each behavior has one home, and `CLAUDE.md` says which.

## E. Operational gaps

### E1. Repeated failures are silent

**Observed.**

- **Where:** `runAgent` in `internal/run/run.go`, `internal/claude`, `problems` in `internal/status/status.go`.
- **Problem:** 1,780 of 1,953 recorded local runs failed, most of them on DNS lookups while the machine was offline. One agent failed 125 times over 12 days, on network errors and an expired Claude login. `vteam status` showed none of it, and the run state only said `claude exited with code 1`.
- **Fix:** list agents whose last N runs all failed under "Waiting on you", with the last error. Put Claude's own message in the run's error. Consider checking for work before logging in to the bot identity, so an idle offline tick does not fail.
- **Done when:** an expired login shows up in `vteam status` with its actual message.

### E2. Nothing prunes run states and logs

**Observed.**

- **Where:** `internal/runstate`, `internal/runlog`, `internal/clean`.
- **Problem:** one project has about 1,900 run states and 6,450 logs. The Overview reads every run state on each refresh. Most logs are ticks that found nothing to do.
- **Fix:** add retention by age and count. Keep whatever live runs and open sessions refer to, and at least the longest Overview window (7 days).
- **Done when:** old files are pruned automatically, and tests cover what is kept.

### E3. No CI runs the tests

**Observed.**

- **Where:** `.github/workflows/`, which only has `docs.yml`.
- **Problem:** agents open PRs unattended, and nothing checks that they build, pass the tests, or lint before they are merged.
- **Fix:** run `just test`, `just lint`, and `just build` on pull requests and on pushes to `main`. The e2e scripts skip themselves without `aven`, so install it in CI or note the gap in the workflow.
- **Done when:** a PR with a failing test shows a failed check.

## Not planned

- `onFinish`, `resolveThreads`, and `tasks.workspace` are unused in the maintainer's projects, but they are small, documented features.
- The symlink handling in `internal/skill` is migration code for older installs. It is recent, so leave it for a few releases.
