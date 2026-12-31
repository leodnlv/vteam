package reconcile

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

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

func activeTasks(t *testing.T, m tasks.Manager) []model.Task {
	t.Helper()
	ts, err := m.ListActive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestReleaseOrphaned(t *testing.T) {
	ctx := context.Background()

	t.Run("returns tasks claimed by a dead process on this host to todo", func(t *testing.T) {
		fake := taskstest.New(active("A", claim("200", "box")))
		sweep, err := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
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
		sweep, _ := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
		if len(sweep.Released)+len(sweep.ForeignHost)+len(sweep.Unclaimed) != 0 || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("leaves tasks claimed on another host", func(t *testing.T) {
		fake := taskstest.New(active("A", claim("200", "other")))
		sweep, _ := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
		if diff := cmp.Diff([]string{"A"}, refs(sweep.ForeignHost)); diff != "" || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("leaves active tasks without a vteam claim", func(t *testing.T) {
		fake := taskstest.New(active("A", nil), active("B", map[string]string{"claimed-pid": "garbage"}))
		sweep, _ := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
		if diff := cmp.Diff([]string{"A", "B"}, refs(sweep.Unclaimed)); diff != "" || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("skips tasks in review, which hold no claim", func(t *testing.T) {
		review := active("A", map[string]string{"pr-url": "https://example.com/pr/1"})
		review.Labels = []string{tasks.ReviewLabel}
		fake := taskstest.New(review)
		sweep, _ := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
		if len(sweep.Released)+len(sweep.ForeignHost)+len(sweep.Unclaimed)+len(sweep.Sessions) != 0 || len(fake.Updates()) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})

	t.Run("ignores tasks that are not active", func(t *testing.T) {
		todo := active("A", claim("200", "box"))
		todo.Status = model.StatusTodo
		fake := taskstest.New(todo)
		if sweep, _ := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged); len(sweep.Released) != 0 {
			t.Errorf("sweep = %+v", sweep)
		}
	})
}

func TestReleaseOrphanedGoesOnAfterAFailure(t *testing.T) {
	fake := taskstest.New(active("A", claim("200", "box")), active("B", claim("200", "box")))
	fake.FailUpdate = func(ref string, _ tasks.Update) error {
		if ref == "A" {
			return errors.New("db locked")
		}
		return nil
	}
	sweep, err := ReleaseOrphaned(context.Background(), fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
	if err != nil || len(sweep.Failed) != 1 || sweep.Failed[0].Task.Ref != "A" || !cmp.Equal([]string{"B"}, refs(sweep.Released)) {
		t.Errorf("sweep = %+v, err = %v", sweep, err)
	}
}

// The run settles its task and exits between the listing and the check of its process.
func TestReleaseOrphanedLeavesATaskItsRunSettledMeanwhile(t *testing.T) {
	ctx := context.Background()
	for name, settle := range map[string]tasks.Update{
		"in review":              {Metadata: map[string]string{"pr-url": "https://example.com/pr/1"}, RemoveMetadata: tasks.ClaimKeys},
		"done":                   {Status: model.StatusDone, RemoveMetadata: tasks.ClaimKeys},
		"claimed by another run": {Metadata: tasks.ClaimMetadata("run-2", 100, "box")},
		"claimed by a later run with the same pid": {Metadata: tasks.ClaimMetadata("run-2", 200, "box")},
		"done with the claim left":                 {Status: model.StatusDone},
	} {
		t.Run(name, func(t *testing.T) {
			fake := taskstest.New(active("A", claim("200", "box")))
			listed := activeTasks(t, fake)
			exits := func(int) bool {
				if err := fake.Update(ctx, "A", settle); err != nil {
					t.Fatal(err)
				}
				return false
			}
			sweep, err := ReleaseOrphaned(ctx, fake, listed, exits, "box", ReleaseUnchanged)
			if err != nil || len(sweep.Released)+len(sweep.Failed) != 0 || len(fake.Updates()) != 1 {
				t.Errorf("sweep = %+v, err = %v, updates = %+v", sweep, err, fake.Updates())
			}
		})
	}
}

func TestReleaseAsRetryCountsFromTheTaskAsReadAgain(t *testing.T) {
	stale, current := active("A", claim("200", "box")), active("A", claim("200", "box"))
	current.RetryCount = 2
	fake := taskstest.New(current)
	sweep, err := ReleaseOrphaned(context.Background(), fake, []model.Task{stale}, alive, "box", ReleaseAsRetry)
	if err != nil || len(sweep.Released) != 1 || sweep.Released[0].RetryCount != 3 {
		t.Errorf("sweep = %+v, err = %v", sweep, err)
	}
	if got := fake.Task("A").Metadata["retry-count"]; got != "3" {
		t.Errorf("retry-count = %q", got)
	}
}

func TestReleaseOrphanedStopsBetweenTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := taskstest.New(active("A", claim("200", "box")), active("B", claim("200", "box")))
	fake.FailUpdate = func(string, tasks.Update) error { cancel(); return nil }
	sweep, err := ReleaseOrphaned(ctx, fake, activeTasks(t, fake), alive, "box", ReleaseUnchanged)
	if !errors.Is(err, context.Canceled) || !cmp.Equal([]string{"A"}, refs(sweep.Released)) {
		t.Errorf("sweep = %+v, err = %v", sweep, err)
	}
}
