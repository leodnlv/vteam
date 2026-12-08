// Package notify shows desktop notifications for runs that produced something worth looking at.
package notify

import (
	"context"
	"os/exec"
	"runtime"

	"github.com/leodnlv/vteam/internal/execx"
)

type Notifier interface {
	Notify(ctx context.Context, title, message, url string) error
}

const terminalNotifier = "terminal-notifier"

// MacOS shows notifications through terminal-notifier when it is installed (its own icon, and clicking one opens the
// URL), else through osascript (generic Script Editor icon, not clickable). The text goes in as arguments, never into
// a script source.
type MacOS struct {
	Runner execx.Runner
	// LookPath finds terminal-notifier; nil means exec.LookPath.
	LookPath func(string) (string, error)
}

func (m MacOS) Notify(ctx context.Context, title, message, url string) error {
	if m.hasTerminalNotifier() {
		args := []string{"-title", title, "-message", message}
		if url != "" {
			args = append(args, "-open", url, "-group", "vteam:"+url)
		}
		_, err := m.Runner.Run(ctx, execx.Cmd{Name: terminalNotifier, Args: args})
		return err
	}
	_, err := m.Runner.Run(ctx, execx.Cmd{
		Name: "osascript",
		Args: []string{
			"-e", "on run argv",
			"-e", "display notification (item 1 of argv) with title (item 2 of argv)",
			"-e", "end run",
			"--", message, title,
		},
	})
	return err
}

type Noop struct{}

func (Noop) Notify(context.Context, string, string, string) error { return nil }

func (m MacOS) hasTerminalNotifier() bool {
	look := m.LookPath
	if look == nil {
		look = exec.LookPath
	}
	_, err := look(terminalNotifier)
	return err == nil
}

func New(runner execx.Runner) Notifier {
	return forOS(runtime.GOOS, runner)
}

func forOS(goos string, runner execx.Runner) Notifier {
	if goos == "darwin" {
		return MacOS{Runner: runner}
	}
	return Noop{}
}
