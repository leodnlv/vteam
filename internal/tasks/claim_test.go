package tasks_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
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

func TestHostname(t *testing.T) {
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
