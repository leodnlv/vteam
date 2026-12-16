package status

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/ensuremerge"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

func TestLoadOverviewBuildsTheBoard(t *testing.T) {
	cwd := t.TempDir()
	agent(t, cwd, "improver", `{"output":"task"}`)
	agent(t, cwd, "coder", `{"input":"task","taskFilter":{"found-by":["improver"]}}`)
	agent(t, cwd, "reviewer", `{"input":"review","worktree":true,"readOnly":true}`)
	agent(t, cwd, "reporter", `{}`)
	now := time.Now()
	improver := map[string]string{"found-by": "improver"}
	stuck := task("APP-4", "Stuck", "todo", "low", improver)
	stuck.RetryCount = 3
	dead := task("APP-6", "Dead claim", "active", "low", map[string]string{"claimed-pid": "999999", "claimed-host": "box"})
	fake := taskstest.New(
		task("APP-1", "Finding", "inbox", "low", nil),
		task("APP-2", "Next", "todo", "high", improver),
		task("APP-3", "Nobody's", "todo", "low", map[string]string{"found-by": "human"}),
		stuck,
		task("APP-5", "Waiting", "backlog", "low", nil),
		dead,
		inReview("APP-7", "In review", "low", "https://github.com/o/app/pull/7"),
		task("APP-8", "Merged", "done", "low", map[string]string{"pr-url": "u8", "merged": "true"}),
		task("APP-9", "Rejected", "canceled", "low", nil),
		task("APP-10", "Unclaimed", "active", "low", nil),
	)
	d := deps(cwd, fake, now, nil)

	o := LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, now, 0)

	type row struct {
		Ref        string
		Stage      Stage
		Need       Need
		Outcome    string
		Routed     bool
		Exhausted  bool
		Dead       bool
		NextPickOf []string
	}
	var got []row
	for _, bt := range o.Board.Tasks {
		got = append(got, row{bt.Ref, bt.Stage, bt.Need, bt.Outcome, bt.Routed, bt.Exhausted(), bt.Dead, bt.NextPickOf})
	}
	want := []row{
		{"APP-1", StageNeedsYou, NeedTriage, "", false, false, false, nil},
		{"APP-2", StageQueued, NeedNone, "", true, false, false, []string{"coder"}},
		{"APP-3", StageNeedsYou, NeedStuck, "", false, false, false, nil},
		{"APP-4", StageNeedsYou, NeedStuck, "", true, true, false, nil},
		{"APP-6", StageNeedsYou, NeedStuck, "", false, false, true, nil},
		{"APP-7", StageNeedsYou, NeedReview, "", false, false, false, nil},
		{"APP-8", StageDone, NeedNone, "merged", false, false, false, nil},
		{"APP-9", StageDone, NeedNone, "rejected", false, false, false, nil},
		{"APP-10", StageNeedsYou, NeedStuck, "", false, false, false, nil},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("tasks (-want +got):\n%s", diff)
	}

	roles := map[string]Role{}
	for _, a := range o.Board.Agents {
		roles[a.Name] = a.Role
		if a.State != AgentManual {
			t.Errorf("%s state = %v, want manual", a.Name, a.State)
		}
	}
	wantRoles := map[string]Role{"improver": RoleFinder, "coder": RoleBuilder, "reviewer": RoleReviewer, "reporter": RoleOther, ensuremerge.Name: RoleEnsurer}
	if diff := cmp.Diff(wantRoles, roles); diff != "" {
		t.Errorf("roles (-want +got):\n%s", diff)
	}
	if len(o.Board.Projects) != 1 || o.Board.Projects[0].Name != "app" || o.Board.Projects[0].Row != o.Projects[1] {
		t.Errorf("projects = %+v", o.Board.Projects)
	}
}

func TestBoardDoneKeepsTasksClosedWithinTheWindow(t *testing.T) {
	cwd := t.TempDir()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	recent := task("APP-1", "Merged yesterday", "done", "low", map[string]string{"pr-url": "u1", "merged": "true"})
	recent.Notes = []model.TaskNote{{Body: "merge-ensurer: merged", CreatedAt: "2026-03-09T12:00:00Z"}}
	completed := task("APP-2", "Done this week", "done", "low", map[string]string{"completed": "2026-03-07T12:00:00Z"})
	old := task("APP-3", "Merged long ago", "done", "low", map[string]string{"pr-url": "u3", "merged": "true"})
	d := deps(cwd, taskstest.New(recent, completed, old), now, nil)

	o := LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, now, 7*24*time.Hour)

	var refs []string
	for _, bt := range o.Board.Tasks {
		refs = append(refs, bt.Ref)
	}
	if diff := cmp.Diff([]string{"APP-1", "APP-2"}, refs); diff != "" {
		t.Errorf("done tasks (-want +got):\n%s", diff)
	}
}
