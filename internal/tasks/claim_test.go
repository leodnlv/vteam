package tasks_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

func TestClaimMetadata(t *testing.T) {
	want := map[string]string{"claimed-by": "run-1", "claimed-pid": "42", "claimed-host": "box"}
	if diff := cmp.Diff(want, tasks.ClaimMetadata("run-1", 42, "box")); diff != "" {
		t.Error(diff)
	}
}

func active(ref string, meta map[string]string) model.Task {
	return model.Task{Ref: ref, Title: "Task " + ref, Status: model.StatusActive, Severity: "high", Metadata: meta}
}

func claim(pid, host string) map[string]string {
	return map[string]string{"claimed-by": "run", "claimed-pid": pid, "claimed-host": host}
}

func alive(pid int) bool { return pid == 100 }

func refs(ts []model.Task) []string {
	out := []string{}
	for _, t := range ts {
		out = append(out, t.Ref)
	}
	return out
}

func TestHolderOf(t *testing.T) {
	const pr = "https://example.com/pr/1"
	with := func(meta map[string]string, key, value string) map[string]string {
		meta[key] = value
		return meta
	}
	for _, c := range []struct {
		name string
		meta map[string]string
		want tasks.Holder
	}{
		{"in review", map[string]string{"pr-url": pr}, tasks.HolderReview},
		{"interactive session", tasks.SessionClaimMetadata("run", "box"), tasks.HolderSession},
		{"interactive session on another host", tasks.SessionClaimMetadata("run", "other"), tasks.HolderSession},
		{"interactive session on a PR follow-up", with(tasks.SessionClaimMetadata("run", "box"), "pr-url", pr), tasks.HolderSession},
		{"no claim", nil, tasks.HolderNone},
		{"claim without a pid", map[string]string{"claimed-by": "run", "claimed-host": "box"}, tasks.HolderNone},
		{"claim with an unreadable pid", claim("garbage", "box"), tasks.HolderNone},
		{"live pid on another host", claim("100", "other"), tasks.HolderOtherHost},
		{"dead pid on another host", claim("200", "other"), tasks.HolderOtherHost},
		{"pid without a host", map[string]string{"claimed-by": "run", "claimed-pid": "200"}, tasks.HolderOtherHost},
		{"live process", claim("100", "box"), tasks.HolderLiveProcess},
		{"live process on a PR follow-up", with(claim("100", "box"), "pr-url", pr), tasks.HolderLiveProcess},
		{"dead process", claim("200", "box"), tasks.HolderDeadProcess},
		{"dead process on a PR follow-up", with(claim("200", "box"), "pr-url", pr), tasks.HolderDeadProcess},
	} {
		if got := tasks.HolderOf(active("A", c.meta), "box", alive); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestReleaseOrphaned(t *testing.T) {
	ctx := context.Background()

	t.Run("returns tasks claimed by a dead process on this host to todo", func(t *testing.T) {
		fake := taskstest.New(active("A", claim("200", "box")))
		sweep, err := tasks.ReleaseOrphaned(ctx, fake, alive, "box")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"A"}, refs(sweep.Released)); diff != "" {
			t.Error(diff)
		}
		want := []taskstest.UpdateCall{{Ref: "A", Update: tasks.Update{Status: model.StatusTodo, RemoveMetadata: tasks.ClaimKeys}}}
		if diff := cmp.Diff(want, fake.Updates()); diff != "" {
			t.Error(diff)
		}
		if fake.Task("A").Status != model.StatusTodo || fake.Task("A").Metadata["claimed-pid"] != "" {
			t.Errorf("task = %+v", fake.Task("A"))
		}
	})

	t.Run("leaves tasks claimed by a live process", func(t *testing.T) {
		fake := taskstest.New(active("A", claim("100", "box")))
		sweep, _ := tasks.ReleaseOrphaned(ctx, fake, alive, "box")
		if len(sweep.Released)+len(sweep.ForeignHost)+len(sweep.Unclaimed) != 0 || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("leaves tasks claimed on another host", func(t *testing.T) {
		fake := taskstest.New(active("A", claim("200", "other")))
		sweep, _ := tasks.ReleaseOrphaned(ctx, fake, alive, "box")
		if diff := cmp.Diff([]string{"A"}, refs(sweep.ForeignHost)); diff != "" || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("leaves active tasks without a vteam claim", func(t *testing.T) {
		fake := taskstest.New(active("A", nil), active("B", map[string]string{"claimed-pid": "garbage"}))
		sweep, _ := tasks.ReleaseOrphaned(ctx, fake, alive, "box")
		if diff := cmp.Diff([]string{"A", "B"}, refs(sweep.Unclaimed)); diff != "" || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("skips tasks in review, which hold no claim", func(t *testing.T) {
		review := active("A", map[string]string{"pr-url": "https://example.com/pr/1"})
		review.Labels = []string{tasks.ReviewLabel}
		fake := taskstest.New(review)
		sweep, _ := tasks.ReleaseOrphaned(ctx, fake, alive, "box")
		if len(sweep.Released)+len(sweep.ForeignHost)+len(sweep.Unclaimed)+len(sweep.Sessions) != 0 || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("ignores tasks that are not active", func(t *testing.T) {
		todo := active("A", claim("200", "box"))
		todo.Status = model.StatusTodo
		fake := taskstest.New(todo)
		if sweep, _ := tasks.ReleaseOrphaned(ctx, fake, alive, "box"); len(sweep.Released) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})
}

func TestReleaseOrphanedPropagatesErrors(t *testing.T) {
	fake := taskstest.New(active("A", claim("200", "box")))
	fake.FailUpdate = func(string, tasks.Update) error { return errors.New("db locked") }
	if _, err := tasks.ReleaseOrphaned(context.Background(), fake, alive, "box"); err == nil {
		t.Error("update error ignored")
	}
	if tasks.Hostname() == "" {
		t.Error("no hostname")
	}
}

func TestPRCreationFailed(t *testing.T) {
	pushed := map[string]string{"branch": "vteam/x"}
	for _, c := range []struct {
		name string
		task model.Task
		want bool
	}{
		{"backlog with a pushed branch", model.Task{Status: model.StatusBacklog, Metadata: pushed}, true},
		{"backlog without a branch", model.Task{Status: model.StatusBacklog}, false},
		{"backlog with a merged or closed PR", model.Task{Status: model.StatusBacklog, Metadata: map[string]string{"branch": "vteam/x", "pr-url": "u", "completed": "2026-01-01T00:00:00Z"}}, false},
		{"finished without a PR, then moved to backlog", model.Task{Status: model.StatusBacklog, Metadata: map[string]string{"branch": "vteam/x", "completed": "2026-01-01T00:00:00Z"}}, false},
		{"put in review by hand", model.Task{Status: model.StatusActive, Metadata: map[string]string{"branch": "vteam/x", "pr-url": "u"}}, false},
		{"moved to todo", model.Task{Status: model.StatusTodo, Metadata: pushed}, false},
		{"canceled", model.Task{Status: model.StatusCanceled, Metadata: pushed}, false},
	} {
		if got := tasks.PRCreationFailed(c.task); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestInReview(t *testing.T) {
	pr := map[string]string{"pr-url": "https://example.com/pr/1"}
	review := []string{"vteam", tasks.ReviewLabel}
	for _, c := range []struct {
		name string
		task model.Task
		want bool
	}{
		{"active with a PR and the label", model.Task{Status: model.StatusActive, Metadata: pr, Labels: review}, true},
		{"active with a PR, without the label", model.Task{Status: model.StatusActive, Metadata: pr, Labels: []string{"vteam"}}, true},
		{"claimed by a run", model.Task{Status: model.StatusActive, Metadata: map[string]string{"pr-url": "https://example.com/pr/1", "claimed-by": "run-1"}, Labels: review}, false},
		{"active without a PR", model.Task{Status: model.StatusActive, Labels: review}, false},
		{"todo with a stale label", model.Task{Status: model.StatusTodo, Metadata: pr, Labels: review}, false},
	} {
		if got := tasks.InReview(c.task); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}
