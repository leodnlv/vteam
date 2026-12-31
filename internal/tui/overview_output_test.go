package tui

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/leodnlv/vteam/internal/golden"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/status/statustest"
)

func TestOverviewOutput(t *testing.T) {
	check := golden.Texts(t, "overview")
	statustest.ForceColors(t)
	projects := statustest.New(t)

	show := func(projects []status.Project, window time.Duration) Model {
		m := newTestModel(t, nil)
		m.deps.Now = func() time.Time { return statustest.Now }
		m.overview.window = window
		m = update(t, m, tea.WindowSizeMsg{Width: 140, Height: 100})
		overview := status.LoadOverview(context.Background(), statustest.Root, projects, statustest.Now, window)
		return press(t, update(t, m, statusMsg{overview: overview, started: statustest.Now}), "2")
	}
	m := show(projects, pipelineWindows[0])
	check("all-7d", m.View().Content+"\n")
	for _, p := range projects {
		m = press(t, m, "p")
		m.toast = toast{}
		check("scope-"+p.Name, m.View().Content+"\n")
	}
	check("all-24h", show(projects, pipelineWindows[1]).View().Content+"\n")
	check("one-project", show(projects[:1], pipelineWindows[0]).View().Content+"\n")
	check("no-projects", show(nil, pipelineWindows[0]).View().Content+"\n")
}
