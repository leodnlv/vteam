package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func writeAgent(t *testing.T, dir, name, agentJSON string) {
	t.Helper()
	agentDir := filepath.Join(dir, "vteam", "agents", name)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "AGENT.md"), []byte("You are an agent.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if agentJSON == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.json"), []byte(agentJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

func listAgentsOutput(dir string) string {
	var out bytes.Buffer
	listAgents(dir, &out)
	return out.String()
}

func TestListAgentsWithoutAgentsSuggestsInit(t *testing.T) {
	got := listAgentsOutput(t.TempDir())

	want := "No agents found. Run 'vteam init' first.\n"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}

func TestListAgentsShowsAgentWithDefaultsWithoutFlags(t *testing.T) {
	dir := t.TempDir()
	writeAgent(t, dir, "improver", "")

	got := listAgentsOutput(dir)

	want := "Available agents:\n\n  improver\n"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}

func TestListAgentsShowsFlagsInFixedOrder(t *testing.T) {
	dir := t.TempDir()
	writeAgent(t, dir, "coder", `{"worktree": true, "input": "task", "autoPR": true}`)
	writeAgent(t, dir, "finder", `{"output": "task"}`)
	writeAgent(t, dir, "scout", `{"worktree": true, "readOnly": true}`)

	got := listAgentsOutput(dir)

	want := "Available agents:\n\n" +
		"  coder  (worktree, input: task, autoPR)\n" +
		"  finder  (output: task)\n" +
		"  scout  (worktree, readOnly)\n"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}

func TestListAgentsMarksInvalidConfigAndKeepsListing(t *testing.T) {
	dir := t.TempDir()
	writeAgent(t, dir, "broken", `{"bogusKey": true}`)
	writeAgent(t, dir, "fine", "")

	got := listAgentsOutput(dir)

	want := "Available agents:\n\n  broken  (invalid config)\n  fine\n"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}
