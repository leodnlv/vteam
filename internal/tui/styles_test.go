package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
)

func TestStretchSectionsLeavesInputUntouched(t *testing.T) {
	lines := []string{"▍ Tasks  ───"}

	stretchSections(lines, 60)

	if lines[0] != "▍ Tasks  ───" {
		t.Errorf("input mutated: %q", lines[0])
	}
}

func TestBandPadsToWidth(t *testing.T) {
	got := band("hello", 12)

	if w := lipgloss.Width(got); w != 12 {
		t.Errorf("width = %d, want 12", w)
	}
	if plain := xansi.Strip(got); plain != "hello       " {
		t.Errorf("plain = %q, want padded text", plain)
	}
}

func TestBandReopensBackgroundAfterInnerReset(t *testing.T) {
	got := band("a\x1b[mb", 4)

	if !strings.Contains(got, "\x1b[m"+bandOpen+"b") {
		t.Errorf("band = %q, want background reopened after the reset", got)
	}
}

func TestGradientKeepsTextAndColorsEveryRune(t *testing.T) {
	got := gradient("abc", lipgloss.NewStyle(), false, "#ff0000", "#0000ff")

	if plain := xansi.Strip(got); plain != "abc" {
		t.Errorf("plain = %q, want abc", plain)
	}
	if n := strings.Count(got, "\x1b[m"); n != 3 {
		t.Errorf("gradient = %q, want 3 styled cells", got)
	}
}

func TestTagWrapsTextInSpaces(t *testing.T) {
	for _, focused := range []bool{true, false} {
		if got := xansi.Strip(tag("Log", focused)); got != " Log " {
			t.Errorf("tag(focused=%v) = %q, want %q", focused, got, " Log ")
		}
	}
}
