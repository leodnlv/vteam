# vteam

A virtual development team framework that orchestrates AI agents powered by [Claude Code](https://docs.anthropic.com/en/docs/claude-code) to autonomously review codebases and implement fixes.

You define agent prompts, triage findings, and review pull requests. vteam handles everything else: scheduling agent runs, managing task lifecycle, isolating work in git worktrees, and creating branches and pull requests.

![The vteam TUI on the Agents tab, showing a coder run log](docs/public/images/tui-agents.png)

## Philosophy

1. **The codebase improves even when you are not looking.** Agents run on cron, find issues, and fix them without anyone at the keyboard.
2. **Agents keep learning.** Memory, task notes, and review threads carry what earlier runs learned into the next one.
3. **Humans have points of intervention.** You triage findings from inbox to todo and review every pull request before it merges.

## How it works

vteam runs Claude in headless mode (`claude -p`) as a subprocess. Each agent invocation is stateless — all memory is external (tasks in [aven](docs/src/content/docs/concepts/task-lifecycle.mdx), per-agent memory files) and injected into the prompt.

```
┌─────────────────────────────────────────────────────────────┐
│                         vteam (Go)                          │
│                                                             │
│  Owns all state: tasks, worktrees, PRs                      │
│                                                             │
│  ┌───────────────────┐ ┌────────────┐ ┌──────────────────┐  │
│  │ Agent definitions │ │ Task mgr   │ │ Worktree mgr     │  │
│  └───────────────────┘ └────────────┘ └──────────────────┘  │
│  ┌───────────────────┐ ┌─────────────────────────────────┐  │
│  │ Lock mgr (mkdir)  │ │ PR integration (gh / glab CLI)  │  │
│  └───────────────────┘ └─────────────────────────────────┘  │
└────────────────────────────┬────────────────────────────────┘
                             │ spawns claude -p
                             ▼
┌─────────────────────────────────────────────────────────────┐
│                    Claude (headless)                        │
│                                                             │
│  Owns all intelligence: reads code, finds issues,           │
│  implements fixes, returns structured JSON                  │
└─────────────────────────────────────────────────────────────┘
```

The orchestrator never reasons about code. Claude never creates tasks, commits, or pushes branches. This separation means if Claude crashes mid-run, no state is corrupted — the orchestrator applies state transitions only after Claude finishes and returns structured output.

## Prerequisites

- **Go** 1.27+ (to install from source)
- **Claude Code** CLI — `claude` must be on your PATH ([install guide](https://docs.anthropic.com/en/docs/claude-code/getting-started))
- **Git** — the project must be a git repository
- **aven** — the local-first task manager CLI. `aven` must be installed and on your PATH; vteam stores all tasks in it.
- **`gh`** (GitHub CLI) or **`glab`** (GitLab CLI) — required for automatic pull request creation. Without it, branches are pushed but PRs must be created manually.
- **workmux** and **tmux** — only for [interactive runs](docs/src/content/docs/guides/interactive-mode.mdx).

## Installation

```bash
go install github.com/leodnlv/vteam/cmd/vteam@latest
```

Or from a checkout:

```bash
git clone git@github.com:leodnlv/vteam.git
cd vteam
just install        # installs vteam into $(go env GOBIN), usually ~/go/bin; put that on your PATH
```

Run `vteam skill install` to copy vteam's skills into `~/.claude/skills/`, or `vteam skill install --pi` for the [pi](https://pi.dev) coding agent. Run it again after upgrading vteam.

## Quick start

```bash
cd your-project

# 1. Scaffold the vteam directory
vteam init

# 2. Edit the config
$EDITOR vteam/vteam.config.json

# 3. Run the improver — finds issues, creates them as aven tasks in inbox
vteam run improver

# 3b. Triage — move the findings you want fixed to todo
aven edit <ref> --status todo

# 4. Run the coder — picks a task, fixes it, pushes a branch, opens a PR
vteam run coder

# 5. Review the PR as you would any other
```

Run `vteam` with no arguments to open the TUI, where you can run agents, put them on a cron, and follow their logs.

## Documentation

The full documentation is at **[vteam.leodnlv.com](https://vteam.leodnlv.com)**. Its source is in [`docs/`](docs/src/content/docs/); run it locally with [Bun](https://bun.sh):

```bash
just docs           # dev server at http://localhost:4321
just docs-build     # static build in docs/dist
```

Or read the pages on GitHub:

- **Start here**: [overview](docs/src/content/docs/start/overview.mdx), [installation](docs/src/content/docs/start/installation.mdx), [quick start](docs/src/content/docs/start/quick-start.mdx)
- **Guides**: [running on a schedule](docs/src/content/docs/guides/scheduling.mdx), [triage and routing](docs/src/content/docs/guides/routing.mdx), [PR review follow up](docs/src/content/docs/guides/review-follow-ups.mdx), [interactive mode](docs/src/content/docs/guides/interactive-mode.mdx), [logs](docs/src/content/docs/guides/logs.mdx), [stopping a run](docs/src/content/docs/guides/stopping-a-run.mdx)
- **Agents**: [default agents](docs/src/content/docs/agents/index.mdx), [improver](docs/src/content/docs/agents/improver.mdx), [security analyst](docs/src/content/docs/agents/security-analyst.mdx), [coder](docs/src/content/docs/agents/coder.mdx), [test writer](docs/src/content/docs/agents/test-writer.mdx), [reviewer](docs/src/content/docs/agents/reviewer.mdx), [custom agents](docs/src/content/docs/agents/custom-agents.mdx)
- **Configuration**: [`vteam.config.json`](docs/src/content/docs/configuration/project.mdx), [`agent.json`](docs/src/content/docs/configuration/agent.mdx), [memory](docs/src/content/docs/configuration/memory.mdx), [on-finish hooks](docs/src/content/docs/configuration/on-finish-hooks.mdx), [notifications](docs/src/content/docs/configuration/notifications.mdx)
- **Concepts**: [task lifecycle](docs/src/content/docs/concepts/task-lifecycle.mdx), [tasks in aven](docs/src/content/docs/concepts/aven-tasks.mdx), [deduplication](docs/src/content/docs/concepts/deduplication.mdx), [state directory](docs/src/content/docs/concepts/state.mdx), [locking and worktrees](docs/src/content/docs/concepts/locking-and-worktrees.mdx)
- **Reference**: [CLI commands](docs/src/content/docs/reference/commands/index.mdx), [TUI](docs/src/content/docs/reference/commands/tui.mdx), [Claude Code skills](docs/src/content/docs/reference/claude-code-skills.mdx), [caveats and limitations](docs/src/content/docs/reference/limitations.mdx)

## Development

```bash
just build          # go build -o dist/vteam ./cmd/vteam
just install        # go install ./cmd/vteam (into $(go env GOBIN), usually ~/go/bin)
just dev <args>     # go run ./cmd/vteam (e.g., just dev run improver)
just lint           # go vet + golangci-lint
just test           # go test -race ./...
just cover          # statement coverage
just clean          # rm -rf dist/
just docs           # docs site dev server (bun)
just docs-build     # build the docs site
just screenshots    # retake the TUI screenshots in docs/public/images (macOS, Ghostty)
```

`just screenshots` opens the TUI on fixture data in a new Ghostty window and saves a PNG of each scene with `screencapture`, so the terminal you run it from needs the Screen Recording permission.

### Dogfooding

This project has its own `vteam/` directory pointing the agents at its own code. Run `just dev run improver` to have vteam review itself.

### Dependencies

vteam keeps external dependencies to a minimum: `cobra` for the CLI, `bubbletea` and `lipgloss` for the TUI, and `golang.org/x/term`, `x/sync`, `x/text`. Cron parsing, config validation, and slug generation are internal packages. Tests use the standard library plus `go-cmp` and `testscript`.

## License

MIT
