# internal/workmux

What interactive runs rely on, checked against workmux 0.1.271. Check it again before raising the version.

- `open` has no `-a`, so the Claude command goes into the `agent:` of a `--config` file. workmux appends `-- <prompt>` to it.
- `open` switches to the new window when it is in the caller's tmux session.
- `open --parent-session <name>` creates the window, and the session if it is missing, without moving the user's client.
- `list --json` reports `is_open: false` once a window is killed.
- `remove --force <handle>` removes the worktree, the branch, and the window.
