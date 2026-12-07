package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/statedir"
)

func renderPlain(listed []statedir.Listed) []string {
	lines := RenderProjects(listed)
	for i, l := range lines {
		lines[i] = strings.TrimSpace(ansi.Strip(l))
	}
	return lines
}

func listed(key, repo string) statedir.Listed {
	return statedir.Listed{Project: statedir.Project{Key: key, Repo: repo, Root: "/state"}}
}

func TestRenderProjectsWithNoProjectsShowsPlaceholder(t *testing.T) {
	got := renderPlain(nil)

	if !strings.HasPrefix(got[0], "▍ Projects (0)") {
		t.Errorf("section = %q, want it to start with %q", got[0], "▍ Projects (0)")
	}
	want := "· none yet (a project registers itself on its first vteam command)"
	if diff := cmp.Diff(want, got[1]); diff != "" {
		t.Error(diff)
	}
	if len(got) != 2 {
		t.Errorf("got %d lines, want 2", len(got))
	}
}

func TestRenderProjectsListsHealthyProjectWithStateDir(t *testing.T) {
	got := renderPlain([]statedir.Listed{listed("web-app", "/src/web-app")})

	if !strings.HasPrefix(got[0], "▍ Projects (1)") {
		t.Errorf("section = %q", got[0])
	}
	want := []string{"• web-app  /src/web-app", "state /state/projects/web-app"}
	if diff := cmp.Diff(want, got[1:]); diff != "" {
		t.Error(diff)
	}
}

func TestRenderProjectsFlagsMissingRepository(t *testing.T) {
	l := listed("old", "/src/old")
	l.Missing = true

	got := renderPlain([]statedir.Listed{l})

	want := "! old  /src/old  (repository gone; 'vteam projects prune' deletes its state)"
	if diff := cmp.Diff(want, got[1]); diff != "" {
		t.Error(diff)
	}
}

func TestRenderProjectsFlagsRenamedProject(t *testing.T) {
	l := listed("app", "/src/app")
	l.RenamedTo = "app-v2"

	got := renderPlain([]statedir.Listed{l})

	want := "! app  /src/app  (now app-v2; its state moves on the next vteam command there)"
	if diff := cmp.Diff(want, got[1]); diff != "" {
		t.Error(diff)
	}
}

func TestRenderProjectsFlagsRenameClashingWithAnotherRepository(t *testing.T) {
	l := listed("app", "/src/app")
	l.RenamedTo = "shared"
	l.ClashesWith = "/src/other"

	got := renderPlain([]statedir.Listed{l})

	want := "! app  /src/app  (now shared, which /src/other already uses; give it another tasks.project)"
	if diff := cmp.Diff(want, got[1]); diff != "" {
		t.Error(diff)
	}
}

func TestRenderProjectsPrefersMissingOverRename(t *testing.T) {
	l := listed("app", "/src/app")
	l.Missing = true
	l.RenamedTo = "app-v2"

	got := renderPlain([]statedir.Listed{l})

	if !strings.Contains(got[1], "repository gone") {
		t.Errorf("line = %q, want the repository-gone note", got[1])
	}
}

func TestRenderProjectsPadsKeysToWidestKey(t *testing.T) {
	got := renderPlain([]statedir.Listed{listed("a", "/src/a"), listed("long-name", "/src/long")})

	if want := "• a          /src/a"; got[1] != want {
		t.Errorf("line = %q, want %q", got[1], want)
	}
	if want := "• long-name  /src/long"; got[3] != want {
		t.Errorf("line = %q, want %q", got[3], want)
	}
}

func TestRenderProjectsShortensHomePaths(t *testing.T) {
	t.Setenv("HOME", "/home/alice")

	got := renderPlain([]statedir.Listed{listed("app", "/home/alice/code/app")})

	if want := "• app  ~/code/app"; got[1] != want {
		t.Errorf("line = %q, want %q", got[1], want)
	}
}

func printedPlain(root string, pruned []statedir.Project) []string {
	var out bytes.Buffer
	printPruned(&out, root, pruned)
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if l = strings.TrimSpace(ansi.Strip(l)); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestPrintPrunedWithNothingPrunedShowsPlaceholder(t *testing.T) {
	got := printedPlain("/state", nil)

	if !strings.Contains(got[0], "projects prune") || !strings.Contains(got[0], "state: /state") {
		t.Errorf("banner = %q, want it to name the command and state root", got[0])
	}
	if !strings.HasPrefix(got[1], "▍ Pruned") {
		t.Errorf("section = %q, want it to start with %q", got[1], "▍ Pruned")
	}
	if diff := cmp.Diff("· nothing to prune", got[2]); diff != "" {
		t.Error(diff)
	}
}

func TestPrintPrunedListsEachProjectWithDeletedStateDir(t *testing.T) {
	pruned := []statedir.Project{
		{Key: "old", Repo: "/src/old", Root: "/state"},
		{Key: "gone", Repo: "/src/gone", Root: "/state"},
	}

	got := printedPlain("/state", pruned)

	want := []string{
		"✓ old  /src/old",
		"deleted /state/projects/old",
		"✓ gone  /src/gone",
		"deleted /state/projects/gone",
	}
	if diff := cmp.Diff(want, got[2:]); diff != "" {
		t.Error(diff)
	}
}

func TestPrintPrunedShortensHomePaths(t *testing.T) {
	t.Setenv("HOME", "/home/alice")
	pruned := []statedir.Project{{Key: "app", Repo: "/home/alice/code/app", Root: "/home/alice/.local/state/vteam"}}

	got := printedPlain("/home/alice/.local/state/vteam", pruned)

	if !strings.Contains(got[0], "state: ~/.local/state/vteam") {
		t.Errorf("banner = %q, want shortened state root", got[0])
	}
	want := []string{"✓ app  ~/code/app", "deleted ~/.local/state/vteam/projects/app"}
	if diff := cmp.Diff(want, got[2:]); diff != "" {
		t.Error(diff)
	}
}
