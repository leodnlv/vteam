package status_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/golden"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/status/statustest"
)

const (
	day  = 24 * time.Hour
	week = 7 * day
)

func TestStatusOutput(t *testing.T) {
	check := golden.Texts(t, "status")
	statustest.ForceColors(t)
	projects := statustest.New(t)
	app, quiet := projects[0], projects[len(projects)-1]

	project := func(name string, p status.Project, window time.Duration) {
		t.Helper()
		d := p.Deps
		d.Pipeline = window
		lines, err := status.Render(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		check(name, strings.Join(lines, "\n")+"\n")
	}
	project("project", app, 0)
	project("project-24h", app, day)
	project("project-7d", app, week)
	project("project-quiet", quiet, 0)

	load := func(projects []status.Project, window time.Duration) status.Overview {
		return status.LoadOverview(context.Background(), statustest.Root, projects, statustest.Now, window)
	}
	all := func(name string, projects []status.Project, window time.Duration) {
		t.Helper()
		check(name, strings.Join(load(projects, window).Lines(), "\n")+"\n")
	}
	all("all", projects, 0)
	all("all-24h", projects, day)
	all("all-7d", projects, week)
	all("all-one-project", projects[:1], 0)
	all("all-one-broken", projects[2:3], 0)
	all("all-one-unreadable", projects[3:4], 0)
	all("all-none", nil, week)

	overview := load(projects, week)
	for _, p := range projects {
		check("scope-"+p.Name, strings.Join(overview.Sections(p.Name), "\n")+"\n")
	}

	if err := os.Remove(schedule.PIDPath(statustest.Root)); err != nil {
		t.Fatal(err)
	}
	all("all-paused", projects, 0)
}

func TestRenderingReadsOnlyTheSnapshot(t *testing.T) {
	check := golden.Texts(t, "status")
	statustest.ForceColors(t)
	projects := statustest.New(t)
	overview := status.LoadOverview(context.Background(), statustest.Root, projects, statustest.Now, week)
	t.Chdir(t.TempDir())

	check("all-7d", strings.Join(overview.Lines(), "\n")+"\n")
	for _, p := range projects {
		check("scope-"+p.Name, strings.Join(overview.Sections(p.Name), "\n")+"\n")
	}
}
