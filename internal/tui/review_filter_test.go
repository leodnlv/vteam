package tui

import (
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/config"
)

func TestFormatReviewFilter(t *testing.T) {
	cases := []struct {
		name   string
		filter config.ReviewFilter
		want   string
	}{
		{"empty filter reviews anyone", config.ReviewFilter{}, "authors: (anyone)"},
		{"single author", config.ReviewFilter{Authors: []string{"alice"}}, "authors: alice"},
		{"several authors", config.ReviewFilter{Authors: []string{"alice", "bob"}}, "authors: alice | bob"},
		{"drafts flag", config.ReviewFilter{Drafts: true}, "authors: (anyone)  ·  drafts"},
		{"skip labels", config.ReviewFilter{SkipLabels: []string{"no-bot-review", "wip"}}, "authors: (anyone)  ·  skip: no-bot-review | wip"},
		{
			"everything set",
			config.ReviewFilter{Authors: []string{"alice"}, Drafts: true, SkipLabels: []string{"wip"}},
			"authors: alice  ·  drafts  ·  skip: wip",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := xansi.Strip(formatReviewFilter(&c.filter))

			if got != c.want {
				t.Errorf("formatReviewFilter() = %q, want %q", got, c.want)
			}
		})
	}
}
