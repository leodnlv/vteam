---
name: vteam
description: Context injection for the vteam framework — a virtual development team that orchestrates AI agents via Claude Code to autonomously review codebases and implement fixes. This skill provides no interactive flow; it loads background knowledge so you can assist with vteam configuration, agent authoring, troubleshooting, and usage.
---

You now have the essentials of **vteam**: enough to configure it, write agents, and troubleshoot runs. Do NOT ask the user questions from this skill; it is purely contextual.

The full documentation is at <https://vteam.leodnlv.com>. This skill links to the page for each topic; read it when a question goes beyond what is here.

## What vteam is

vteam is a Go CLI that runs AI agents on a codebase through `claude -p` (Claude Code's headless mode). Agents find problems, fix them, and review pull requests. The user writes agent prompts, triages findings, and reviews PRs.

- **vteam owns all state, Claude owns all intelligence.** Claude reads and edits code and returns JSON. vteam creates worktrees, commits, pushes, opens PRs, and updates tasks, and only after Claude has finished.
- **Agents are stateless.** Everything an agent knows comes from its prompt: the task and its notes, the existing task titles, its memory.
- **Tasks live in aven**, a local task manager, not in the repository. vteam writes nothing into the repository at runtime.

It needs `git`, `claude`, and `aven` on PATH, plus `gh` (GitHub) or `glab` (GitLab) for PRs. Interactive runs also need `workmux` and tmux. See [installation](https://vteam.leodnlv.com/start/installation/).

## CLI commands

```
vteam                                   # interactive TUI: agents, logs, crons, overview
vteam init                              # scaffold vteam/ with the default agents
vteam run                               # list agents
vteam run <agent>                       # run an agent once
vteam run <agent> --focus "..."         # put priority context first in the prompt
vteam run <agent> --task <ref>          # input: "task" agents: take this task instead of the next one
vteam run <agent> --interactive         # work with the agent in a Claude Code session in a workmux window
vteam submit                            # submit an interactive session's output (Claude runs this)
vteam status [--all]                    # running agents, next picks, what waits on the user (--all: every project)
vteam ensure-merge                      # record merged and closed PRs, recover killed runs
vteam clean                             # remove unused worktrees, leftover local branches, stale locks, orphaned tasks' claims, old logs
vteam cron enable <agent> [expr]        # enable a cron (also for merge-ensurer); expr defaults to agent.json's
vteam cron disable <agent>              # disable it
vteam cron start                        # run the scheduler for every project in the foreground
vteam projects [prune]                  # list registered projects; forget those whose repository is gone
vteam skill install [--pi]              # install or update these skills
```

`run` and `ensure-merge` work but are left out of `--help`. Details: [CLI commands](https://vteam.leodnlv.com/reference/commands/), [TUI](https://vteam.leodnlv.com/reference/commands/tui/).

## Files

```
vteam/
├── vteam.config.json               # project settings
├── agent.schema.json               # JSON Schema for agent.json, written by vteam init
└── agents/<name>/
    ├── AGENT.md                    # required: the system prompt; its presence defines the agent
    ├── agent.json                  # optional: how vteam runs the agent (missing = all defaults)
    ├── MEMORY.md                   # optional: turns memory on; how to compact the log
    └── ON_FINISH.md                # optional: turns the post-run hook on; its system prompt
```

Runtime state is in `~/.local/state/vteam/projects/<tasks.project>/` (`logs/`, `runs/`, `locks/`, `memory/`, `sessions/`, `worktrees/`, `schedules.json`). `VTEAM_STATE_DIR` or `$XDG_STATE_HOME` moves it. Two repositories cannot share a `tasks.project`. See [state](https://vteam.leodnlv.com/concepts/state/).

## vteam.config.json

```json
{
  "baseBranch": "main",
  "tasks": { "maxRetries": 3, "project": "my-app", "label": "vteam" },
  "mergeEnsurer": { "cron": "*/15 * * * *", "label": "vteam:changes-requested" }
}
```

| Field | Description |
| --- | --- |
| `baseBranch` | Required. Branch worktrees start from and PRs target |
| `platform` | Optional: `"github"` or `"gitlab"`. Detected from the `origin` host; set it for self-hosted servers whose name contains neither |
| `tasks.project` | Required. aven project; created on the first task |
| `tasks.label` | Default `"vteam"`. vteam only sees tasks with this label |
| `tasks.maxRetries` | Required. A task with this many failed attempts is skipped |
| `tasks.workspace` | Optional aven workspace |
| `mergeEnsurer.cron` | Default cron pattern of `vteam ensure-merge` |
| `mergeEnsurer.label` | Default `"vteam:changes-requested"`. PR label a human adds to have an `input: "task"` agent follow up on the PR; the run takes it off |
| `notifications` | Default `true`. `false` turns off macOS notifications |
| `identities` | Optional named bot accounts: `{ "bot": { "github": { "appId": 123456, "privateKey": "~/.config/vteam/bot.pem" } } }` or `{ "bot": { "gitlab": { "tokenFile": "~/.config/vteam/bot.token" } } }` |

An agent with `"identity": "bot"` pushes, commits, and calls `gh`/`glab` as that GitHub App or GitLab token instead of as the user, so the user can approve its PRs. Setup, permissions, and token rotation: [bot identity](https://vteam.leodnlv.com/configuration/identities/).

See [project configuration](https://vteam.leodnlv.com/configuration/project/).

## agent.json

All fields are optional. This lists every field, not a valid combination; the real file is plain JSON without comments.

```jsonc
{
  "$schema": "../../agent.schema.json",
  "model": "sonnet",                 // alias or full model ID; omit for Claude Code's default
  "cron": "0 */6 * * *",             // default pattern, 5 fields; does not schedule until the cron is enabled
  "worktree": true,                  // run in a git worktree; push a branch when files changed
  "readOnly": true,                  // worktree, but never commit or push
  "input": "task",                   // "task": pick a todo task; "review": review someone's open PR
  "output": "task",                  // return findings that become aven tasks
  "taskFilter": { "found-by": ["improver", null] },  // which tasks: metadata key → value, list, or null (missing)
  "reviewFilter": { "authors": ["amy"], "drafts": false, "skipLabels": ["no-bot-review"] },  // no authors = anyone; see the rules below
  "approve": true,                   // a review agent may approve PRs
  "autoPR": true,                    // open a PR after pushing
  "prCreateLabels": ["vteam"],
  "resolveThreads": true,            // resolve the review threads it replied to on a PR follow-up
  "allowedTools": ["Read", "Bash(git *)"],
  "disallowedTools": [],
  "memory": { "model": "haiku", "maxLines": 40 },    // also allowedTools, disallowedTools
  "onFinish": { "model": "haiku", "allowedTools": ["mcp__slack__send_message"] },  // also disallowedTools
  "identity": "bot"                  // a name from vteam.config.json's identities
}
```

Rules, checked when the agent loads (the JSON Schema does not know the ones that involve two fields):

- Unknown keys are errors at every level. Agent names: lowercase letters, digits, `.`, `_`, `-`, at most 64 characters.
- `readOnly` requires `worktree` and excludes `autoPR`.
- `output: "task"` excludes `autoPR` and `readOnly`.
- `input: "review"` requires `worktree` and `readOnly`; `approve` requires `input: "review"`.
- `reviewFilter` requires `input: "review"` (which PRs to review), or `input: "task"` with `worktree` and without `readOnly` (which labelled PRs without a task to follow up on; none when omitted).
- `taskFilter` requires `input: "task"`; `resolveThreads` requires `input: "task"` and `worktree`.
- `memory` requires `MEMORY.md`; `onFinish` requires `ON_FINISH.md`.
- The markdown files hold only prompts. One that starts with `---` (frontmatter) is an error.
- `input: "pr"` and `prTriggerLabel` were removed; use the `mergeEnsurer.label` PR label instead.
- `identity` is checked when a run starts.

`allowedTools` does two things: it pre-approves the listed tools, and it removes every other built-in tool. MCP servers from the user's Claude Code config stay available, but their tools must be listed to be pre-approved. Read-only agents usually get `["Read", "Glob", "Grep"]`; agents that write also need `Edit`, `Write`, and the project's commands (`Bash(npm *)`).

| Kind of agent | Settings |
| --- | --- |
| Finds problems | `output: "task"` |
| Implements tasks and follows up on PRs | `input: "task"`, `worktree`, `autoPR` |
| Opens PRs on its own (e.g. tests) | `worktree`, `autoPR` |
| Reviews PRs | `input: "review"`, `worktree`, `readOnly` |
| Reports freely | none, or `worktree` + `readOnly` |

To add an agent, create `vteam/agents/<name>/AGENT.md`, and `agent.json` if the defaults do not fit. `/create-vteam-agent` does it interactively. See [agent configuration](https://vteam.leodnlv.com/configuration/agent/) and [custom agents](https://vteam.leodnlv.com/agents/custom-agents/).

## Prompt and output

vteam builds the prompt: `AGENT.md` as the system prompt, then the focus, the agent's memory, the existing task titles, the task with its notes, the PR to follow up on or to review, and the output format. Do not describe the output format in `AGENT.md`; vteam adds it and Claude Code validates the answer.

```
{ status, summary, content?, filesChanged?, commitMessage?, blockerReason?, memoryUpdate?, memoryFacts?, threadReplies? }
```

`status` is `completed`, `partial`, `blocked`, or `failed`. `content` is a finding, a review, or free text, depending on `output` and `input`. Claude does not commit, push, or post anything; vteam does that from this output.

## Task lifecycle

```
finding → inbox → (human triages) → todo → active → PR → in review → merged → done
                                       PR labelled or conflicting → follow-up, the task stays in review
```

- **Triage**: only a human moves a task from `inbox` to `todo` (`aven edit <ref> --status todo`). Canceling a task means "rejected": agents still see its title and do not report it again.
- **Own tasks**: add the `vteam` label to any aven task in the project to queue it.
- **Picking**: ready `todo` tasks that match the agent's `taskFilter` and are below `maxRetries`, highest severity first, then oldest. Tasks that are blocked or deferred in aven are not ready. A task no agent's filter matches is never picked.
- **In review**: status `active`, with `pr-url` metadata and the `review` label. aven has no such status of its own.
- **Back to `todo`**: no changes (counts as a retry), or an error, crash, or stop (does not count).
- **Agents that never push** set their task to `done` when they complete it.

The merge ensurer (`vteam ensure-merge`, usually on a cron) moves tasks in review on:

- PR merged → `done`; PR closed → `canceled`.
- It also recovers runs that were killed, and abandoned interactive sessions.

**PR follow-ups.** Before it picks a task, an `input: "task"` agent with `worktree` takes an open PR that asks for changes: one with the `vteam:changes-requested` label, whoever opened it, else a conflicting one whose task is in review. A PR with a task goes to the agent whose `taskFilter` matches the task; one without a task needs the label and an agent whose `reviewFilter` accepts it. Forks are skipped, and so is this step with `--task`.

- The run takes the label off and works on the PR's branch with its open review threads and comments, resolving any conflicts. The task stays in review.
- Nothing to push → the PR gets `vteam:stuck` and a comment with the reason, and is left alone until it gets the label again. `maxRetries` failed runs in a row end the same way.
- A run that fails, is stopped, or is abandoned gets the label put back.
- Comments alone never start a follow-up.

A PR's task can also be reopened by hand: `aven note <ref> "<what to change>"`, then `aven edit <ref> --status todo`.

See [task lifecycle](https://vteam.leodnlv.com/concepts/task-lifecycle/), [routing](https://vteam.leodnlv.com/guides/routing/), [PR follow-ups](https://vteam.leodnlv.com/guides/review-follow-ups/), and [ensure-merge](https://vteam.leodnlv.com/reference/commands/ensure-merge/).

## Review agents

An `input: "review"` agent takes the oldest open PR that `reviewFilter` accepts and that it has not reviewed at its current head. Drafts are skipped by default, forks always. vteam posts the findings as inline comments, without a summary, and never requests changes.

With `approve: true` it may approve, and it withdraws the approval when a later review does not approve. Nobody can approve their own PR, so the reviewer needs another identity than the agent that opened it. See [reviewer](https://vteam.leodnlv.com/agents/reviewer/).

## Memory and hooks

- **Memory** (`MEMORY.md` present): `memoryFacts` are added to `facts.md` and never rewritten; prune them by hand. `memoryUpdate` goes to a rolling log, which a small Claude call compacts by the rules in `MEMORY.md` once it passes `maxLines` lines. Say in `AGENT.md` what counts as a fact. See [memory](https://vteam.leodnlv.com/configuration/memory/).
- **On-finish hook** (`ON_FINISH.md` present): a second Claude call after each run, successful or failed, with the outcome as its prompt. Use it for Slack messages and the like. Its failure does not fail the run. See [on-finish hooks](https://vteam.leodnlv.com/configuration/on-finish-hooks/).

## Crons

The `cron` in `agent.json` is only a default. A cron runs once it is enabled, in the TUI (`c` on an agent) or with `vteam cron enable <agent>`, and only while the scheduler runs. The TUI starts the scheduler in the background; `vteam cron start` runs it in the foreground. One scheduler serves all projects, and it exits when no cron is enabled. See [scheduling](https://vteam.leodnlv.com/guides/scheduling/).

## Interactive runs

`--interactive` opens the agent's prompt in a Claude Code session in its own worktree. `/vteam-submit` in that session hands the result to vteam, which commits, pushes, and settles the task as usual. Closing the window without submitting abandons the session: the next `vteam ensure-merge` returns its task to `todo` (or puts the label back on the PR it followed up on), and `c` on the TUI's Overview removes its worktree. See [interactive mode](https://vteam.leodnlv.com/guides/interactive-mode/).

## Default agents

| Agent | Purpose |
| --- | --- |
| `improver` | Finds one code problem per run, as a task |
| `security-analyst` | Finds one security problem per run, as a task |
| `coder` | Follows up on a PR that needs changes, else implements a task and opens a PR |
| `test-writer` | Adds tests for untested code and opens a PR |
| `reviewer` | Reviews one PR per run; set `reviewFilter.authors` first |

See [default agents](https://vteam.leodnlv.com/agents/).

## Troubleshooting

Start with `vteam status`: its **Waiting on you** section lists what needs attention. Then read the run's log in `logs/<agent>/` in the state directory, or in the TUI. In a log, `✗` marks errors and `!` warnings.

- **Nothing to pick**: findings are still in `inbox`, no `taskFilter` matches the task (`vteam status` says so), it is blocked or deferred in aven, or it reached `maxRetries`. After fixing the cause, reset the retries with `aven edit <ref> --remove-metadata retry-count`.
- **No changes**: the task's notes (`aven show <ref>`) say what the agent did and why it stopped.
- **Agent keeps failing**: `vteam status` shows the last error after 3 failed runs in a row, e.g. `Not logged in · Please run /login`.
- **PR could not be created**: the branch is pushed and the task is in `backlog`. Check that `gh` or `glab` is logged in, open the PR by hand, then `aven edit <ref> --status active --metadata pr-url=<url>`. Moving it to `todo` starts over on a new branch.
- **PR merged or closed, but the task should continue**: `aven edit <ref> --remove-metadata pr-url`, then move it to `todo` to start on a new branch.
- **Push rejected**: someone else pushed to the branch during the run. vteam never overwrites their commits; the task goes back to `todo`.
- **Task stuck in `active`**: its run was killed. `vteam ensure-merge` or `vteam clean` on the same machine releases it; for a task claimed on another machine, `aven edit <ref> --status todo`.
- **Cron does not run**: it is not enabled, or no scheduler is running (shown as paused). Press `S` in the TUI or run `vteam cron start`.
- **Run waits for a lock**: another run of the same agent is working. If its process is dead, the next run breaks the lock by itself.
- **Leftover worktrees**: `vteam clean` removes those nothing uses, **with any uncommitted work in them**.
- **Leftover local branches**: `vteam clean` deletes the unused ones vteam created whose commits are all on the remote. It lists the others, e.g. of squash-merged PRs, with the `git branch -D` command. See [clean](https://vteam.leodnlv.com/reference/commands/clean/#local-branches).
- **Stop a run**: `x` in the TUI, or SIGTERM to the `vteam run` process (SIGUSR1 keeps the worktree). The task returns to `todo`. See [stopping a run](https://vteam.leodnlv.com/guides/stopping-a-run/).
- **`starts with YAML frontmatter`**: an agent in the old format. Move the fields into `agent.json` and leave only the prompt in the markdown file.
- **`invalid config in <name>/agent.json`**: each line below it names the field and the problem.

Known limits (no budget caps, locks on one machine only, and more): [limitations](https://vteam.leodnlv.com/reference/limitations/).
