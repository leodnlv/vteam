# internal/tui

Keys and tabs: [TUI](https://vteam.leodnlv.com/reference/commands/tui/).

- Rendering runs on the UI thread. Anything that touches the disk, git, or aven goes in a `tea.Cmd`.
- Every key is a binding in `keys.go`, which key handling, the footer, and the help overlay all read.
- `ctrl+r` and `t` start a new refresh loop. Results of the old one are dropped by a generation counter, so pass it on in new refresh messages.
- The Overview shows the lines `internal/status` renders. Change them there, not here.
- `colorizeLog` parses the line format `internal/log` writes: change both together, and keep reading older logs.
- Runs and the scheduler are started detached (`internal/schedule`), so they outlive the TUI.
