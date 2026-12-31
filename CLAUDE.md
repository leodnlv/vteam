# vteam

vteam is a Go CLI that runs AI agents on a codebase through `claude -p` (Claude Code's headless mode).
Agents find problems, implement fixes, and review pull requests. Humans triage the findings and review the PRs.

This file has the rules, the conventions, and a map of the code. It does not describe behavior:

- **What vteam does**, as a user sees it, is on the docs site: <https://vteam.leodnlv.com>, source in `docs/src/content/docs/`.
- **Why a package works the way it does** is in that package's `CLAUDE.md`, where there is something the code does not say.

Read a package's `CLAUDE.md` before you change the package.

## Core principles

1. **The orchestrator owns all state, Claude owns all intelligence.** Go code creates worktrees, commits, pushes, opens PRs, and updates tasks. Claude reads code and returns JSON. Claude never changes state itself, and the orchestrator never judges code.
2. **State changes only after Claude has finished.** A crash or a stop in the middle leaves nothing half done.
3. **Every `claude -p` call is stateless.** What an agent should know goes into its prompt: the task and its notes, the existing task titles, its memory.
4. **Humans decide at two points:** triage (inbox → todo) and code review. Nothing may skip them.
5. **Nothing is written into the user's repository at runtime.** Tasks live in the user's local aven database, everything else in a state directory per project (`internal/statedir`). The shared artifacts are PRs.
6. **aven owns work that has no PR yet; GitHub or GitLab owns work that has one.** Agents find follow-up work in the open PRs, whoever opened them, and a task linked to a PR is only closed by the PR's outcome.

## Where behavior is documented

Paths are under `docs/src/content/docs/`; the site uses the same paths.

| Topic | Page |
| --- | --- |
| Task states, retries, "in review" | `concepts/task-lifecycle.mdx` |
| How a task is stored in aven | `concepts/aven-tasks.mdx` |
| Which agent picks which task | `guides/routing.mdx` |
| Follow-ups on a PR, review threads, conflicts | `guides/review-follow-ups.mdx`, `agents/coder.mdx` |
| Code review agents, approvals | `agents/reviewer.mdx` |
| Interactive sessions | `guides/interactive-mode.mdx` |
| Stopping a run | `guides/stopping-a-run.mdx` |
| Crons and the scheduler | `guides/scheduling.mdx` |
| Logs and how long they are kept | `guides/logs.mdx` |
| State directory, project registry | `concepts/state.mdx` |
| Locks, worktrees, local branches, pushing | `concepts/locking-and-worktrees.mdx`, `reference/commands/clean.mdx` |
| `agent.json`, `vteam.config.json` | `configuration/agent.mdx`, `configuration/project.mdx` |
| Memory, on-finish hooks, notifications, bot identities | `configuration/` |
| Every command, the TUI | `reference/commands/` |
| Known limitations | `reference/limitations.mdx` |

## Map of the code

`cmd/vteam` is the entry point and holds the e2e tests. Packages marked with * have a `CLAUDE.md`.

**Commands**

| Package | What it does |
| --- | --- |
| `internal/cli` | Cobra commands; wires the real dependencies into the packages below |
| `internal/run` * | `vteam run`, `submit`, `session finalize`: the orchestration, on injected `Deps` |
| `internal/ensuremerge` * | `vteam ensure-merge`: follows PRs to their end, recovers killed runs |
| `internal/schedule` | `vteam cron`: enabled crons, the scheduler, detached subprocesses |
| `internal/status` * | `vteam status`, and the data behind the TUI's Overview |
| `internal/tui` * | `vteam` without arguments |
| `internal/clean` | `vteam clean` |
| `internal/scaffold` | `vteam init`, and the embedded templates of the default agents |
| `internal/skill` | `vteam skill`: installs the skills embedded from `skills/` |

**Agent runs**

| Package | What it does |
| --- | --- |
| `internal/config` * | Loads and validates `agent.json` and `vteam.config.json` |
| `internal/prompt` | Assembles the prompts; see `internal/output/CLAUDE.md` for the output contract |
| `internal/claude` | Runs `claude -p` and renders its stream |
| `internal/output` * | Parses and validates Claude's answer; its JSON Schema |
| `internal/memory` | Durable facts and the rolling log of an agent |
| `internal/review` | Code review agents: picking PRs, placing comments on the diff, review text |
| `internal/followup` * | Open PRs that ask for changes, and the local claims on them |
| `internal/session` | Stored state of interactive sessions; the flow is in `internal/run/CLAUDE.md` |

**Outside world**

| Package | What it does |
| --- | --- |
| `internal/tasks` * | `Manager` interface, claims, routing, pick order, the aven client |
| `internal/platform` * | PRs, threads, reviews, and labels on GitHub (`gh`) and GitLab (`glab`) |
| `internal/git` | Worktrees, commits, pushes |
| `internal/identity` | Bot identities: hands `gh`, `glab`, and `git` the bot's credentials |
| `internal/workmux` * | workmux client for interactive sessions |
| `internal/notify` | macOS notifications |
| `internal/execx` | Runs every subprocess, behind an interface with a fake |

**Local state**

| Package | What it does |
| --- | --- |
| `internal/statedir` | State root, project directories, project registry |
| `internal/runstate` | State of each run, finding live runs, stop signals |
| `internal/runlog` | Log file of each run |
| `internal/retention` | Deletes old run states and logs |
| `internal/reconcile` * | Recovery shared by `clean`, the merge ensurer, and the TUI |
| `internal/lock`, `internal/atomicfile` | Locks; atomic file replacement |

**Shared**

| Package | What it does |
| --- | --- |
| `internal/model` | Types used across packages |
| `internal/log`, `internal/ansi`, `internal/palette` | Terminal output, colors, color roles |
| `internal/cron`, `internal/slugify` | Cron expressions; slugs |
| `internal/golden` | Loads `testdata/golden/` in tests |

Outside `internal/`: `skills/` (skills shipped in the binary), `docs/` (docs site), `testdata/` (golden files, recorded Claude streams), `vteam/` (vteam's own agents, for this repository).

## Commands

```
just build          # go build -o dist/vteam ./cmd/vteam
just install        # go install ./cmd/vteam
just dev <args>     # go run ./cmd/vteam (e.g. just dev status)
just lint           # go vet + golangci-lint
just test           # go test -race ./...
just cover          # statement coverage
just docs           # docs site dev server (needs bun)
just docs-build     # build the docs site into docs/dist
```

vteam's own commands are listed in `docs/src/content/docs/reference/commands/index.mdx`.

This repository uses vteam on itself: `just dev run improver` reviews vteam's code with the agents in `vteam/`.

## Before you commit

`just test`, `just lint`, and `just build` must pass, and `just docs-build` when `docs/` changed.
CI runs the first three on Linux, with a pinned `aven` release so that the tests that need it run too.

## Conventions

### Code

- Self-documenting code. A comment only when the why is not obvious.
- Code that talks to the outside world takes an interface (`execx.Runner`, `tasks.Manager`, `platform.Platform`, `run.Worktrees`, the claude runner), and tests pass fakes. No module mocking.
- Replace a file others may read with `atomicfile.Write`. It prevents broken files, not lost updates: a read-modify-write that can race also needs a lock.
- A lock is stale only when its holder is dead, or when it has no `info.json` and is older than 30 minutes. Age alone never breaks a live lock.
- Keep dependencies few. Cron parsing, validation, and slugs are our own on purpose.

### Commands and output

- Terminal output uses the helpers in `internal/log`. Load the `cli-output-style` skill (`.claude/skills/`) before you add a command or change what one prints.
- Pick colors by role from `internal/palette`, never by hue. `docs/src/styles/theme.css` mirrors the palette; change both together.
- `vteam run`, `ensure-merge`, and `session finalize` are hidden from `--help`, but the scheduler, the TUI, and users' scripts start them as subprocesses. Their flags, exit codes (143 = stopped), and the `VTEAM_RUN_LOG` variable must keep working. The scheduler and the TUI discard the output of these processes, so everything worth knowing must reach the run's log.

### Tasks and PRs

- Task refs (e.g. `APP-7KQ9`) exist only in the user's aven database. Never put them in branch names, commit messages, or PR bodies.
- Every PR vteam opens has a task, or the merge ensurer cannot see it.

### Tests

- Tests never touch the real state directory or aven database. Unit tests use `statedir.OpenIn` with a temporary root, not `statedir.Open`.
- `testdata/golden/` pins prompts, log lines, validation messages, cron results, and the output of `status` and the Overview. When you change one on purpose, update the golden file in the same commit.
- `cmd/vteam/testdata/script/*.txtar` run the built CLI against real `git` and `aven`, with fake `claude`, `gh`, and `workmux` (see `main_test.go`). They are skipped when `aven` is not installed.
- `internal/run/run_test.go` covers a run from the agent to the hook and memory. Extend it when you change that flow.

## Keeping the documentation current

Each fact has one home. Update it in the same commit as the code.

| What changed | Where it goes |
| --- | --- |
| Something a user sees or configures: a command, a flag, a field, a default, a message, a task transition | The docs page for it. A new page also goes in the `sidebar` of `docs/astro.config.ts` |
| Why a package works the way it does: an invariant, an order that matters, a race, a format that must not change, a quirk of an outside tool | A comment, if it belongs to one place in the code. Else the package's `CLAUDE.md` |
| A rule for the whole repository, or a package added, removed, or renamed | This file |
| `agent.json` fields, `AgentOutput`, or what agents can do | Also `skills/create-vteam-agent/SKILL.md`, which must be complete because it generates agents |
| Something needed to configure or troubleshoot vteam | Also `skills/vteam/SKILL.md`, which is used outside this repository. Keep it to the essentials and link to the docs site |
| The intro, installation, or quick start | Also `README.md` |

- Keep this file small: it is loaded in every session. Link to a docs page instead of describing behavior here.
- Do not write down what the code says plainly, and do not repeat a docs page in a `CLAUDE.md`.
- Create a package `CLAUDE.md` only when there is something to say. Never put one in `skills/` or `internal/scaffold/templates/`: those directories are embedded in the binary.
- Refactors, tests, and fixes that restore documented behavior need no documentation change.
