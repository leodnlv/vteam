package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
)

var cacheStart = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

type listRow map[string]any

func settledRow(ref string) listRow {
	return listRow{"ref": ref, "status": "todo", "labels": []string{"vteam"}, "updated_at": "2026-11-05T09:00:00Z"}
}

// refreshHarness refreshes one DetailCache against a fake aven, recording which tasks each refresh shows.
type refreshHarness struct {
	t     *testing.T
	cache *DetailCache
	now   time.Time
	rows  []listRow
	// showErr fails the show of a ref.
	showErr map[string]error
	notes   map[string]string

	mu    sync.Mutex
	shown []string
}

func newRefreshHarness(t *testing.T, rows ...listRow) *refreshHarness {
	h := &refreshHarness{t: t, now: cacheStart, rows: rows, showErr: map[string]error{}, notes: map[string]string{}}
	h.cache = NewDetailCache(func() time.Time { return h.now })
	return h
}

func (h *refreshHarness) aven(cfg config.Tasks) *Aven {
	a := h.cache.NewAven(cfg)
	a.Exec = &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		args := c.Args
		if args[0] == "--workspace" {
			args = args[2:]
		}
		if args[0] == "list" {
			data, err := json.Marshal(h.rows)
			return string(data), err
		}
		h.mu.Lock()
		h.shown = append(h.shown, args[1])
		h.mu.Unlock()
		if err := h.showErr[args[1]]; err != nil {
			return "", err
		}
		return detail(args[1], map[string]any{"notes": []map[string]string{{"body": h.notes[args[1]]}}}), nil
	}}
	return a
}

// refresh loads the index and the ready tasks the way one Overview refresh does, and returns the refs shown.
func (h *refreshHarness) refresh() []string {
	h.t.Helper()
	h.shown = nil
	a := h.aven(testConfig)
	var wg sync.WaitGroup
	var idx Index
	var idxErr, readyErr error
	wg.Go(func() { idx, idxErr = a.GetIndex(context.Background()) })
	wg.Go(func() { _, readyErr = a.ListReady(context.Background()) })
	wg.Wait()
	if err := errors.Join(idxErr, readyErr); err != nil {
		h.t.Fatal(err)
	}
	if len(idx.All) != len(h.rows) {
		h.t.Fatalf("index has %d tasks, want %d", len(idx.All), len(h.rows))
	}
	for i, task := range idx.All {
		if task.Ref != h.rows[i]["ref"] {
			h.t.Fatalf("task %d = %s, want %s", i, task.Ref, h.rows[i]["ref"])
		}
	}
	slices.Sort(h.shown)
	return h.shown
}

func (h *refreshHarness) expectShown(want ...string) {
	h.t.Helper()
	if diff := cmp.Diff(want, h.refresh()); diff != "" {
		h.t.Errorf("shown tasks: %s", diff)
	}
}

func TestDetailCacheReadsSettledTasksOnce(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"), settledRow("B"))
	h.expectShown("A", "B")
	h.now = h.now.Add(30 * time.Second)
	h.expectShown()
}

func TestDetailCacheRereadsAChangedListRow(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"), settledRow("B"))
	h.refresh()
	h.rows[0]["labels"] = []string{"vteam", "review"}
	h.expectShown("A")
	h.expectShown()
}

func TestDetailCacheRereadsRecentlyUpdatedTasks(t *testing.T) {
	recent := settledRow("A")
	recent["updated_at"] = cacheStart.Add(-detailSettleTime + time.Second).Format(time.RFC3339)
	undated := settledRow("B")
	delete(undated, "updated_at")
	h := newRefreshHarness(t, recent, undated)
	h.expectShown("A", "B")
	h.expectShown("A", "B")
	h.now = h.now.Add(time.Second)
	h.expectShown("A", "B")
	h.expectShown("B")
}

func TestDetailCacheExpires(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"))
	h.refresh()
	h.notes["A"] = "added by hand"
	h.now = h.now.Add(detailMaxAge)
	h.expectShown("A")
	idx, err := h.aven(testConfig).GetIndex(context.Background())
	if err != nil || idx.All[0].Notes[0].Body != "added by hand" {
		t.Errorf("index = %+v, err %v", idx.All, err)
	}
}

func TestDetailCacheSpreadsExpiry(t *testing.T) {
	var rows []listRow
	for i := range 100 {
		rows = append(rows, settledRow(fmt.Sprintf("T%03d", i)))
	}
	h := newRefreshHarness(t, rows...)
	h.refresh()
	h.now = h.now.Add(detailMaxAge * 3 / 4)
	if n := len(h.refresh()); n == 0 || n == len(rows) {
		t.Errorf("%d of %d tasks expired together", n, len(rows))
	}
}

