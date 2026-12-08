package notify

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/leodnlv/vteam/internal/execx"
)

func missing(string) (string, error) { return "", errors.New("not found") }

func found(name string) (string, error) { return "/usr/local/bin/" + name, nil }

func TestMacOSUsesTerminalNotifierToOpenTheURL(t *testing.T) {
	fake := &execx.Fake{Handler: func(execx.Cmd) (string, error) { return "", nil }}
	err := MacOS{Runner: fake, LookPath: found}.Notify(context.Background(), "vteam coder: PR created", "VTM-1 fix", "https://example.com/pull/1")
	if err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if len(calls) != 1 || calls[0].Name != "terminal-notifier" {
		t.Fatalf("calls = %v", calls)
	}
	want := []string{"-title", "vteam coder: PR created", "-message", "VTM-1 fix", "-open", "https://example.com/pull/1", "-group", "vteam:https://example.com/pull/1"}
	if diff := cmp.Diff(want, calls[0].Args); diff != "" {
		t.Fatalf("args mismatch (-want +got):\n%s", diff)
	}
}

func TestMacOSTerminalNotifierWithoutURLHasNoOpen(t *testing.T) {
	fake := &execx.Fake{Handler: func(execx.Cmd) (string, error) { return "", nil }}
	if err := (MacOS{Runner: fake, LookPath: found}).Notify(context.Background(), "t", "m", ""); err != nil {
		t.Fatal(err)
	}
	for _, a := range fake.Calls()[0].Args {
		if a == "-open" {
			t.Fatalf("args = %q", fake.Calls()[0].Args)
		}
	}
}

func TestMacOSPassesTextAsArguments(t *testing.T) {
	fake := &execx.Fake{Handler: func(execx.Cmd) (string, error) { return "", nil }}
	err := MacOS{Runner: fake, LookPath: missing}.Notify(context.Background(), `vteam "coder"`, `done" & do shell script "x`, "")
	if err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if len(calls) != 1 || calls[0].Name != "osascript" {
		t.Fatalf("calls = %v", calls)
	}
	args := calls[0].Args
	if got := args[len(args)-2:]; got[0] != `done" & do shell script "x` || got[1] != `vteam "coder"` {
		t.Fatalf("text args = %q", got)
	}
	for _, a := range args[:len(args)-2] {
		if a != "-e" && a == `done" & do shell script "x` {
			t.Fatalf("message leaked into script: %q", args)
		}
	}
}

func TestMacOSSeparatesDashLeadingTextFromOptions(t *testing.T) {
	fake := &execx.Fake{Handler: func(execx.Cmd) (string, error) { return "", nil }}
	if err := (MacOS{Runner: fake, LookPath: missing}).Notify(context.Background(), "-title", "-message", ""); err != nil {
		t.Fatal(err)
	}
	args := fake.Calls()[0].Args
	tail := args[len(args)-3:]
	if tail[0] != "--" || tail[1] != "-message" || tail[2] != "-title" {
		t.Fatalf("tail args = %q", tail)
	}
}

func TestMacOSReturnsRunnerError(t *testing.T) {
	want := errors.New("boom")
	fake := &execx.Fake{Handler: func(execx.Cmd) (string, error) { return "", want }}
	if err := (MacOS{Runner: fake, LookPath: missing}).Notify(context.Background(), "t", "m", ""); !errors.Is(err, want) {
		t.Fatalf("err = %v", err)
	}
}

func TestForOS(t *testing.T) {
	fake := &execx.Fake{}
	if _, ok := forOS("darwin", fake).(MacOS); !ok {
		t.Fatal("darwin should notify")
	}
	if _, ok := forOS("linux", fake).(Noop); !ok {
		t.Fatal("linux should be a no-op")
	}
}
