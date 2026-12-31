package tasks

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

const (
	// detailSettleTime is how long a task must have been unchanged for its details to be cached: updated_at only
	// has seconds, and notes, which do not move it, are mostly written right after another change.
	detailSettleTime = 10 * time.Minute
	// detailMaxAge bounds how long a note that left updated_at alone can go unseen.
	detailMaxAge = 10 * time.Minute
)

// DetailCache keeps the task details read by aven show between the refreshes of a long-lived view, for any number
// of projects. Its tasks are shared between refreshes and must not be modified. Safe for concurrent use.
type DetailCache struct {
	now func() time.Time

	mu      sync.Mutex
	entries map[detailKey]cachedDetail
	// generation counts Forget calls, so a refresh that began before one does not store what it read.
	generation int
}

type detailScope struct{ workspace, project, label string }

type detailKey struct {
	scope detailScope
	ref   string
}

type cachedDetail struct {
	row     string
	task    model.Task
	expires time.Time
}

func NewDetailCache(now func() time.Time) *DetailCache {
	return &DetailCache{now: now, entries: map[detailKey]cachedDetail{}}
}

// NewAven returns a manager for one refresh of cfg's project. Its lists reuse cached details and read a task they
// both need only once, so it must not outlive the refresh.
func (c *DetailCache) NewAven(cfg config.Tasks) *Aven {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := NewAven(cfg)
	a.details = &detailRefresh{
		cache: c, scope: detailScope{cfg.Workspace, cfg.Project, cfg.Label}, generation: c.generation, reads: map[string]*detailRead{},
	}
	return a
}

// Forget makes the next refresh read every task again.
func (c *DetailCache) Forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	clear(c.entries)
}

type detailRefresh struct {
	cache      *DetailCache
	scope      detailScope
	generation int

	mu    sync.Mutex
	reads map[string]*detailRead
}

type detailRead struct {
	done chan struct{}
	task model.Task
	err  error
}

type showFunc func(ctx context.Context, ref string) (model.Task, error)

func (r *detailRefresh) load(ctx context.Context, l listedTask, show showFunc) (model.Task, error) {
	if task, ok := r.cached(l); ok {
		return task, nil
	}
	r.mu.Lock()
	if other, ok := r.reads[l.row]; ok {
		r.mu.Unlock()
		<-other.done
		if other.err != nil {
			return show(ctx, l.ref)
		}
		return other.task, nil
	}
	read := &detailRead{done: make(chan struct{})}
	r.reads[l.row] = read
	r.mu.Unlock()

	readAt := r.cache.now()
	read.task, read.err = show(ctx, l.ref)
	close(read.done)
	if read.err == nil {
		r.store(l, read.task, readAt)
	}
	return read.task, read.err
}

func (r *detailRefresh) cached(l listedTask) (model.Task, bool) {
	c := r.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[detailKey{r.scope, l.ref}]
	if !ok || e.row != l.row || !c.now().Before(e.expires) {
		return model.Task{}, false
	}
	return e.task, true
}

func (r *detailRefresh) store(l listedTask, task model.Task, readAt time.Time) {
	if l.updatedAt.IsZero() || readAt.Sub(l.updatedAt) < detailSettleTime {
		return
	}
	c := r.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.generation != c.generation {
		return
	}
	// The random part keeps tasks read by the same refresh from all expiring in the same later one.
	expires := readAt.Add(detailMaxAge - rand.N(detailMaxAge/2))
	c.entries[detailKey{r.scope, l.ref}] = cachedDetail{row: l.row, task: task, expires: expires}
}

// keepOnly drops the project's tasks that are not in listed.
func (r *detailRefresh) keepOnly(listed []model.Task) {
	refs := make(map[string]bool, len(listed))
	for _, t := range listed {
		refs[t.Ref] = true
	}
	c := r.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.scope == r.scope && !refs[k.ref] {
			delete(c.entries, k)
		}
	}
}
