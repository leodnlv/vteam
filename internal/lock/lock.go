// Package lock implements advisory file locks as directories created with an atomic mkdir.
package lock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const StaleAfter = 30 * time.Minute

type Info struct {
	PID       int    `json:"pid"`
	Timestamp int64  `json:"timestamp"`
	Agent     string `json:"agent"`
	// RunID is empty in locks no agent run holds, and in those written by versions that did not record it.
	RunID string `json:"runId,omitempty"`
}

func (i Info) Time() time.Time { return time.UnixMilli(i.Timestamp) }

type Lock struct {
	Path string
}

// Release removes the lock only while this process still owns it, so a lock broken and re-acquired by someone else survives.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	if info, err := readInfo(l.Path); err == nil && info.PID == os.Getpid() {
		_ = os.RemoveAll(l.Path)
	}
}

func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func Dir(resource string) string { return resource + ".lock" }

func readInfo(lockDir string) (Info, error) {
	var info Info
	data, err := os.ReadFile(filepath.Join(lockDir, "info.json"))
	if err != nil {
		return info, err
	}
	err = json.Unmarshal(data, &info)
	return info, err
}

func writeInfo(lockDir string, data []byte) error {
	tmp := filepath.Join(lockDir, "info.json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(lockDir, "info.json"))
}

// ReadLive returns the lock's info when its holder is still alive.
func ReadLive(lockDir string) (Info, bool) {
	info, err := readInfo(lockDir)
	if err != nil || !IsProcessAlive(info.PID) {
		return Info{}, false
	}
	return info, true
}

func isStale(lockDir string) bool {
	info, err := readInfo(lockDir)
	if err != nil {
		stat, statErr := os.Stat(lockDir)
		return statErr != nil || time.Since(stat.ModTime()) > StaleAfter
	}
	return !IsProcessAlive(info.PID)
}

// removeStale moves the lock aside before checking it again, so two waiters cannot both delete one lock and a lock re-created in between is never deleted.
func removeStale(lockDir string) bool {
	graveyard := fmt.Sprintf("%s.stale-%d-%d-%d", lockDir, os.Getpid(), time.Now().UnixNano(), rand.Int64())
	if err := os.Rename(lockDir, graveyard); err != nil {
		return false
	}
	if !isStale(graveyard) {
		_ = os.Rename(graveyard, lockDir)
		return false
	}
	_ = os.RemoveAll(graveyard)
	return true
}

func Acquire(ctx context.Context, resource, agent string, timeout time.Duration) (*Lock, error) {
	return AcquireForRun(ctx, resource, agent, "", timeout)
}

// AcquireForRun is Acquire for an agent run, whose ID the lock records.
func AcquireForRun(ctx context.Context, resource, agent, runID string, timeout time.Duration) (*Lock, error) {
	dir := Dir(resource)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			info, _ := json.Marshal(Info{PID: os.Getpid(), Timestamp: time.Now().UnixMilli(), Agent: agent, RunID: runID})
			if err := writeInfo(dir, info); err != nil {
				_ = os.RemoveAll(dir)
				return nil, err
			}
			return &Lock{Path: dir}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if isStale(dir) && removeStale(dir) {
			continue
		}
		wait := 500*time.Millisecond + rand.N(500*time.Millisecond)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, fmt.Errorf("timeout acquiring lock on %s", resource)
}

// ErrHeld is returned by TryAcquire when a live process holds the lock.
var ErrHeld = errors.New("lock is held")

// TryAcquire is Acquire without waiting: it still breaks a stale lock.
func TryAcquire(resource, agent string) (*Lock, error) {
	// Acquire looks at the context only when it is about to wait, so a canceled one makes it give up right there.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l, err := Acquire(ctx, resource, agent, time.Minute)
	if errors.Is(err, context.Canceled) {
		return nil, ErrHeld
	}
	return l, err
}

// BreakStale removes the lock when its holder is dead, or when it has no readable info and is older than StaleAfter.
func BreakStale(resource string) bool {
	dir := Dir(resource)
	if _, err := os.Stat(dir); err != nil || !isStale(dir) {
		return false
	}
	return removeStale(dir)
}
