# vteam — Virtual Development Team Framework

## What this project is

A Go CLI (`vteam`) that orchestrates AI agents powered by `claude -p` (Claude Code's headless mode) to autonomously review codebases and implement fixes. The framework manages a task lifecycle (inbox → todo → active → done) in the `aven` task manager, runs agents in isolated git worktrees, and maintains a shared memory file so stateless agent invocations don't duplicate work.

The end user's workflow:
1. Define agent prompts in `AGENT.md` files
2. Run improver — it scans the codebase and writes findings to inbox
3. Triage — move the findings worth fixing from inbox to todo in aven
4. Run coder (on a cron) — it picks up a task, marks it active, implements it in a worktree, creates a branch + PR, and leaves the task in review (`active` with the `review` label) until the merge ensurer sees the PR merged and marks it done

## Architecture

**Core principle: the orchestrator owns all state, Claude owns all intelligence.**

The Go orchestrator handles state transitions — creating worktrees, updating aven tasks, creating PRs. Claude (`-p` mode) handles reasoning — reading code, finding issues, implementing fixes. If Claude crashes mid-run, no state is corrupted because the orchestrator applies changes atomically after Claude finishes.

### How agents run

Each agent is invoked as a `claude -p` subprocess with:
- `--append-system-prompt-file` — the agent's `AGENT.md` content (via temp file)
- `--output-format stream-json` + `--verbose` — real-time streaming of tool calls; the runner accumulates `assistant` text events to extract the final result
- `--allowedTools` / `--disallowedTools` — per-agent tool permissions from `agent.json` (uses the same syntax as native Claude Code CLI flags)
- `--tools` — when `allowedTools` is set, the built-in tools it names (`Bash(git *)` → `Bash`; `mcp__*` entries skipped), so the agent has no other built-in tools. `--allowedTools` alone only pre-approves tools; it does not remove the rest (`claude.BuiltinTools`). MCP servers from the user's Claude Code config are not affected by `--tools`.
- `--json-schema` — agent runs: the JSON Schema of the agent's `AgentOutput` (`output.Schema`), so Claude Code validates the final answer and returns it in the result event's `structured_output`; memory curation: `{ log }` (`prompt.MemoryCurationSchema`). Not hooks
- `--no-session-persistence` — no session clutter

The orchestrator assembles a layered prompt: AGENT.md (role) → optional `--focus` context (priority section) → existing task titles (from aven; left out for `input: "review"` agents) → task content (plus its aven notes, oldest first, under `## Task Notes`), PR review comments, or the PR under review → output format instructions. The prompt is passed via stdin. Claude returns structured JSON as its final output — the orchestrator parses this to create aven tasks, git commits, and PRs.

### Structured output contract

Claude's text output (extracted from the `result` field of the JSON envelope) must be valid JSON matching a single unified `AgentOutput` schema:

```
{ status, summary, content?, filesChanged?, commitMessage?, blockerReason?, memoryUpdate?, memoryFacts?, threadReplies? }
```

All fields except `status` and `summary` are optional. The `content` field is a discriminated union controlled by the `output` field in `agent.json`:

- **`output: "task"`** → `content: { type: "task", body: { title, severity, description, suggestedFix?, files } }` — the orchestrator creates an aven task from the finding.
- **`input: "review"`** → `content: { type: "review", body: { comments: [ { path, line, body } ], approve? } }` (no summary: only the comments are posted; `approve` is offered, and required by the schema, only for agents with `approve: true`) — the orchestrator posts it as a PR review, comment-only unless it approves (see Code review agents). The schema and instructions for these agents leave out `filesChanged` and `commitMessage`. `output.Parse` accepts `review` content from any agent; only review agents act on it.
- **Interactive runs only** → task agents may also return `content: { type: "tasks", body: [ { title, severity, ... }, ... ] }`; the orchestrator creates one aven task per item (`Content.Findings`). `output.ParseInteractive` accepts it; `output.Parse` (headless) rejects it.
- **Default (no `output` field)** → `content: { type: "generic", body: "string" }` — a freeform deliverable (review, analysis, report). The orchestrator passes it through to the ON_FINISH hook via `RunOutcome.content`.

The `filesChanged` and `commitMessage` fields are present only when the agent modified files. The orchestrator commits when `commitMessage` is present and `readOnly` is false.

The optional `memoryUpdate` (string, the rolling log) and `memoryFacts` (string list, durable facts) fields are included in the output format instructions only when the agent has a `MEMORY.md` strategy file. Agents without memory configuration never see them.

The optional `threadReplies` field (`[{ thread, body }]`) is included only when the run is a follow-up on an existing PR with unresolved review threads. The prompt labels the threads `T1`, `T2`, …; Claude replies by label, and the orchestrator maps labels back to platform thread IDs, so Claude never handles real IDs.

The output format instructions are injected into every agent's user prompt by the prompt builder (`outputInstruction` in `internal/prompt`). `prompt.Build` also returns the matching JSON Schema (`Parts.OutputSchema`, from `output.Schema`), which offers `memoryUpdate`/`memoryFacts` and `threadReplies` under the same conditions; the runner passes it as `--json-schema`. The orchestrator parses `structured_output` when present and falls back to the result text otherwise. It validates the output with `output.Parse` (`internal/output`). Unknown keys are ignored, `null` values are rejected. Markdown fences are stripped before parsing as a fallback.

### Interactive runs

`vteam run <agent> --interactive` (or the TUI run dialog's interactive toggle, which passes the flag) hands the prompt to an interactive Claude Code session in a workmux window instead of running `claude -p`. It is per run only: no config field, and cron runs are always headless. It needs `workmux` (checked on PATH up front) and tmux. workmux behavior it relies on (checked against workmux 0.1.271): `open` has no `-a`, so the Claude command goes in a `--config` file's `agent:` (workmux appends `-- <prompt>`); `open` switches to the window when it is in the caller's tmux session, while `--parent-session <name>` creates the window (and the session if missing) without moving the user's client; `list --json` reports `is_open: false` once a window is killed; `remove --force <handle>` removes the worktree, branch, and window.

- **Hand-off** (`run.Run` with `Options.Interactive`, `internal/run/interactive.go`): the task is claimed with `tasks.SessionClaimMetadata` (`claimed-by`, `claimed-host`, `claimed-session=<runId>`, no pid; released with `tasks.SessionClaimKeys`). `prepareSession` creates the local branch with `git.CreateBranch` (fetch + `git branch --no-track`): `vteam/<slug>-<runId>` from `origin/<baseBranch>`, or `vteam-session/<runId>` from the PR branch for follow-ups, `input: "pr"`, and `input: "review"` (pushed to the PR branch with the fetched sha as lease, and unique so an abandoned worktree holding the PR branch never blocks it). `workmux add <branch> --headless --json` creates the worktree; a conflicting follow-up is merged with `MergeBaseBranch` before the prompt is built. Agents without `worktree: true` get one too (`scratch`), and nothing is committed from it. `handOff` builds the prompt with `SubmitCommand` (`<vteam> submit --project <dir> --session <runId>`), which swaps the "Output Format" section for an "Interactive Session" one (`interactiveOutputInstruction`), writes `<state>/sessions/<runId>/` (`session.json`, `system-prompt.md`, `prompt.md`, `workmux.yaml` with `agent: <claude.InteractiveCommand>`), and runs `workmux open <handle> --prompt-file … --config …`. Inside tmux (`Deps.InTmux`, from `$TMUX`, which a TUI-spawned run inherits) the window opens in the user's session and workmux switches to it; outside tmux `--parent-session vteam-<tasks.project>` (`run.TmuxSession`) creates it there and the log says to attach. The run ends with `◆ <agent> handed off to an interactive session` (`Logger.HandedOff`), run state `interactive`, the task still `active`, and the worktree kept; the agent lock is released, so headless runs of the same agent carry on. If the open fails, the run cleans up like any failure (task to `todo`, `workmux remove`, session dir deleted).
- **Submit** (`vteam submit`, `internal/cli/session.go` → `run.Submit`): finds the project (`--project`, or `session.ProjectDir` via `git rev-parse --git-common-dir`) and the session (`--session`, or `session.FindByDir`), refuses anything not `open`, parses stdin (or `--file`) with `output.ParseInteractive` (errors go back to Claude to fix), takes the `submit` lock in the session dir, appends to the hand-off log (`runlog.Open`), and rebuilds the runner from `session.json` (`fromSession`). `applyOutput` runs as headless, plus: HEAD past the session's `StartSHA` with status completed/partial publishes even without `commitMessage` (commits the user made; this also makes a resubmit after a failed push push the earlier commit). On an error the session stays `open` and the task claimed. On success the task is released if unsettled, the session becomes `submitting` with the `RunOutcome`, `memoryUpdate`, and `memoryFacts`, and `schedule.SpawnFinalize` starts a detached `vteam session finalize <runId>` (hidden), which runs the on-finish hook, records the memory facts, runs memory curation, closes the session, and sets `submitted`. A window opened in the user's own tmux session (`Session.InUserSession`) is closed with `workmux remove --force`, which also removes the worktree and branch. A window in the dedicated session is left open and only the worktree (`Git.RemoveWorktree`) and local branch (`Git.DeleteBranch`) are removed, because killing a session's last window ends the session and detaches whoever is attached; the same git cleanup is the fallback when `workmux remove` fails.
- **Abandon**: closing the window without a submit. `ensuremerge.Sweep` first checks `open` sessions against one `workmux list --json`; a handle that is missing or has `is_open: false` gets its task returned to `todo` (only when still `active` under that session's claim; retries unchanged) with a `<agent>: abandoned` note, and the session is marked `abandoned`. The worktree is left for the user; `submit` refuses abandoned and removed sessions.
- **Clean up** (TUI Overview `c`, `session.Cleaner`, `internal/session/cleanup.go`): lists `abandoned` sessions (`Leftovers`) with what removing them would lose: uncommitted changes, HEAD past `StartSHA` (or unreadable), or a worktree already gone. A confirmation popup lists them; when any have unsaved work it offers "clean ones only" (default) or "all, discarding unsaved work". `Clean` re-inspects each session, keeps those with unsaved work unless discarding, runs `workmux remove --force <handle>` and falls back to `Git.RemoveWorktree` + `Git.DeleteBranch`, deletes `system-prompt.md`, `prompt.md`, and `workmux.yaml`, and marks the session `removed`. `session.json` stays so the Overview's pipeline stats keep counting it. It runs as a command off the UI thread and ends with a toast and an Overview refresh.
- `vteam status` has an `Interactive sessions` section (open ones, and abandoned ones whose worktree still exists). `vteam clean` and the status orphan checks treat session worktrees (all but `submitted` and `removed`) as in use and leave session-claimed tasks alone. The TUI sidebar shows `◆N` for an agent's open sessions and lists their handles in the details.
- Detached spawns (`schedule.startDetached`) and the submit command resolve the vteam binary with `execx.Self` (`os.Args[0]` through PATH), so a symlinked binary keeps its name; a `go run` build falls back to `vteam` on PATH in the submit command.

### Memory management

Each `claude -p` call is stateless. Memory is external:

- **Tasks** — stored in aven (local-first SQLite task manager, `aven` CLI must be on PATH). Scoped to the configured `tasks.project` and `tasks.label`; tasks without the label are invisible to vteam. The orchestrator reads tasks via the `TaskManager` interface at prompt-build time and injects a summary of existing task titles, severities, and statuses into every agent's prompt.
- **Deduplication** — The prompt builder calls `taskManager.getIndex()` and includes every non-deleted labelled task, of every aven status (including `canceled`), in the "Existing Tasks" section (`- [<status>] <severity> | <title>`, with `in review` as the status of a task in review). Claude avoids reporting duplicates, so canceling a task in aven acts as "rejected — don't report again". No hashing. aven is the single source of truth.
- **Per-agent memory** — agents can optionally have a `MEMORY.md` strategy file at `vteam/agents/<name>/MEMORY.md`. Memory has two parts (`internal/memory`): durable facts in `<state>/memory/<agent-name>/facts.md` and a rolling log in `<state>/memory/<agent-name>/store.md`. When present, the orchestrator injects both into the prompt (`## Agent Memory` with `### Durable Facts` and `### Recent Runs`). After the main run, the orchestrator appends the agent's `memoryFacts` to `facts.md` itself (one `- ` line each, whitespace collapsed, exact duplicates skipped); no LLM ever rewrites that file, and only humans prune it. If the agent returned a `memoryUpdate`, the orchestrator appends it to `store.md` itself (`memory.AppendLog`) under a heading it builds from the run (`logEntry` in `internal/run/memory.go`): `### <local date and time> · <status> · task "<title>" · reviewed #<n> "<title>" by @<author> · PR <url> · N task(s) created`, then `Focus: <first line>` when the run had a focus. The status is the agent's own (`RunOutcome.agentStatus`) unless the run failed. Only when the log passes its budget of non-blank lines (`memory.maxLines`, default `config.DefaultMemoryMaxLines` = 40) does the orchestrator spawn a small curation agent, which receives the MEMORY.md instructions (system prompt) and the whole log — never the facts — and returns the compacted log (aimed at two thirds of the budget) as `{ log }` through `--json-schema`. vteam rejects an empty compaction or one with under a quarter of the non-blank lines of the log as it was before this run's entry (`memory.CheckCompacted`), keeping the appended log; otherwise it saves the old log to `store.md.prev` and writes the new one (`memory.ReplaceLog`). A compaction still over budget is kept with a warning. Memory files are written through a temp file and a rename, and are local-only (see Local state). Curation failure is non-fatal.

### Local state

Nothing vteam writes at runtime lives in the repository, so nothing needs gitignoring. `internal/statedir` resolves one state root per user: `VTEAM_STATE_DIR`, else `$XDG_STATE_HOME/vteam`, else `~/.local/state/vteam`. Each project gets a directory `<root>/projects/<key>/` (written `<state>` in this file), where `key` is `tasks.project` lowercased with runs of anything but `[a-z0-9._]` turned into `-` (`statedir.Key`); it holds `runs/`, `locks/`, `logs/<agent>/`, `memory/<agent>/`, `sessions/<runId>/`, `worktrees/`, and `schedules.json`. The scheduler's own files are in `<root>/scheduler/` (`cron.pid`, `scheduler.log`).

`<root>/projects.json` registers every project (`{"projects": {"<key>": {"name", "repo"}}}`, written atomically under a lock). Every command that works on a project resolves it with `statedir.Open` (via `openProject` in `internal/cli`), which reads `tasks.project` leniently (falling back to the directory name, as `vteam init` does) and registers it. A key registered to another repository that still uses it is an error (two repositories cannot share an aven project), except that checkouts of one git repository (same `--git-common-dir`, e.g. git worktrees) share the project; the registry keeps the first checkout, which is where the scheduler runs jobs. A key whose repository is gone or switched projects is taken over (the repository moved). When the repository is registered under another key (`tasks.project` was renamed), its state directory moves to the new key unless that one exists already. `vteam projects` lists the registry, flagging repositories that are gone, renamed, or renamed onto a key another repository uses; `vteam projects prune` unregisters the gone ones and deletes their state directories.

Worktrees under the old `worktreeDir` (default `.vteam-worktrees`) stay where they are: `worktreeDir` is no longer a config key (it is ignored), but `vteam clean` and `vteam status` still look for leftovers in it (`statedir.WorktreeDirs`). Paths under the home directory are printed with `~` (`statedir.Short`).

### Worktrees

Agents with `worktree: true` get an isolated git worktree (`git worktree add`) under `<state>/worktrees/`. The git worktree functions refuse a relative worktree directory, so a git command can never run in whatever repository the process's working directory is. `CreateWorktree` fetches `baseBranch` and branches from `origin/<baseBranch>` (not the local branch, which may be stale or hold unpushed commits). Task runs use the branch `vteam/<slugified-title>-<runId>` — aven refs are local and never appear in branch names, commits, or PRs. Claude edits files in the worktree but does not commit — it returns a structured JSON output with a commit message. The orchestrator then runs `git add -A` + `git commit`, pushes the branch, optionally creates a PR (if `autoPR: true`), and cleans up the worktree. A PR opened by a run without a task (e.g. test-writer) gets a receipt task (`recordPRTask` in `internal/run`): created with the commit subject as title, the commit body as description, severity `low`, `found-by=<agent>`, then set straight to in review (`active` with the `review` label) with `completed`/`branch`/`pr-url`, the agent's done label, and a run note. This keeps the invariant that every vteam PR is backed by a task, which the merge ensurer relies on. A failure to record it is logged and does not fail the run. The coder template's `taskFilter` includes `test-writer` so reopened test PRs get picked, and `security-analyst` so its findings get implemented.

`Push` pushes with `--force-with-lease=refs/heads/<branch>:<remoteSha>`. `git.Session`'s remote SHA is `""` for `CreateWorktree` (the branch must not exist on the remote) and the fetched `origin/<branch>` sha for `CheckoutWorktree`, so commits someone else pushed to a PR branch during the run are never overwritten — the push fails and the task returns to `todo`. Transient network errors (`IsTransientPushError`) are retried after 5s and 15s. Before each retry, `git ls-remote` checks whether the dropped push already landed (the lease would reject a re-push of it).

Follow-ups on a conflicting PR merge the PR's base branch into the worktree first (`MergeBaseBranch`, see Task manager → Lifecycle step 5).

Agents with `input: "pr"` use `CheckoutWorktree` to check out an existing PR branch (via `git fetch` + `git worktree add` from the remote tracking branch). Claude edits files and returns a commit message. The orchestrator commits, pushes to the same branch, posts a summary comment on the PR, and removes the `prTriggerLabel`. Discovery is label-based: the orchestrator searches for open PRs matching the `prTriggerLabel`. The user adds the trigger label when they want changes; the orchestrator removes it after the agent pushes. This avoids GitHub's limitation where PR authors cannot submit "Request changes" reviews on their own PRs.

### Bot identity

An agent with `identity` (agent.json) naming an entry of `identities` (vteam.config.json) acts as a GitHub App or as the user of a GitLab access token instead of the user (`internal/identity`, both are an `identity.Account`). `run.NewDeps(cwd, state, cfg, logger, agent)` resolves it (`newAccount`: unknown name, a GitHub App on `platform: "gitlab"`, a GitLab token on `platform: "github"`, an unreadable key, or an unreadable or empty token file is an error before the run starts; with `platform` omitted a mismatch shows up when `Login` calls the API) and builds git and the platform client (`platform.NewWith`) on `identity.Runner`, which wraps `execx.OS` and adds environment variables (`execx.Cmd.Env`, appended to vteam's environment and left out of `Cmd.String`, so never in logs or `execx.Error`): the account's CLI gets its token (`gh`: `GH_TOKEN`/`GH_ENTERPRISE_TOKEN`; `glab`: `GITLAB_TOKEN`); `git push` and `git ls-remote` get `GIT_CONFIG_*` entries that empty `credential.helper` (a rejected token must not fall back to the user's credentials), rewrite origin's URL to `https://<host>/<path>.git` (`url.<https>.insteadOf`, so SSH origins work), and send `AUTHORIZATION: basic <user>:<token>` (`http.https://<host>/.extraheader`; user `x-access-token` on GitHub, `oauth2` on GitLab), plus `GIT_TERMINAL_PROMPT=0`; `git commit`/`git merge` get `GIT_AUTHOR_*`/`GIT_COMMITTER_*` of the account's `Bot` (`Name`, `Email`): on GitHub `<slug>[bot]` and `<user id>+<slug>[bot]@users.noreply.<host>`. Other commands (fetch, worktree, aven) run as the user. `identity.GitHubApp` reads the PKCS#1 or PKCS#8 key (path with `~`, relative to the project), finds origin with `platform.ReadOrigin` (SSH aliases resolved with `ssh -G`), signs an RS256 JWT (`iat` now-60s, `exp` now+9m, `iss` app ID), looks up `GET /repos/{owner}/{repo}/installation` (404 → "not installed" error) and `GET /app` (slug), mints `POST /app/installations/{id}/access_tokens` scoped to the repository, and caches the token until 5 minutes before `expires_at`; the bot's user id comes from `GET /users/<slug>[bot]`. API root is `https://api.github.com`, or `https://<host>/api/v3` for other hosts. Setup failures are not cached. `identity.GitLabToken` uses a token as is (project or group access token, service account, or personal token: GitLab has no app installations to mint from): read once from `tokenFile` (trimmed; `~`, relative to the project). On first use it reads origin, then with the `PRIVATE-TOKEN` header against `https://<host>/api/v4` calls `GET /user` (401 → "rejected" error; author name = `name`, email = `commit_email`, else `email`, else `<id>-<username>@users.noreply.<host>`), `GET /personal_access_tokens/self` (when it answers: an error unless the scopes include `api`; `expires_at` kept), and `GET /projects/<url-encoded path>` (404 → "cannot see" error). `Login` returns the username, plus `(token expires <date>, rotate it)` within 14 days of expiry. The `claude` process never sees the token. `Deps.Identity.Login` runs right after the agent lock in `execute` and logs `acting as <login>`; a failure ends the run before a task is claimed. Interactive submits and finalize build their `Deps` the same way. The merge ensurer and `vteam status` always run as the user.

### Code review agents

Agents with `input: "review"` (requires `worktree: true` and `readOnly: true`) review other people's open PRs and post the review; they never push and create no tasks (`internal/run/review.go`, deterministic helpers in `internal/review`).

- **Pick** (`pickPRToReview`): `Platform.OpenPRs` (GitHub `gh pr list --state open --limit 200 --json …`; GitLab `merge_requests?state=opened`, paginated), then `review.Candidates` with the agent's `reviewFilter`: `authors` (case-insensitive logins/usernames, a GitHub App's bot as `<slug>[bot]`: the GitHub client turns gh's `app/<slug>` into that; empty or missing = anyone), drafts only with `drafts: true`, no PR carrying a `skipLabels` label, no fork PRs (`Fork`: GitHub `isCrossRepository`, GitLab source project ≠ target project), oldest `createdAt` first. For each candidate, `Platform.ReviewBodies` (GitHub review bodies with `user.login`; GitLab non-system notes with `author.username`, oldest first), kept only when written by the account the agent posts as (`reviewerLogin`: its identity's `Login`, first word, else `Platform.CurrentLogin`: `gh api user` / `glab api user`; compared case-insensitively, so a marker posted by anyone else is ignored), is scanned for the marker `<!-- vteam-review agent=<agent> sha=<head> -->` (`review.Marker`, `review.ReviewedSHAs`); a PR whose head SHA was reviewed by this agent is skipped. The platform is the only record, so there is no local review state. The first PR left gets `Platform.PRDiff` (GitHub `gh pr diff --color never`, refs = head SHA; GitLab the MR's `diff_refs` plus `/diffs` assembled into a unified diff) and `OpenReviewThreads`, into `model.CodeReviewContext` (`PreviousSHA` = the agent's last reviewed head, for re-reviews). None left: `no pull requests to review (N open, M match the filter, all reviewed at their head)`.
- **Prompt** (`internal/prompt/review.go`): `## Pull Request Under Review` (number, title, author, branches, head, description, `### Since Your Last Review` on re-reviews, `### Open Review Threads`, and `### Diff` with the patch in a fence, or, over `prompt.MaxReviewPatch` (100 KB), the changed files and a `git diff origin/<base>...HEAD` hint, then `### Commentable Lines` from `Diff.Ranges`), then a review-specific Output Format (`reviewOutputInstruction` / `interactiveReviewOutputInstruction`), and `output.Schema` with `ReviewContent`.
- **Worktree**: `CheckoutWorktree` of the PR branch, like `input: "pr"`; interactive runs branch `vteam-session/<runId>` from it. `applyOutput` posts instead of committing.
- **Post** (`postReview`): nothing for `blocked`/`failed` or missing review content (the PR is picked again next run). `review.ParseDiff` maps each new-side line in a hunk to its old-side line (0 = added); `Diff.Place` puts each comment on its line, or on the nearest commentable line of its file (body prefixed `**Line N:**`); only comments on files outside the diff are folded into the body under `**Comments on lines outside the diff**`. Interactive `Submit` first runs `misplacedComments`, which rejects any comment `Diff.Anchor` cannot place exactly, listing the valid ranges. The body is `review.Body`: `🤖 **vteam <agent>** reviewed <short sha>: N comments` (or `no comments`), folded comments, and the marker (the body is needed even when empty: GitHub requires one for a COMMENT review and the marker records the review); inline comments are `review.CommentBody` (`🤖 **vteam <agent>:** …`). `Platform.PostReview`: GitHub one `POST /pulls/<n>/reviews` (`event: COMMENT`, or `APPROVE` when `CodeReview.Approve`; `commit_id` = head, `side: RIGHT`) through `gh api --input -`; GitLab (when approving, first `GET /approvals` and, unless `user_has_approved`, `POST /approve` with `sha` = head, so a rejected approval posts nothing) a note with the body, then one diff discussion per comment with a `position` (`base_sha`/`start_sha`/`head_sha`, `new_line`, plus `old_line` for unchanged lines), returning the indexes GitLab rejected. An error means nothing was posted: vteam retries with every inline comment folded into the body, then (when approving) without the approval, inline and then folded; if the last attempt fails too, the run fails. Rejected GitLab comments are posted afterwards as one `PostComment` (`review.FailedCommentsNote`). Never requests changes. **Approval**: only with `approve: true` in agent.json, the agent's `approve` verdict true, and status `completed` (a `partial` approval is posted as a comment with a warning). An approving review's headline ends `, approved` and its marker is `<!-- vteam-review agent=<agent> sha=<head> approved -->` (`review.Reviewed` reads it back as a `Record`, setting `CodeReviewContext.PreviousApproved` on re-reviews). A posted review that does not approve, after one that did, calls `Platform.WithdrawApproval`: GitHub dismisses (`PUT …/reviews/<id>/dismissals`) the `APPROVED` reviews written by the posting account (`reviewerLogin`) whose body has the agent's marker (`review.IsMarkedBy`); GitLab `POST /unapprove` when `user_has_approved`. A failed withdrawal is a warning. Both platforms reject approving one's own PR, so an approving reviewer needs a different identity than the agent that opened the PR. Notifies `vteam <agent>: PR reviewed` (or `PR approved`) with `#<n> <title>`. The run outcome's `reviewedPR` and `content` reach the on-finish hook.

### Agent configuration

Each agent is a directory `vteam/agents/<name>/`. `AGENT.md` (required — its presence defines the agent) is the system prompt, plain markdown. All orchestrator behavior lives in an optional `agent.json` next to it:

```json
{
  "$schema": "../../agent.schema.json",
  "model": "sonnet",
  "cron": "0 */6 * * *",
  "worktree": true,
  "input": "task",
  "autoPR": true,
  "prCreateLabels": ["vteam"],
  "memory": { "model": "haiku" },
  "onFinish": { "model": "haiku", "allowedTools": ["mcp__slack__send_message"] }
}
```

- `worktree` (default: `false`) — run in an isolated git worktree, push branch on commit
- `readOnly` (default: `false`) — run in a worktree but skip commit/push/PR (requires `worktree: true`, incompatible with `autoPR: true`). The agent runs freely in the worktree — `readOnly` only prevents the orchestrator from committing and pushing afterward.
- `output` (optional, `"task"`) — controls the `content` type in the unified `AgentOutput` schema. When `"task"`, the prompt instructs Claude to return `content: { type: "task", body: { title, severity, ... } }` and the orchestrator creates an aven task. When omitted, the prompt instructs `content: { type: "generic", body: "string" }`. Independent of `worktree`. Incompatible with `autoPR: true` and `readOnly: true`.
- `input` (optional, `"task"`, `"pr"`, or `"review"`) — `"task"`: pick a ready task routed to this agent (see Task manager → routing), manage task lifecycle; `"pr"`: pick a PR with pending review feedback, check out its branch (requires `worktree: true`); `"review"`: review someone else's open PR and post the review (requires `worktree: true` and `readOnly: true`, see Code review agents)
- `approve` (default: `false`, requires `input: "review"`) — let the agent approve PRs it finds ready to merge and withdraw that approval when a re-review does not approve (see Code review agents → Post)
- `reviewFilter` (optional, requires `input: "review"`) — `{ authors?: string[], drafts?: bool, skipLabels?: string[] }`, non-empty strings; which PRs to review. Omitted = every non-draft, non-fork PR.
- `taskFilter` (optional, requires `input: "task"`) — map of aven metadata key → string, `null` (key missing/empty), or a non-empty list of those. Keys AND, list values OR. E.g. `{ "found-by": ["improver", "security-analyst"] }` or `{ "actor": "mr-reviewer" }`. Omitted = matches every task.
- `prTriggerLabel` — label that signals "this PR needs work" (e.g. `vteam:changes-requested`); the orchestrator discovers PRs by this label and removes it after the agent pushes
- `autoPR` (default: `false`) — create a pull request after pushing
- `cron` — default cron expression (5 fields: minute hour day month weekday). It does not schedule the agent by itself: crons are opt-in per agent (TUI or `vteam cron enable`), and this pattern is only what the TUI dialog and `vteam cron enable` start from
- `model` — Claude model override passed to `claude --model` (alias or full model ID); omit to use Claude Code's default
- `prCreateLabels` — labels applied to created PRs
- `resolveThreads` (default: `false`, requires `input: "task"` and `worktree: true`) — resolve each review thread the agent replied to on a PR follow-up
- `allowedTools` — Claude Code tools the agent may use (same syntax as the `--allowedTools` CLI flag, e.g. `["Read", "Bash(git *)"]`). When set, it is also the agent's whole built-in toolset (passed as `--tools`); an allowlist of only `mcp__*` tools leaves no built-in tools. Omit it for Claude Code's default toolset.
- `disallowedTools` — Claude Code tools the agent may NOT use (same syntax as `--disallowedTools`)
- `memory` / `onFinish` — `{ model?, allowedTools?, disallowedTools? }` for the memory curation agent and the on-finish hook; `memory` also takes `maxLines` (positive integer, default 40), the rolling log's budget of non-blank lines before it is compacted. The `MEMORY.md` / `ON_FINISH.md` file enables the feature; the section only configures it, and a section without its markdown file is a load error.
- `identity` (optional, non-empty string) — name of an entry in `vteam.config.json`'s `identities`; the agent pushes, commits, and calls `gh`/`glab` as that GitHub App or GitLab token's user (see Bot identity). Checked when the run starts, not at load. Omitted = the user's own `gh` login and git credentials.
- `$schema` — ignored by vteam; points editors at the JSON Schema

`config.ResolveAgent` (`internal/config/agent.go`) validates `agent.json` on load with `ParseAgentConfig`, a hand-written validator in `internal/config/check.go` whose messages are pinned by `testdata/golden/agent-config.json`. It is strict: unknown keys are rejected at every level, and cross-field rules (e.g. `readOnly` requires `worktree`) are extra checks in the validator. A missing `agent.json` means all defaults. Any `AGENT.md`, `MEMORY.md`, or `ON_FINISH.md` that starts with `---` is a load error — YAML frontmatter is no longer supported and must be moved to `agent.json` by hand.

`vteam init` writes `vteam/agent.schema.json` (embedded from `internal/config/agent.schema.json`) for editor autocomplete and validation. The JSON Schema cannot express the cross-field rules; only vteam enforces those. It is maintained by hand: when `agent.json` fields change, update it and the validator together. `internal/config/config_test.go` checks that its keys match the validator's and that the dogfood copy at `vteam/agent.schema.json` is identical. `vteam.config.json` contains global settings (baseBranch, platform, tasks, mergeEnsurer, notifications). Add custom agents by creating `vteam/agents/<name>/AGENT.md` — no config changes needed. Agent names must match `^[a-z0-9][a-z0-9._-]{0,63}$` (lowercase, at most 64 characters, no `..`); `ResolveAgent` rejects anything else with `invalid agent name`.

### Task manager

All task operations go through the `tasks.Manager` interface (`internal/tasks/tasks.go`: `ListReady`, `ListDone`, `GetIndex`, `Create`, `Update`, `AddNote`). The only implementation is `tasks.Aven` (`internal/tasks/aven.go`), which shells out to the `aven` CLI — it never touches aven's SQLite file directly. Configuration lives under `tasks` in `vteam.config.json`:

```json
{
  "tasks": { "maxRetries": 3, "project": "my-app", "label": "vteam", "workspace": "optional" }
}
```

- `tasks.project` (required) — aven project; aven creates it on the first `add`. `vteam init` defaults it to the directory name.
- `tasks.label` (default `"vteam"`) — opt-in label. vteam only lists, picks, and dedups against tasks with this label, and creates the label on demand. Humans can queue their own aven tasks for the coder by adding the label.

Agent labels are hardcoded conventions, all defined in `internal/tasks/labels.go`: a created task gets `<tasks.label>-<creating agent>` (e.g. `vteam-improver`), and a task set to `done` or in review gets `<tasks.label>-<finishing agent>` (e.g. `vteam-coder`). They are never removed, so they stay when a task is reopened. `ToAvenLabel` mirrors aven's label normalization (lowercase, runs of non-`[a-z0-9]` → `-`, trimmed) so the label vteam writes is the one aven stores. Each label is created (`aven label create`) before use, because `aven edit --label` and `--remove-label` reject unknown labels.

A task is **in review** when its work is pushed and its PR waits for review and merge: `active` + `pr-url` + no `claimed-by` (`tasks.InReview`). The claim is what separates it from an `active` task a run or session is working on, and humans do not edit claim metadata. The fixed label `review` (`tasks.ReviewLabel`, no prefix) is only a hint for people browsing aven: vteam adds it when a task goes in review, removes it when the task leaves review (claiming removes it too), and the merge ensurer restores it on a waiting task that lost it. `tasks.InReview` ignores it, so a removed or stale label never changes what vteam tracks.
- `tasks.workspace` (optional) — passed as `--workspace` to every aven call.
- `mergeEnsurer.cron` (optional) — default cron pattern for `vteam ensure-merge` (job name `merge-ensurer`), used when its cron is enabled.
- `notifications` (default `true`) — set `false` to disable desktop notifications.
- `identities` (optional) — `{ "<name>": { "github": { "appId": <positive int>, "privateKey": "<path>" } } }` or `{ "<name>": { "gitlab": { "tokenFile": "<path>" } } }` (exactly one of `github`/`gitlab` per name), strict keys (unlike the rest of `vteam.config.json`, whose unknown keys are ignored). See Bot identity.
- `mergeEnsurer.label` (default `"vteam:changes-requested"`) — PR label a human adds to approve the review feedback; see Merge ensurer.

Routing (`MatchesFilter` in `tasks.go`): `ListReady` returns every ready labelled task with its metadata; `run` keeps the tasks matching the running agent's `taskFilter` (no filter = all). There is no fallback agent — a task no filter matches is never picked. Overlaps are allowed — picking runs under a global claim lock (see Lifecycle), so exactly one run gets each task. vteam only writes `found-by`; humans set other keys such as `actor` via `aven edit <ref> --metadata actor=<agent>`. `Candidates` (also in `tasks.go`) applies the filter and the severity/age ordering, and `PickNext` takes the first candidate under the retry limit; `run` and `vteam status` both use `PickNext`, and the TUI's task picker lists `Candidates`.

Mapping: severity `critical/high/medium/low` ↔ aven priority `urgent/high/medium/low` (priority `none` reads as `low`). `found-by`, `retry-count`, `completed`, `branch`, `pr-url`, `merged`, `claimed-by`, `claimed-pid`, `claimed-host` are aven metadata (string values). The finding's description, suggested fix, and affected files become the aven description; affected files are not stored as metadata.

Tasks created from `output: "task"` findings start in `inbox` and are only picked once a human moves them to `todo`. aven promotes inbox tasks with priority medium or higher to `todo` on `add`, so `Create` follows up with `aven edit <ref> --status inbox`.

Lifecycle for `input: "task"` agents:
1. Under the global claim lock `<state>/locks/task-claim` (shared by all agents of the project, held only while picking): `aven list --status todo --ready` (respects aven dependencies and `available_at`), keep tasks routed to this agent, drop tasks with `retry-count >= maxRetries`, sort by severity then oldest (`PickNext`) — pick the first and set it `active` with claim metadata `claimed-by` (runId), `claimed-pid`, `claimed-host`. `vteam run <agent> --task <ref>` (`run.Options.Task`, only for `input: "task"` agents) claims that task instead: it must be in the ready list and match the agent's `taskFilter`, or the run fails without claiming anything; the retry limit does not apply. Once `active`, the task drops out of every other agent's `ListReady`. aven has no compare-and-swap, so the lock is what prevents two agents claiming the same task; it only works on one machine.
2. Commit pushed with a PR (a new one from `autoPR`, or a follow-up push) → in review: `active` + the `review` label, `completed`/`branch`/`pr-url` metadata, the agent's done label, claim metadata removed, all in one `aven edit`. The merge ensurer takes it from there. A commit pushed without a PR (`autoPR: false`) → `done` with `completed`/`branch`. When `autoPR` is on but creating the PR fails, `createPR` looks for an open, non-fork PR of the pushed branch (`Platform.OpenPRs`) and uses it, e.g. on an interactive resubmit whose first submit opened the PR but failed to update the task. With none, `parkTaskWithoutPR` moves the task to `backlog` (not `todo`: a retry would redo the work on a new branch) with `branch` metadata and the claim (and any old `completed`) removed, and the run note names the branch and the error; no notification is sent. `vteam status` lists such a task with the problems under **Waiting on you** (`tasks.PRCreationFailed`: `backlog` with `branch`, without `pr-url` or `completed`), with the branch and the `aven edit` to run once the PR is open, until it gets a `pr-url` or leaves `backlog`. Once that PR is opened by hand and the task is in review, its review row there takes its age from the note of the failed PR creation (`firstPR`). A run without a task only logs the failure.
3. Worktree agent produced no changes → back to `todo` with `retry-count` incremented.
4. Agent that never pushes (`worktree: false` or `readOnly: true`, `settleWithoutPR`) → `done` with `completed` and the agent's done label when its status is `completed`; `partial`/`blocked`/`failed` → back to `todo` with `retry-count` incremented.
5. Any other ending (error, crash, stop) → back to `todo` in `finally`, retries unchanged.
6. Follow-up on an existing PR: when a worktree agent picks a task that already has `pr-url` metadata (typically a task in review that the merge ensurer or a human moved back to `todo`, with a note saying which review comments to apply), the orchestrator looks the PR up (`PullRequest`). If it is merged or closed, the task goes to `backlog` with a note and the agent does not run (remove `pr-url` to start over on a new branch). If it is open, the orchestrator checks out the PR branch with `CheckoutWorktree`, adds an `## Existing Pull Request` section with the PR's unresolved review threads (`OpenReviewThreads`; resolved threads and top-level comments are left out) to the prompt, pushes to that branch, skips `autoPR`, and settles the task as in steps 2–5 with `pr-url` kept (a push puts it back in review). After the push, the orchestrator posts each of the agent's `threadReplies` to its thread (`ReplyToThread`) as `🤖 **vteam <agent>:** <body>` followed by `Fixed in <sha>`, and resolves the thread (`ResolveThread`) when the agent has `resolveThreads: true`. Replies to unknown labels are skipped, replies are dropped when nothing was pushed, and failed replies are logged without failing the run. The run note records `Replied to N of M review threads.` Threads Claude skipped get no reply. If the PR's `mergeable` is `conflicting`, the orchestrator runs `MergeBaseBranch` (fetch + `git merge --no-edit origin/<pr base>`) in the worktree before building the prompt and adds a `## Merge Conflicts` section listing the conflicted files. On commit, MERGE_HEAD makes `git commit` produce the merge commit with Claude's message. If `FindUnresolvedConflicts` still finds `<<<<<<<`/`>>>>>>>` markers in those files, nothing is committed, the run counts as "no changes" (step 3), and the note records the files. A clean merge is pushed even if Claude made no other changes.
7. Every transition out of a run's claim removes the claim metadata. A hard-killed process can leave a task `active`; `vteam clean` returns `active` tasks to `todo` when their `claimed-host` is this machine and `claimed-pid` is dead. Tasks in review, tasks claimed on another host, or `active` without a claim (e.g. set by a human), are left alone; `vteam status` and `vteam clean` do not flag tasks in review.
8. Stopping: SIGTERM (or SIGINT) stops a run, and SIGUSR1 (`runstate.StopKeepWorktreeSignal`) stops it but keeps the worktree. `vteam run` turns SIGUSR1 into a cancel with cause `run.ErrStopKeepWorktree`. A stop cancels the run's context, which kills Claude and any git/aven/gh call in flight. Once Claude has answered, the run switches to `context.WithoutCancel`, so a stop never splits commit → push → PR → `done`; the output is applied in full and the run ends normally. `finish` cleans up on a non-cancellable context: the task goes back to `todo` (retries unchanged) with a `<agent>: stopped` note, the worktree is removed unless kept (`vteam clean` removes a kept one), and the on-finish hook and memory curation are skipped. The run state is `stopped` (like a `failed` one, it keeps the `taskRef`, worktree path, and branch), the log ends with `! <agent> stopped after <elapsed>`, and the process exits with `log.ExitStopped` (143). `runstate.Stop` finds the live run by its agent lock and sends the signal.

### Merge ensurer

`vteam ensure-merge` (`internal/ensuremerge`) is a deterministic sweep, not a `claude -p` agent. It first abandons interactive sessions whose window is gone (see Interactive runs). A task in review only means its PR is open; the ensurer moves it to `done` once the PR merges. It only sees PRs that have a task, so every PR vteam opens must have one (see Worktrees). Under `<state>/locks/merge-ensurer`, it calls `ListInReview` (`aven list --status active`, filtered by `tasks.InReview`, since `aven list` takes one `--label`) and, for each task, calls `PullRequest`. Every transition below removes the `review` label (when the task has it) in the same edit:

- merged → `done` with metadata `merged=true` (never checked again)
- closed → `canceled` + note (canceled stays in dedup, so the finding is not re-reported)
- open with the `mergeEnsurer.label` PR label (default `vteam:changes-requested`) → `RemoveLabel` **first**, then `todo` with `retry-count` removed, then a note. If label removal throws, the task stays in review (a left-over label would otherwise reopen the task after every push).
- open and `mergeable: "conflicting"` → `todo` + note; the coder resolves the conflict (see step 6)
- otherwise (incl. `mergeable: "unknown"`) → nothing, the task stays in review. Review comments alone never reopen a task; the label is the human approval. A waiting task without the `review` label gets it back (a failure is a warning).

Per-task failures are logged and the sweep continues. A stop (SIGTERM) is checked between PRs: the PR being handled is finished on a non-cancellable context (so a removed label always reopens its task), the rest are left for the next sweep, and the command exits 143 with `! merge-ensurer stopped after …`. Its output follows the `vteam run` style: a `Setup` section, a `Pull requests` section with one headline per task plus `PR`/`state`/`action` fields, and a `Result` section with the counts. It runs on a schedule once its cron is enabled like an agent's (job name `merge-ensurer`, default pattern `mergeEnsurer.cron`); logs go to `<state>/logs/merge-ensurer/`.

Whenever the agent returned output (every ending except an error or crash), the orchestrator appends an aven note to the task: `<agent>: <status>`, the agent's `summary`, `Blocker: <blockerReason>` if present, and `PR: <url>` if one was created. A failed note write is logged and does not fail the run. Notes (from runs and from humans) are injected into the prompt the next time an agent picks the task, so retries see why earlier attempts failed.

`GetIndex` and `ListReady` cost one `aven show --full --json` per task (8 concurrent), because `aven list --json` omits description, metadata, and notes. `unknown-project`/`unknown-label` errors from `aven list` are treated as an empty list.

### On-finish hooks

An agent can optionally have an `ON_FINISH.md` file at `vteam/agents/<name>/ON_FINISH.md`. When present, the orchestrator spawns a second `claude -p` call after the agent run completes (both success and failure, but not after a stop). The hook receives a structured summary of the run outcome (status, branch, PR URL, task info, content, error) as its user prompt. When the agent returned `content` in its output, the hook receives it in a `## Content` section — generic content as a string, task content as JSON. This allows hooks to act on the agent's primary deliverable (e.g. post a PR review as a comment).

The ON_FINISH.md content is the hook's system prompt. Its `model`, `allowedTools`, and `disallowedTools` go in the `onFinish` section of `agent.json`. The hook runs in the main project directory (not the worktree) and its failure does not affect the agent run's exit status.

### Notifications

On macOS, `run.Deps.Notifier` (`internal/notify`, `osascript` with the text passed as script arguments; a no-op elsewhere) shows a desktop notification when a run produced something to look at: tasks created from findings (`vteam <agent>: new task` / `N new tasks`, in `applyOutput`), a PR opened (`vteam <agent>: PR created`), an existing PR updated by a follow-up (`vteam <agent>: PR updated`), or a task done after a push without a PR (`vteam <agent>: task done`) — all in `publish` via `notifyPublished` — or a posted review (`vteam <agent>: PR reviewed`, message `#<n> <title>`, in `postReview`). The message is just `<task ref> <task title>` (one line per task); the PR URL is left out. A run that opens a PR for a task sends one notification, and a PR without a task uses its receipt task. Interactive submits use the same `applyOutput`, so they notify too. `notifications: false` in `vteam.config.json` (default on, `Config.NotificationsEnabled`) leaves `NewDeps` with a nil notifier; there is no per-agent switch. A nil notifier sends nothing, and a failed notification is logged as a warning and never fails the run.

### Per-agent memory

An agent can optionally have a `MEMORY.md` file at `vteam/agents/<name>/MEMORY.md`. This defines the memory curation strategy — how the rolling log is compacted once it passes its line budget.

The MEMORY.md content is the curation agent's system prompt for the rolling log, e.g.:

```markdown
Keep a running list of areas scanned.
When compacting, drop the oldest entries first.
```

What counts as a durable fact is the agent's call, so that guidance goes in `AGENT.md` (the default templates end with a `## Memory` section), and the output instructions explain `memoryUpdate` vs `memoryFacts`. Facts are appended in the `Memory` section of the run log, before curation.

Its `model`, `allowedTools`, and `disallowedTools` go in the `memory` section of `agent.json`. Memory data is stored in `<state>/memory/<agent-name>/facts.md` and `store.md`. Facts and the log entry are recorded after each agent run, and the curation agent runs when the log is over budget (an interactive session's in `vteam session finalize`, not on a stop); failures do not affect the agent run's exit status. `vteam status` warns under **Waiting on you** when an agent's `facts.md` has more than `memory.FactsWarnLines` (50) non-blank lines.

## Claude Code skills

Skills live in `skills/` and are embedded in the binary (`skills/skills.go`, `go:embed *`; a new directory with a `SKILL.md` is picked up automatically). `vteam skill install` (`internal/skill`) copies them as plain files into `~/.claude/skills/`, or with `--pi` into the pi coding agent's skills directory (`$PI_CODING_AGENT_DIR/skills`, default `~/.pi/agent/skills`), so they can be committed with the rest of a configuration. Each copy has a `.vteam-skill` file with the hash of the files vteam wrote: a copy that still matches it is updated or uninstalled, anything else (edited, or not written by vteam) is kept unless `--force`. Symlinks older versions created (absolute, to `skills/<name>` in a directory with `cmd/vteam`, or one that no longer exists) are replaced or removed; any other symlink is kept unless `--force`. A symlink's target is never touched. Re-run the install after upgrading vteam. After editing a skill, `just dev skill install` installs the edited version. See `skills/SETUP.md` for setup.

### `/vteam` — context injection

A non-interactive skill (`skills/vteam/SKILL.md`) that injects full vteam knowledge into the current Claude Code session. No questions, no output — it loads background context so Claude can assist with vteam configuration, agent authoring, and troubleshooting from any project.

### `/vteam-submit` — submit an interactive session

`skills/vteam-submit/SKILL.md` (user-invoked) tells Claude to write the session's `AgentOutput` following the prompt's "Interactive Session" section and pipe it to the `vteam submit` command found there, retrying on validation errors.

### `/create-vteam-agent` — agent scaffolding

An interactive skill (`skills/create-vteam-agent/SKILL.md`) that scaffolds new vteam agents. It walks through clarifying questions (input mode, output mode, worktree, tools, memory, hooks, model, cron) and generates `agent.json` + `AGENT.md` + optional `MEMORY.md` / `ON_FINISH.md` files.

**The skill must stay in sync with the codebase.** When any of the following change, update the skill accordingly:
- `agent.json` fields (added, removed, renamed, new validation rules) in `internal/config`
- The `AgentOutput` type or `content` union in `internal/model` and `internal/output`
- How prompts are assembled in `internal/prompt`
- `memory` / `onFinish` section fields
- New agent capabilities or orchestrator behaviors that affect what questions the skill should ask

## Project structure

```
skills/
├── skills.go                     Embeds the skill directories into the binary
├── vteam/
│   └── SKILL.md                  Context injection skill — loads vteam knowledge into any session
├── create-vteam-agent/
│   └── SKILL.md                  Interactive skill for scaffolding agents
└── vteam-submit/
    └── SKILL.md                  Submits an interactive session's output with `vteam submit`
cmd/vteam/
├── main.go                       Entry point; calls cli.Main
├── main_test.go                  testscript e2e harness (fake claude/gh/workmux, real aven on a temp db)
└── testdata/script/*.txtar       e2e scripts: init, errors, failed run, full lifecycle, stopped runs, interactive sessions, central state, PR review
internal/
├── cli/                          Cobra commands (projects.go: vteam projects); wires real dependencies into the packages below
├── model/                        Shared types (tasks, AgentOutput, Content union, PRs, run outcome)
├── ansi/                         ANSI painters per palette role (TTY / NO_COLOR / FORCE_COLOR aware) and Strip
├── palette/                      Color roles (brand, muted, ok, warn, …) → ANSI number or hex; the one place to restyle the CLI and TUI
├── log/                          Run output formatting: Logger (sections, elapsed-time gutter, glyphs, tool lines) and Format* helpers
├── runlog/                       Per-run log file under <state>/logs/<agent>/ (ANSI-stripped copy of the Logger output)
├── runstate/                     Per-run state JSON under <state>/runs/; live-run discovery from agent locks; stop signals (Stop)
├── lock/                         Advisory file locking (atomic mkdir, stale detection)
├── execx/                        Runner interface for every subprocess (aven, git, gh, glab) + Fake for tests
├── identity/                     Bot identities (GitHub App installation tokens, GitLab access tokens), a Runner that gives gh/glab/git push/commit the bot's credentials
├── config/                       vteam.config.json + agent.json validation, agent resolution, embedded agent.schema.json
├── cron/                         5-field cron parser and next-fire computation
├── output/                       Parses Claude's AgentOutput (fence stripping, JSON extraction)
├── prompt/                       Assembles layered prompts + output format instructions
├── claude/                       Spawns claude -p, renders stream-json, tool-line descriptions
├── tasks/                        Manager interface, labels, claims, routing/pick order, Aven implementation
│   └── taskstest/                In-memory Manager fake
├── git/                          Git worktree create/checkout/merge/push/remove/cleanup
│   └── gittest/                  Temp-repo helpers for tests
├── platform/                     Platform interface; GitHub (gh) and GitLab (glab) PRs, threads, labels; detection from the origin remote
├── run/                          vteam run <agent> — main orchestration flow on injected Deps; interactive hand-off, Submit, Finalize
├── session/                      Interactive session state under <state>/sessions/<runId>/; find by id or worktree dir; abandoned-session cleanup
├── memory/                       Agent memory files under <state>/memory/<agent>/: append-only facts.md, store.md log compacted over budget
├── notify/                       Desktop notifications (osascript on macOS, no-op elsewhere)
├── workmux/                      workmux CLI client (add --headless, open, list, remove) for interactive runs
├── review/                       Code review agents: PR candidates by reviewFilter, review markers, diff line anchoring, review text
├── ensuremerge/                  vteam ensure-merge — record merges, cancel closed PRs, reopen labelled/conflicting PR tasks
├── schedule/                     vteam cron — enabled-cron state, long-lived scheduler, detached scheduler/run spawning, Scheduler section
├── status/                       vteam status — running agents, scheduler, next picks, tasks needing attention; pipeline stats for the TUI Overview
├── tui/                          vteam (no args) — bubbletea/lipgloss TUI: Agents (log viewer, run/cron actions), Overview, Info, About tabs
├── clean/                        vteam clean — remove unused worktrees, stale locks, orphaned active tasks
├── scaffold/                     vteam init — scaffold vteam/ in any project
│   └── templates/                Embedded templates: <agent>.agent.json/.agent.md/.memory.md for the five default agents, vteam.config.json
├── skill/                        vteam skill install/uninstall — copy the embedded skills into Claude Code's or pi's skills directory
├── slugify/
├── statedir/                     State root, per-project state directories, the projects.json registry (Open, List, Prune)
└── golden/                       Loads testdata/golden/*.json in tests
testdata/
├── golden/                       Table-driven test cases shared by several packages
└── claude/                       stream-json fixtures replayed by the claude runner tests
docs/                             User documentation site (Astro Starlight + Lucode theme, run with bun); deployed to GitHub Pages at vteam.leodnlv.com by .github/workflows/docs.yml on pushes to main that touch docs/
├── astro.config.ts               Starlight + Lucode: site title, header links, sidebar, footer
├── src/content/docs/             One MDX page per topic: start/, guides/, agents/, configuration/, concepts/, reference/
├── src/styles/theme.css          Lucode color overrides mirroring internal/palette (dark = palette values on the screenshot's #222332 background, light = darker shades); update both together
├── public/images/                Screenshots (README links tui-agents.png from here)
└── public/CNAME                  Custom domain vteam.leodnlv.com for GitHub Pages
```

## Commands

```
just build          # go build -o dist/vteam ./cmd/vteam
just install        # go install ./cmd/vteam (into $(go env GOBIN), usually ~/go/bin)
just dev <args>     # go run ./cmd/vteam (e.g. just dev run improver)
just lint           # go vet + golangci-lint
just test           # go test -race ./...
just cover          # statement coverage
just clean          # rm -rf dist/
just docs           # docs site dev server (cd docs && bun run dev)
just docs-build     # build the docs site into docs/dist
```

### CLI commands

```
vteam                                   # interactive TUI (Agents / Overview / Info / About), opens on Agents; prints help outside a terminal or a vteam project
vteam init                              # scaffold vteam/ directory
vteam run                               # list available agents (hidden from --help)
vteam run <agent>                       # run a specific agent (hidden from --help)
vteam run <agent> --focus "..."         # run with priority context injected into the prompt
vteam run <agent> --task <ref>          # input: task agents: claim this task instead of the next by priority
vteam run <agent> --interactive         # open the prompt in an interactive Claude session in a workmux window
vteam submit                            # submit an interactive session's AgentOutput (stdin) and close it
vteam status                            # show running agents, scheduler state, next picks, tasks needing attention
vteam status --all                      # every registered project in one set of sections, rows tagged by project (works outside a project)
vteam clean                             # remove worktrees no running agent uses, break stale locks, release orphaned active tasks
vteam ensure-merge                      # record merged PRs, cancel closed ones, reopen labelled or conflicting PR tasks (hidden from --help)
vteam cron enable <agent> [expr]        # enable an agent's (or merge-ensurer's) cron; expr defaults to agent.json's cron
vteam cron disable <agent>              # disable it
vteam cron start                        # start the one scheduler for the enabled crons of every project (foreground, works anywhere)
vteam projects                          # list registered projects, their repositories, and state directories
vteam projects prune                    # forget projects whose repository is gone and delete their state
vteam skill install                     # copy vteam's skills into ~/.claude/skills/ (--pi: pi's skills directory; --force: overwrite edited ones)
vteam skill uninstall                   # remove them again (same flags)
```

`run` and `ensure-merge` are `Hidden` cobra commands: the TUI is the front door, but the scheduler and the TUI spawn them as subprocesses (`schedule.JobCommand`, `schedule.SpawnRun`), and scripts, system cron, and the e2e tests call them directly, so they must keep working. `vteam status` also covers what `cron status` used to show (the `Scheduler` section).

Crons are opt-in per agent. The enabled ones are local state in `<state>/schedules.json` (`{"jobs": {"<name>": {"cron": "<expr>"}}}`, written atomically by `schedule.Enable`/`Disable`), so a project rename or prune carries them along. The `cron` in `agent.json` and `mergeEnsurer.cron` are only default patterns (`schedule.DefaultCron`). The job name `merge-ensurer` runs `vteam ensure-merge`; any other name runs `vteam run <name>` (`schedule.JobCommand`). `FindJobs` returns the enabled jobs of every registered project whose repository still uses it (`ProjectJobs` for one project), skipping jobs whose agent no longer loads. A job's ID is `<project key>/<name>` (`Job.ID`).

`vteam cron start` runs a foreground process that schedules the enabled crons of every registered project; there is one scheduler per user, not per project (parsed by `internal/cron`: 5 fields, ranges, steps, lists, month and weekday names, `7` = Sunday, day-of-month and day-of-week OR'ed when both are set; `L` and `#` are not supported). It refuses to start when none are enabled. It rereads the registry and every project's `schedules.json` on every wake, at least every `PollInterval` (2s), and logs `cron enabled`/`changed`/`disabled` in its Activity section; a new or changed cron counts its next fire from the moment it was picked up. When no cron is enabled and no child is running it logs `no crons enabled, stopping` and exits, so the scheduler the TUI started does not outlive the last cron (this applies to a foreground one too). Each agent run spawns a subprocess (`vteam run <agent>`) in the project's repository, and its Activity lines name jobs by ID. If an agent is still running when its next cron tick fires, the tick is skipped. The scheduler discards the child's stdout/stderr because the child writes its own log; it picks that log's path itself and passes it in the `VTEAM_RUN_LOG` env var (honored by `runlog.Start`), so it can print the exact file. Its output uses `internal/log`: a banner, the same `Scheduler` section as `vteam status` (`RenderScheduler`), then an `Activity` section with a wall-clock gutter (`UseWallClock`) logging each job start (with its log path), finish, failure, stop (a child that exits 143), and skipped tick. It writes its pid to `<root>/scheduler/cron.pid` and refuses to start while that pid is alive; the file is removed when it exits. Stop with Ctrl+C, which SIGTERMs running children (stopping because no crons are left waits for them instead). `RenderScheduler` shows `running`, `not running, crons paused` (enabled crons, no scheduler), or `not running` plus `no crons enabled`; given a project it lists that project's crons by name, otherwise every project's by ID.

`schedule.StartDetached` starts `vteam cron start` in its own session (`Setsid`) with output appended to `<root>/scheduler/scheduler.log`, and `schedule.SpawnRun` starts one `vteam run <agent>` / `vteam ensure-merge` the same way with `VTEAM_RUN_LOG` set. The TUI uses both, so its runs and scheduler keep going after it quits. Default patterns are written by `config.SetAgentCron` / `SetMergeEnsurerCron` (`internal/config/write.go`), which keep key order and rewrite the file with two-space indentation (creating `agent.json` when missing).

`vteam status` (`internal/status`) reads only local state plus one `GetIndex` and one `ListReady`: `runstate.FindLive` turns live agent locks in `<state>/locks/` (except `task-claim`) into running jobs, each with its newest `<state>/runs/` state started before the lock (`runstate.FindLatest`; none when that run ended before the lock was taken) for the worktree path; status matches them to `active` tasks by `claimed-pid`/`claimed-host`; `cron.pid` gives the scheduler state; `PickNext` per `input: "task"` agent gives the next pick (`input: "pr"` agents show their trigger label, `input: "review"` agents their `reviewFilter.authors`; status never calls the platform). It also lists tasks in review (Awaiting merge), then a **Waiting on you** section: load errors, unroutable, retry-exhausted, and orphaned `active` tasks, worktrees under `<state>/worktrees/` (and the legacy `worktreeDir`) no running job uses (`git.FindOrphaned`, which compares real paths), agents whose memory `facts.md` passed 50 lines (prune by hand), and then the 5 oldest inbox tasks (triage, age from `created_at`) and open PRs (review, age from the first `PR: <url>` note, else `completed`), flagged `!` after 24h. `vteam clean` removes exactly those worktrees (`git.CleanupOrphaned`), so it is safe to run while agents work.

`vteam status --all` (`status.RenderAll`, via `loadAllStatus` in `internal/cli`) shows the same sections as `vteam status`, but each one merges every registered project: projects load concurrently, and with more than one project every row starts with the project name (padded, one color per project from `projectColors`). It opens with a **Projects** section: one row per project with a `▌` tick in the project's color, its repository, a 24-cell bar of its in-flight tasks (`projectBar`: inbox, todo, active, PR open, painted as in Tasks created; `░` when none), and a tally (`projectStatus.summary`: running jobs, problems, inbox tasks to triage, open PRs, enabled crons, or `idle`), led by `●` when something runs, `!` when it has problems, and `✗ … failed to load` for a project that could not be loaded. The `Scheduler` section lists every project's crons by ID. **Waiting on you** lists each project's problems, then the 10 oldest triage/review tasks of all projects together (`allWaitingLimit`; `vteam status` shows 5). A project whose config or tasks fail to load becomes a `✗ <project>  <error>` line there. Projects whose repository is gone or renamed are left out.

`vteam` with no arguments opens the TUI (`internal/tui`, bubbletea v2 + lipgloss v2) on the alternate screen, starting on the Agents tab, when stdin and stdout are terminals and `vteam/` exists; otherwise it prints help (plus a `vteam init` hint when `vteam/` is missing). It is driven by the keyboard: `1`-`4` switch tabs, `t` switches the Overview's pipeline stats window, `h`/`l`, `⏎`, and `p` drive the Overview's pipeline board, `j`/`k`, `ctrl+d`/`ctrl+u`, `gg`/`G` scroll, `ctrl+r` refreshes, `?` toggles a help overlay, `q`/`ctrl+c` quit. Every binding is a `key.Binding` in `internal/tui/keys.go`; key handling, the footer hints, and the help overlay (bubbles `help`) all read them, and the scrollable panes are bubbles `viewport`s. The mouse wheel also scrolls (`handleWheel`, cell-motion mouse mode): the help overlay when open, otherwise the active tab's pane (on Agents, the log pane, wherever the pointer is; reaching its bottom resumes following). Dialogs ignore it, and clicks do nothing. Mouse reporting means the terminal's own text selection needs a modifier (Shift in most terminals, Option in iTerm2/Terminal.app). The header shows the tabs and, top right, the aven project (`tasks.project`, or the directory name when the config fails to load), the task label, and the git branch.

- **Agents** — a sidebar of every agent, the merge ensurer, and any other name with a `<state>/logs/<name>/` directory (`tui.LoadAgents`), showing live runs from agent locks and each agent's details. The log pane shows the selected agent's newest run log, re-read every 500ms when its size or mtime changes, recolored by line glyph and wrapped with a hanging indent (`w` toggles wrap). It follows the end of the log until you scroll up; `G` or scrolling to the bottom resumes. `p`/`n` step to the previous/next run, and the title's `run i/n` turns yellow on an older run. `l`/`enter` focus the log, `h`/`esc` the sidebar, and `tab`/`shift+tab` toggle between them. `space`/`a` opens an action menu for the selected agent (`internal/tui/actions.go`), and each item also has its own key. `r` opens the run dialog, a summary card with one row per part of the run, each led by the key that changes it: `t` task (only for `input: "task"` agents), `f` focus, `i` mode (headless / interactive, which passes `--interactive`). `⏎` runs (`Deps.RunOnce` → `schedule.SpawnRun` with `schedule.RunOptions`), `esc`/`q` cancels. `f` opens a focus editor (bubbles `textarea`; `⏎` saves, `shift+⏎`/`alt+⏎`/`ctrl+j` adds a line, `esc` discards, pastes are accepted); the summary previews its first 3 lines, and the trimmed text is passed as `--focus` (empty means a normal run). For `input: "task"` agents, `Deps.TaskChoices` (`tui.LoadTaskChoices`: `ListReady` → `tasks.Candidates`) loads in the background when the dialog opens; the task row shows Auto and the task `PickNext` would take, or the picked task. `t` opens the task dialog (`internal/tui/taskpicker.go`): a filter (typing matches title, ref, or found-by), Auto plus the matching tasks with severity, title, `retries N` (at `maxRetries`), `PR follow-up`, and the ref, and a detail pane for the highlighted row (found-by, retries, the first lines of the description). `↑`/`↓` or `ctrl+p`/`ctrl+n` move, `⏎` chooses (Auto passes no `--task`; any other row passes its ref as `--task`), `esc` keeps the earlier choice. The visible rows shrink with the window height and scroll with `↑ N more`/`↓ N more`. A listing error is shown in the dialog and Auto still runs. The merge ensurer takes no focus, so for it the dialog is a plain confirmation. `c` opens the cron dialog, prefilled with the enabled pattern, else the default, else `0 * * * *`. The dialog uses a bubbles `textinput` (readline keys, pastes accepted) and shows the pattern in words (`describeCron`), the next 3 fires, or the parse error; `tab` toggles saving it as the default. `⏎` enables it (`Deps.EnableCron`, plus `Deps.SaveCron` when saving), then starts a detached scheduler (`Deps.StartScheduler`) if none runs. `x` ("Stop run…" in the menu, disabled while the agent is idle) opens the stop dialog (`Deps.StopRun` → `runstate.Stop`): for a worktree agent it offers "Stop and remove worktree" (SIGTERM) and "Stop and keep worktree" (SIGUSR1), chosen with `j`/`k` and `⏎`; for other agents and the merge ensurer it is a plain confirmation. `s` stops the cron. `S` starts the scheduler when crons are paused. An agent with an enabled cron shows `◷` in the sidebar, `cron`/`next` in its details, and a line above the log. All three turn yellow "paused" when no scheduler runs. Results and errors show as a 5s toast in the footer, which also counts `◷ N on cron` / `◷ N paused`. While a dialog is open it gets every key except `ctrl+c`.
- **Overview** — `vteam status --all` (`status.LoadOverview` over every registered project, which `RenderAll` wraps: an `Overview` with the banner, the Projects section, the other sections, and a `Board`) without its banner, laid out as Projects (drawn by the TUI from `Board.Projects` under an `All projects` row, the scoped project, or that row, highlighted), a **Pipeline** board (`internal/tui/overview.go`), then the other sections. The board (`internal/status/board.go`) is a local snapshot: `BoardTask`s in four stages: Needs you (with a `Need`: inbox tasks to triage, tasks in review, and stuck tasks: todo at max retries or matching no `taskFilter`, active with a dead or missing claim), Queued (the other todo tasks), Working (claimed active tasks), and Done (merged, PR closed, rejected, or done without PR, only those whose last recorded activity, the newest note, `completed`, or creation, falls in the pipeline window); backlog left out. Each carries claim (headless or interactive), ready, routed, retries, and next pick of which agents. `BoardAgent`s have a `Role` from agent.json (finder `output: "task"`, builder `input: "task"`, author `autoPR`, reviewer `input: "review"`, fixer `input: "pr"`, ensurer the merge ensurer, other) and state (running, interactive, cron with next fire, manual). The TUI draws one pane per stage (title chip `<Stage> <count>`, summary lines, claims at the bottom; `─▶` arrows, yellow into the human gate Queued); agents are not drawn on the board, only claimed tasks in Working and the next cron fire of the reviewers (Needs you), builders (Queued), and merge ensurer (Done). The stage dialog groups Needs you by need and Done by outcome. `h`/`l` (`←`/`→`, `tab`/`shift+tab`) move the focus, `⏎` opens a dialog (`dialogStage`) listing the focused stage's tasks with details (`j`/`k` move, `h`/`l` switch stage, `esc` closes), `p`/`P` cycle the scope through all projects and each one; a scoped project narrows the pipeline and every section below it to that project (`BoardProject.Sections`: its own sections, rows still tagged with the project name, with up to 5 waiting tasks). No platform calls: PRs without a task and review states are not shown. The Overview is refreshed every 30s (a refresh starts only after the previous one finished; a failed refresh keeps the last frame and shows the error in the footer; `ctrl+r` and `t` restart the refresh loop, and results or ticks of a retired loop are dropped by a generation counter). `c` opens the cleanup of abandoned interactive sessions of the project the TUI was opened in (see Interactive runs → Clean up); with none it shows a toast instead. Dialogs render over any tab, though only the Agents tab and this one open them. The TUI passes the pipeline window (7d by default, `t` toggles 24h) to `LoadOverview`, which appends the pipeline sections (`internal/status/pipeline.go`); `vteam status` and `vteam status --all` pass zero and do not show them. They cover all projects together, or only the scoped one. They use only recorded timestamps, reusing the indexes already loaded plus `runstate.List` and `session.List`: **Tasks created** (tasks created in the window, one stacked bar per `found-by` (or "by hand") showing each task's current stage: merged, done, PR open, active, todo, backlog, inbox, PR closed (`canceled` with `pr-url`), rejected), **Activity** (counts and a bar for created, picked (run states with a `taskRef`; a run after the task's first PR is a follow-up), PR opened, sent back and PR closed (merge-ensurer note headlines), and interactive sessions). A PR's open time (`firstPR`) is the first note with a `PR: <url>` paragraph, or, for a task with a `pr-url`, with a `tasks.PRFailedParagraph` naming its current `branch` (the PR was opened by hand after vteam failed to create it), falling back to `completed`. Triage and merge times are not recorded anywhere, so they are not shown. Note formats are shared through `internal/tasks/notes.go` (`NoteHeadline`, `PRParagraph`, `PRFailedParagraph`), which the run and merge-ensurer notes use.
- **Info** — the project, `vteam.config.json`, scheduler state and enabled-cron count, and each agent's `agent.json` settings (model, input/output, enabled cron and next run or `off` with its default, flags, `taskFilter`, allowed/denied tools).
- **About** — vteam's description, its three principles (the codebase improves unattended, agents keep learning, humans intervene at triage and code review), the author, and the license (`internal/tui/about.go`).

`status` builds its output as lines with the `Format*` helpers in `internal/log`, and the TUI's Overview shows the same lines, so they look the same as `vteam run` output.

Every `vteam run <agent>` writes a log file for that run at `<state>/logs/<agent>/<ISO-timestamp>.log` (`internal/runlog`), whether it was started by hand or by the scheduler. Every line the run's `log.Logger` prints is also written to the file, ANSI colors stripped, including the final error. `vteam run` output goes through `internal/log`: sections (`Setup`, `Agent: <name>`, `Result`, `On-finish hook`, `Memory`, `Cleanup`), an elapsed-time gutter, and glyphs per line kind (`•` step, `❯` Claude text, `⚙` tool call, `✓`/`!`/`✗`). `internal/claude` renders tool calls (`DescribeTool`), failed tool results, and an exit line with duration, turns, and `total_cost_usd`. In a TTY, `Logger.ToolCall` cuts tool inputs to one line on the terminal and writes the full input to the log file. Logging starts after the agent is resolved, so an unknown agent name creates no file.

## Before submitting changes

All three must pass before any commit or PR:

1. **`just test`** — all Go tests must pass (with `-race`)
2. **`just lint`** — no `go vet` or golangci-lint issues
3. **`just build`** — clean compilation to `dist/vteam`

## v1 scope and constraints

- Ships with five default agents (`improver`, `security-analyst`, `coder`, `test-writer`, `reviewer`). The `reviewer` template (`input: "review"`, `opus`, a phased prompt: change and ticket, full files, the CI config for the changed paths read without running repository scripts, findings tagged 🔴/🟡/🔵 as inline comments only, no summary, no `approve`; tools: read, git, `Agent`, `go vet`, no script runners because they would run PR-controlled code unattended, `reviewFilter.authors` empty for the user to fill in, `skipLabels: ["no-bot-review"]`) posts through the user's `gh`/`glab` login. Custom agents supported by creating `vteam/agents/<name>/AGENT.md`.
- Bot identities are GitHub Apps on GitHub and access tokens (project, group, service account) on GitLab. vteam does not rotate GitLab tokens; it warns in the run log two weeks before one expires.
- Supports both GitHub (`gh`) and GitLab (`glab`). `platform` in `vteam.config.json` is optional: when omitted, `platform.New` returns a client that, on its first call, detects the platform from the `origin` remote's host (`platform.Detect`: `github.com`/`gitlab.com` or a host containing `github`/`gitlab`, SSH aliases resolved with `ssh -G`) and fails with a hint to set `platform` when the host says neither.
- No Slack integration yet.
- No `--max-budget-usd` caps on agent runs.
- Requires the `aven` CLI on PATH for task management.
- Interactive runs require `workmux` and tmux.
- Go 1.27+ (see `go.mod`), single binary. Installed with `go install github.com/leodnlv/vteam/cmd/vteam@latest`.
- Templates live in `internal/scaffold/templates/` and are embedded with `go:embed`.

## Conventions

- Self-documenting code, no comments unless the why is non-obvious.
- Terminal output of every CLI command uses the helpers in `internal/log` (banner, sections, gutter, glyphs, fields). The conventions are in the project skill `.claude/skills/cli-output-style/SKILL.md`; load it before adding a command or changing what one prints. Colors are picked by role from `internal/palette`, never by hue.
- Task refs (e.g. `APP-7KQ9`) are local to the user's aven database. Never put them in branch names, commit messages, or PR bodies.
- Locking uses atomic `mkdir`. A lock is stale only when its holder pid is dead (or it has no `info.json` and is older than 30 min); age alone never breaks a live lock. Release only removes a lock the current process owns.
- Tasks live in the user's aven database, not the repo. The real shared artifacts are PRs.
- All agents return a unified `AgentOutput` JSON. The orchestrator handles all state mutations based on the output fields: creates aven tasks from `content.type: "task"`, commits from `commitMessage` + `filesChanged`, and passes `content` through to ON_FINISH hooks.
- No module mocking: code that talks to the outside world takes an interface (`execx.Runner`, `tasks.Manager`, `run.Worktrees`, `platform.Platform`, the claude runner) and tests pass fakes. `run.Deps` bundles them for the orchestrator.
- `internal/run/run_test.go` is the integration test for the agent → ON_FINISH → MEMORY data flow and the task lifecycle (it uses the in-memory `taskstest.Fake`). When adding new hooks, output fields, or changing how agent output is routed to downstream stages, update this test.
- `internal/tasks/aven_test.go` includes a round-trip test against the real `aven` binary using a temp `--db`, and the e2e scripts in `cmd/vteam/testdata/script/` run the built CLI against real `aven` and `git`. Both are skipped when `aven` is not installed. The e2e harness points `HOME` and `VTEAM_STATE_DIR` into the script's work directory (`$STATE` in scripts). Tests never touch the real state root: unit tests pass state directories (`statedir.OpenIn` with a temp root) instead of calling `statedir.Open`.
- `testdata/golden/*.json` pin byte-exact prompts, log formatting, validation messages, and cron results. When behavior changes on purpose, update the golden and the code in the same change.

## Keeping CLAUDE.md and the docs site current

This file is the primary source of truth for how Claude understands vteam. The user-facing documentation is the site in `docs/` (MDX pages under `docs/src/content/docs/`); `README.md` only has the intro, install, quick start, and links to those pages. When you make changes that alter vteam's behavior, update the relevant sections of this file and the matching docs pages in the same commit (and README.md if the change touches its intro, install, or quick start). A new page must be added to the `sidebar` in `docs/astro.config.ts`, and `just docs-build` must pass. Specifically:

- **New or removed CLI commands** — update Commands and project structure
- **New or changed `agent.json` fields** — update Agent configuration
- **Changes to prompt assembly, agent invocation flags, or orchestrator flow** — update Architecture subsections
- **New or changed config options in `vteam.config.json`** — update Agent configuration or v1 scope
- **New conventions (file naming, locking, task lifecycle)** — update Conventions
- **New integrations or platform support** — update v1 scope and constraints
- **Added, moved, or deleted source files** — update Project structure tree

- **Changes to `agent.json` fields, output schema, or orchestrator behavior** — update the `create-vteam-agent` skill (`skills/create-vteam-agent/SKILL.md`) so it generates correct agents, and the `vteam` knowledge skill (`skills/vteam/SKILL.md`) so its context stays accurate

Do not update CLAUDE.md or the docs for internal refactors that don't change external behavior, test additions, or bug fixes that don't alter documented behavior.

## Dogfooding

This project has a `vteam/` directory that points the improver and coder at its own code. Run `just dev run improver` to have vteam review itself.
