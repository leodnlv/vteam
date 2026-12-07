package tui

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	xansi "github.com/charmbracelet/x/ansi"
)

func plainPane(content []string, width, height int, focused bool, title, info string) []string {
	lines := pane(content, width, height, focused, title, info)
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = xansi.Strip(line)
	}
	return out
}

func TestPaneFramesContentInARoundedBorder(t *testing.T) {
	got := plainPane([]string{"alpha", "beta"}, 12, 4, false, "Log", "")

	want := []string{
		"╭─Log──────╮",
		"│alpha     │",
		"│beta      │",
		"╰──────────╯",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("pane mismatch (-want +got):\n%s", diff)
	}
}

func TestPaneShowsInfoOnTheRightOfTheTitle(t *testing.T) {
	got := plainPane(nil, 20, 2, false, "Log", "run 1/3")

	if want := "╭─Log──────run 1/3─╮"; got[0] != want {
		t.Errorf("top border = %q, want %q", got[0], want)
	}
}

func TestPaneDropsInfoThatDoesNotFit(t *testing.T) {
	got := plainPane(nil, 12, 2, false, "Log", "run 1/3 of many")

	if want := "╭─Log──────╮"; got[0] != want {
		t.Errorf("top border = %q, want %q", got[0], want)
	}
}

func TestPaneTruncatesALongTitle(t *testing.T) {
	got := plainPane(nil, 10, 2, false, "A very long title", "")

	if want := "╭─A ver…─╮"; got[0] != want {
		t.Errorf("top border = %q, want %q", got[0], want)
	}
}

func TestPaneCutsContentLinesToTheInnerWidth(t *testing.T) {
	got := plainPane([]string{"abcdefghijkl"}, 8, 3, false, "", "")

	if want := "│abcde…│"; got[1] != want {
		t.Errorf("content line = %q, want %q", got[1], want)
	}
}

func TestPaneIgnoresContentBeyondItsHeight(t *testing.T) {
	got := plainPane([]string{"one", "two", "three"}, 8, 4, false, "", "")

	if len(got) != 4 {
		t.Fatalf("got %d lines, want 4", len(got))
	}
	if want := "│two   │"; got[2] != want {
		t.Errorf("last content line = %q, want %q", got[2], want)
	}
}

func TestPaneTooSmallForABorderFallsBackToPlainContent(t *testing.T) {
	got := pane([]string{"abcdefgh", "second"}, 5, 3, false, "Log", "")

	want := []string{"abcd…", "seco…", "     "}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fallback mismatch (-want +got):\n%s", diff)
	}
}

func TestFocusedPaneHasTheSameShapeAsAnUnfocusedOne(t *testing.T) {
	content := []string{"alpha", "beta"}

	unfocused := plainPane(content, 12, 4, false, "Log", "x")
	focused := plainPane(content, 12, 4, true, "Log", "x")

	if diff := cmp.Diff(unfocused, focused); diff != "" {
		t.Errorf("focused pane text differs (-unfocused +focused):\n%s", diff)
	}
}
