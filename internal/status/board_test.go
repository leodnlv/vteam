package status

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/ensuremerge"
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
		task("APP-7", "In review", "done", "low", map[string]string{"pr-url": "https://github.com/o/app/pull/7"}),
		task("APP-8", "Merged", "done", "low", map[string]string{"pr-url": "u8", "merged": "true"}),
		task("APP-9", "Rejected", "canceled", "low", nil),
	)
	d := deps(cwd, fake, now, nil)

	o := LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, now, 0)

	type row struct {
		Ref        string
		Stage      Stage
		Outcome    string
		Routed     bool
		Exhausted  bool
		Dead       bool
		NextPickOf []string
	}
	var got []row
	for _, bt := range o.Board.Tasks {
		got = append(got, row{bt.Ref, bt.Stage, bt.Outcome, bt.Routed, bt.Exhausted(), bt.Dead, bt.NextPickOf})
	}
	want := []row{
		{"APP-1", StageInbox, "", false, false, false, nil},
		{"APP-2", StageTodo, "", true, false, false, []string{"coder"}},
		{"APP-3", StageTodo, "", false, false, false, nil},
		{"APP-4", StageTodo, "", true, true, false, nil},
		{"APP-6", StageActive, "", false, false, true, nil},
		{"APP-7", StagePROpen, "", false, false, false, nil},
		{"APP-8", StageClosed, "merged", false, false, false, nil},
		{"APP-9", StageClosed, "rejected", false, false, false, nil},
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

func TestRolesActOnTheirStages(t *testing.T) {
	cases := []struct {
		role  Role
		stage Stage
		want  bool
	}{
		{RoleFinder, StageInbox, true},
		{RoleFinder, StageTodo, false},
		{RoleBuilder, StageActive, true},
		{RoleReviewer, StagePROpen, true},
		{RoleEnsurer, StageClosed, true},
		{RoleOther, StageInbox, false},
	}
	for _, c := range cases {
		if got := c.role.ActsOn(c.stage); got != c.want {
			t.Errorf("%v acts on %v = %v, want %v", c.role, c.stage, got, c.want)
		}
	}
}
