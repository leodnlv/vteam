# internal/status

`vteam status`, and the data and sections of the TUI's Overview. What they show: [`status`](https://vteam.leodnlv.com/reference/commands/status/), [TUI](https://vteam.leodnlv.com/reference/commands/tui/).

- First load a snapshot, then render it. The TUI renders on its UI thread, so rendering must not touch the disk, git, or aven.
- Never call GitHub or GitLab from here. PRs are known only through their tasks, so review states and PRs without a task are not shown.
- The pipeline uses recorded timestamps only. Triage and merge times are recorded nowhere, so do not show or estimate them.
- "Next pick" comes from `tasks.PickNext`, the function a run uses.
- `testdata/golden/{status,overview}/*.txt` pin the colored output for the projects in `statustest`. `UPDATE_GOLDEN=1 go test ./internal/status ./internal/tui` rewrites them; read the diff.
