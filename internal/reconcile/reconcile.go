// Package reconcile holds the rules that recover what crashed runs and closed sessions leave behind: tasks of dead
// processes, abandoned sessions, dead finalizes, leftover worktrees, and stale locks. The callers (vteam clean, the
// merge ensurer, the TUI) choose the rules to apply and print the results.
package reconcile