func TestDetailCacheForget(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"))
	h.refresh()
	h.cache.Forget()
	h.expectShown("A")
	h.expectShown()

	started := h.aven(testConfig)
	h.cache.Forget()
	if _, err := started.GetIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.expectShown("A")
}

func TestDetailCacheDropsUnlistedTasks(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"), settledRow("B"))
	h.refresh()
	h.rows = h.rows[:1]
	h.refresh()
	if n := len(h.cache.entries); n != 1 {
		t.Errorf("%d tasks cached, want 1", n)
	}
	h.rows = nil
	h.refresh()
	if n := len(h.cache.entries); n != 0 {
		t.Errorf("%d tasks cached, want none", n)
	}
}

func TestDetailCacheNeverKeepsErrors(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"))
	h.showErr["A"] = errors.New("database locked")
	a := h.aven(testConfig)
	if _, err := a.GetIndex(context.Background()); err == nil {
		t.Fatal("failing show ignored")
	}
	delete(h.showErr, "A")
	if _, err := a.ListReady(context.Background()); err != nil {
		t.Errorf("the other list of the same refresh got the error: %v", err)
	}
	h.expectShown("A")
}

func TestDetailCacheReadsEachTaskOncePerRefresh(t *testing.T) {
	recent := settledRow("A")
	recent["updated_at"] = cacheStart.Format(time.RFC3339)
	newRefreshHarness(t, recent).expectShown("A")
}

func TestDetailCacheSeparatesProjects(t *testing.T) {
	h := newRefreshHarness(t, settledRow("A"))
	h.refresh()
	for _, cfg := range []config.Tasks{
		{Project: "other", Label: testConfig.Label},
		{Project: testConfig.Project, Label: "other"},
		{Project: testConfig.Project, Label: testConfig.Label, Workspace: "other"},
	} {
		h.shown = nil
		if _, err := h.aven(cfg).GetIndex(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.shown) != 1 {
			t.Errorf("%+v reused another project's details", cfg)
		}
	}
	h.expectShown()
}

// The cache is only right as long as aven behaves like this: a list row shows label edits by itself, and
// updated_at moves with metadata but not with notes, which is why cached details expire.
func TestAvenUpdatedAtIgnoresNotesAndLabels(t *testing.T) {
	ctx := context.Background()
	a, run := realAven(t)
	ref, err := a.Create(ctx, finding, "improver", nil)
	if err != nil {
		t.Fatal(err)
	}
	row := func() (updatedAt string, labels []string) {
		var rows []struct {
			UpdatedAt string `json:"updated_at"`
			Labels    []string
		}
		if err := json.Unmarshal([]byte(run("list", "--project", testConfig.Project, "--json")), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("rows = %+v, err %v", rows, err)
		}
		if _, err := time.Parse(time.RFC3339, rows[0].UpdatedAt); err != nil {
			t.Fatal(err)
		}
		return rows[0].UpdatedAt, rows[0].Labels
	}
	created, _ := row()
	time.Sleep(1100 * time.Millisecond)

	if err := a.AddNote(ctx, ref, "a note"); err != nil {
		t.Fatal(err)
	}
	if got, _ := row(); got != created {
		t.Errorf("a note moved updated_at from %s to %s", created, got)
	}
	if err := a.Update(ctx, ref, Update{AddLabels: []string{"extra"}}); err != nil {
		t.Fatal(err)
	}
	if got, labels := row(); got != created || !slices.Contains(labels, "extra") {
		t.Errorf("after a label edit: updated_at %s (was %s), labels %v", got, created, labels)
	}
	if err := a.Update(ctx, ref, Update{Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := row(); got == created {
		t.Error("a metadata edit left updated_at unchanged")
	}
}

func TestDetailCacheAgainstRealAven(t *testing.T) {
	ctx := context.Background()
	real, _ := realAven(t)
	ref, err := real.Create(ctx, finding, "improver", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := real.Update(ctx, ref, Update{Status: "todo"}); err != nil {
		t.Fatal(err)
	}
	cache := NewDetailCache(func() time.Time { return time.Now().Add(2 * detailSettleTime) })
	for i, want := range []int{1, 0} {
		counted := &execx.Fake{Handler: func(c execx.Cmd) (string, error) { return execx.OS{}.Run(ctx, c) }}
		a := cache.NewAven(testConfig)
		a.Exec, a.GlobalArgs = counted, real.GlobalArgs
		if _, err := a.GetIndex(ctx); err != nil {
			t.Fatal(err)
		}
		ready, err := a.ListReady(ctx)
		if err != nil || len(ready) != 1 || ready[0].Metadata["found-by"] != "improver" {
			t.Fatalf("ready = %+v, err %v", ready, err)
		}
		shows := 0
		for _, args := range argsOf(counted) {
			if slices.Contains(args, "show") {
				shows++
			}
		}
		if shows != want {
			t.Errorf("refresh %d ran %d aven show, want %d", i+1, shows, want)
		}
	}
}
