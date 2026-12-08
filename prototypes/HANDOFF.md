# Session Handoff

## Overview
`prototypes/pipeline-overview-tui.html` is a static, self-contained HTML mock of how the pipeline overview would look as the TUI's **Overview** tab (bubbletea/lipgloss, 160×48 cells). It renders a character grid with the real vteam palette and the conventions of the `cli-output-style` skill and `internal/tui/styles.go`, and simulates keyboard/mouse interaction. It is the TUI sibling of the web prototype `prototypes/pipeline-overview.html` (committed in `03112bf`, `f860319`); the TUI file is **untracked/uncommitted** on branch `visualization`.

## Files to Browse First

1. `prototypes/pipeline-overview-tui.html` — the deliverable (≈820 lines: CSS, a small HTML shell, one `<script>`).
2. `prototypes/pipeline-overview.html` — the web prototype; the TUI file's data block (`PROJECTS`, `AGENTS`, `TASKS`, `PRS`, helpers) was copied verbatim from its lines 185–383.
3. `.claude/skills/cli-output-style/SKILL.md` — the output style the prototype must follow (sections, list items, glyph meanings, FormatAge, severity colors, hint wording).
4. `internal/tui/styles.go` — real TUI styles mirrored in CSS: `section()` (accent `▍`, bold title, Brand→Rule fading rule), `tag()` (pane title chip: Rule bg/Muted when blurred, Brand→Accent gradient bg with OnBrand text when focused), `styleSelected`, `styleTabActive`, `styleBand`, `styleKey`, `styleBox`.
5. `internal/palette/palette.go` — color roles (Brand #6b50ff, Accent #ff60ff, OnBrand #fffaf1, Muted #8a879c, Rule #4a4660, Info #8b75ff, OK/Live #00ffb2, Warn #e8fe96, Fail #ff577d, Tool #ff985a, Cron #00a4ff, Surface #272533).
6. `internal/status/status.go` — wording the prototype copies: `problems()` (~L400), `renderWaiting()` (~L507), `severityColor`, `formatTask()`, project `summary()` (~L173).
7. `internal/log/format.go` — `FormatAge`, `FormatDuration`, `FormatSection`, `FormatListItem`, `FormatListDetail`, `PadEnd` (reimplemented in JS).
8. `internal/status/pipeline.go` — `origin()` ("by hand" fallback), existing Overview pipeline sections.

## Code References

### Components (all in `prototypes/pipeline-overview-tui.html`)
- **Data (copied from web prototype, L63–246)** — `PROJECTS`, `AGENTS` (role: finder/builder/author/reviewer/fixer/ensurer), `TASKS` (stage: inbox|todo|active|done|merged|canceled), `PRS` (state: awaiting|reviewed|approved; flags label/conflict/newCommits/draft/skip), `ROLE_ACTS`, `PR_STAGES`; helpers `inScope`, `agentState()`, `matchesFilter()`, `candidates()`, `pickNext()`, `routedTo()`, `claimOf()`, `prWorker()`, `sAgents`/`sTasks`/`sPRs`/`openPRs`/`stageTasks`/`bySev`/`sessionsIn`.
- **Formatting (L248–262)** — `formatAge()` (mirrors `log.FormatAge`: `<1m`, `5m`, `2h 10m`, `3d 1h`), `ageOf(hours)`, `formatDuration()`, `padEnd()`, `SEVERITY` (critical bold fail, high fail, medium warn, low muted).
- **Cell canvas (L264–329)** — `class Canvas`: `put()` (truncates with `…`, cls may be a per-cell function), `segs()`, `line()` (left segs + right-aligned segs), `fill()`, `section()` (▍ Title + fading rule), `pane()` (rounded border; focused = gradient border + gradient chip title, else Rule border + `tagblur` chip), `hit()` (click regions), `blit()`, `html()` (groups same-class cells into spans). `gradientCss()` injects `.g0..11` / `.gb0..11` / `.fade0..11` classes.
- **Shared pieces (L331–349)** — `multi()`, `projTag()` (padded project name in project color when scope is all), `task()` (`REF [sev] title`), `origin()`, `agentGlyph()` (● running/Live, ◆ interactive/Accent, ◷ cron or yellow "paused", · manual), `liveSegs()`.
- **Waiting on you data (L351–380)** — `problems()` (status-worded ✗/! lines: unroutable, max retries, dead pid, failed last run, abandoned session), `waitingTasks()` (triage + review, oldest first, `!` after 24h), `waitingCount()`. Now only used by the KPI tile and the `w` dialog.
- **Pipeline (L382–460)** — `STAGE_IDS`, `GATES` (todo, closed → yellow arrows), `stages()` (per stage: title, n, detail `lines`, `live` claims), `kpis()` (8 tiles), `actsOn()`.
- **App state (L462–467)** — `W=160, H=48, HEAD=1`, `FOCUS = STAGE_IDS`, `SCOPES`, `focus`, `dialog`, `scroll`, `toast`, `focusRow`.
- **Body (L469–583)** — `drawScopeLine()` (scope chips + snapshot clock + scheduler state), `drawKpis()`, `projectBar()`, `projectSummary()` (mirrors status `summary()`), `problemsOf()`, `drawProjects()` (`▍ Projects (3)` list; scoped row uses `sel`), `agentLine()`/`drawAgentGroup()` (agents dimmed when they don't act on the focused stage), `drawPipeline()` (`▍ Pipeline`, agent groups above 7 panes, `─▶` arrows), `renderBody()`.
- **Dialog (L585–698)** — `detail()` (FormatListDetail-style line), `taskEntry()`, `prEntry()`, `agentEntry()`, `dialogData(key)` (keys: stage ids, `closed` grouped, `prs`, `running`, `agents`/`agent:<p>/<name>`, `waiting`, `task:<ref>`), `drawDialog()` (Brand rounded border, Accent bold title, `▍` group headers, `sel` row, j/k scroll).
- **Screen & input (L700–817)** — `drawHeader()` (Surface band, tabs, project/label/branch), `drawFooter()` (key hints, toast or cron count), `render()` (header + scrolled body + scrollbar + footer + dialog), `ensureVisible()`, `say()`, `open()`, `setScope()`, `moveFocus()`, keydown/wheel/click handlers.

### Configuration
- CSS in `<head>`: classes per palette role (`muted rule brand fg ok warn fail info acc cron tool`), `tabon`, `band`, `key`, `tagblur`, `onbrand`, `sel` (forces OnBrand text on Brand bg), `dim`, project classes `p-vteam` / `p-storefront` / `p-billing-api`.

## Key Decisions & Context
- **Snapshot only**: every number is current state; no time windows or predictions (user rejected guesses like "to todo at next sweep"). Closed = all-time aven counts (merged; canceled with pr-url = PR closed; without = rejected). Schedule facts ("review in 14m") are fine, outcome predictions are not.
- **One merged pipeline**: Inbox → Todo → Active → Awaiting review → Reviewed → Approved → Closed. Human PRs counted in the same PR stages ("N task · N human"). Follow-up PRs whose task is back in todo/active are excluded via `openPRs()` to avoid double counting.
- **Removed on request**: vertical layout variant, Activity block, and the Waiting on you section (the tile + `w` dialog still show the list). Backlog is not shown (barely used by vteam).
- **Style**: must follow `cli-output-style` — glyph meanings (● live, ✓ ok, ! warn, ✗ fail, • neutral, · empty; ◆ interactive and ◷ cron from the existing TUI), bold only for identifiers, muted metadata, ` · ` joins, hints as `(run 'vteam clean')`, status wording for problems, `FormatAge` for ages.
- **Fitting 48 rows**: stage counts live in the pane title chip (`Todo 9`), no blank row between agent groups and panes. Narrow columns truncate agent names (`securit…`); dialogs show full text.
- Agents sit above the stage they act on: finders→Inbox, builders→Todo+Active, author+reviewer→Awaiting, fixer→Reviewed, ensurer→Approved+Closed.
- Verification method: serve with `python3 -m http.server 8765` from `prototypes/`, open in Playwright, screenshot to `.playwright-mcp/`, then delete that dir and kill the server.
- User preferences: commit only when asked; no `cd` before git; fish shell; responses in "Y'all mode" (East Texas drawl, technically precise); be direct, no flattery.

## Open Items
- `pipeline-overview-tui.html` and this `HANDOFF.md` are uncommitted.
- Dead leftovers to prune: copied helpers unused by the TUI (`fmtAge`, `fmtMin`, `fmtSecs`, `mins`, `when`, `pdot`, `esc`, `PCOLOR`, `FOUND_COLOR`), `task:<ref>` hit keys / `dialogData('task:…')` (nothing emits them since the Waiting section was removed).
- Open question for the user: keep or remove the "waiting on you" KPI tile and `w` dialog now that the section is gone.
- Unanswered earlier offers: in all-projects scope, collapse agents per name (`coder ×3`) to shrink the 6-row agent block; wording "next pick of <agent>" vs "would pick now".
- Real implementation would live in `internal/tui` + `internal/status` (`RenderAll` pipeline sections) and must keep `vteam status` output in sync per CLAUDE.md.
