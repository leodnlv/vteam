// Package statedir locates vteam's local state outside the repositories it works on: one root per user
// (VTEAM_STATE_DIR, else $XDG_STATE_HOME/vteam, else ~/.local/state/vteam) with a directory per project and a
// registry of the projects (projects.json) that maps each to its repository.
package statedir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/atomicfile"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/lock"
)

// Env overrides the state root.
const Env = "VTEAM_STATE_DIR"

func Root() (string, error) {
	if dir := os.Getenv(Env); dir != "" {
		return filepath.Abs(dir)
	}
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "vteam"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate the vteam state directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "vteam"), nil
}

// Project is one vteam project: Name is its tasks.project, Key the directory name of its state.
type Project struct {
	Name string
	Key  string
	Repo string
	Root string
}

func (p Project) Dir() string       { return filepath.Join(p.Root, "projects", p.Key) }
func (p Project) Worktrees() string { return WorktreesDir(p.Dir()) }

// WorktreesDir is where the worktrees of the project with state directory dir go.
func WorktreesDir(dir string) string { return filepath.Join(dir, "worktrees") }

// Key turns a project name into a directory name: lowercase, runs of anything but [a-z0-9._] become "-".
func Key(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	key := strings.Trim(b.String(), "-.")
	if key == "" {
		return "project"
	}
	return key
}

// ProjectName reads tasks.project leniently, so state stays reachable with a config that fails validation.
// It falls back to the directory name, the default `vteam init` writes.
func ProjectName(repo string) string {
	var raw struct {
		Tasks struct {
			Project string `json:"project"`
		} `json:"tasks"`
	}
	if data, err := os.ReadFile(config.ConfigPath(repo)); err == nil && json.Unmarshal(data, &raw) == nil && raw.Tasks.Project != "" {
		return raw.Tasks.Project
	}
	return filepath.Base(repo)
}

func canonical(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

// Open resolves the project of repo under the state root and registers it. Notices describe what changed.
func Open(repo string) (Project, []string, error) {
	root, err := Root()
	if err != nil {
		return Project{}, nil, err
	}
	return OpenIn(root, repo)
}

// OpenIn is Open with an explicit state root.
//
// A project whose key is registered to another repository that still uses it is refused, unless both are
// checkouts (git worktrees) of the same repository: those share the project, and the registry keeps the first.
// A key whose repository is gone, or no longer uses it, is taken over (the repository moved). When repo is registered under another key
// (tasks.project was renamed), its state directory moves to the new key unless that one already exists.
func OpenIn(root, repo string) (Project, []string, error) {
	repo = canonical(repo)
	name := ProjectName(repo)
	p := Project{Name: name, Key: Key(name), Repo: repo, Root: root}
	var notices []string
	err := withRegistry(root, func(reg *Registry) (bool, error) {
		entry, known := reg.Projects[p.Key]
		if known && entry.Repo == repo {
			return false, nil
		}
		if known && UsesKey(entry.Repo, p.Key) {
			if sameRepository(entry.Repo, repo) {
				return false, nil
			}
			return false, fmt.Errorf("aven project %q is already used by %s; give this project another tasks.project in vteam.config.json", name, entry.Repo)
		}
		if known {
			notices = append(notices, fmt.Sprintf("project %s moved from %s", name, entry.Repo))
		}
		for oldKey, old := range reg.Projects {
			if oldKey == p.Key || old.Repo != repo {
				continue
			}
			delete(reg.Projects, oldKey)
			from := filepath.Join(root, "projects", oldKey)
			if _, err := os.Stat(from); err != nil {
				continue
			}
			if _, err := os.Stat(p.Dir()); err == nil {
				notices = append(notices, fmt.Sprintf("tasks.project changed from %s to %s; the old state stays in %s", oldKey, p.Key, Short(from)))
				continue
			}
			if err := os.MkdirAll(filepath.Dir(p.Dir()), 0o755); err != nil {
				return false, err
			}
			if err := os.Rename(from, p.Dir()); err != nil {
				return false, err
			}
			notices = append(notices, fmt.Sprintf("tasks.project changed from %s to %s; moved its state", oldKey, p.Key))
		}
		reg.Projects[p.Key] = Entry{Name: name, Repo: repo}
		return true, nil
	})
	return p, notices, err
}

// sameRepository reports whether a and b are checkouts of one git repository (they share its common dir).
func sameRepository(a, b string) bool {
	commonA, commonB := gitCommonDir(a), gitCommonDir(b)
	return commonA != "" && commonA == commonB
}

func gitCommonDir(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return ""
	}
	return canonical(strings.TrimSpace(string(out)))
}

// UsesKey reports whether repo is still a vteam project whose tasks.project maps to key.
func UsesKey(repo, key string) bool {
	if _, err := os.Stat(config.ConfigPath(repo)); err != nil {
		return false
	}
	return Key(ProjectName(repo)) == key
}

type Entry struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
}

type Registry struct {
	Projects map[string]Entry `json:"projects"`
}

func registryPath(root string) string { return filepath.Join(root, "projects.json") }

func readRegistry(root string) (*Registry, error) {
	reg := &Registry{Projects: map[string]Entry{}}
	data, err := os.ReadFile(registryPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return reg, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, reg); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", registryPath(root), err)
	}
	if reg.Projects == nil {
		reg.Projects = map[string]Entry{}
	}
	return reg, nil
}

// withRegistry runs fn on the registry under its lock and writes it back when fn reports a change.
func withRegistry(root string, fn func(*Registry) (bool, error)) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	l, err := lock.Acquire(context.Background(), registryPath(root), "registry", 10*time.Second)
	if err != nil {
		return err
	}
	defer l.Release()
	reg, err := readRegistry(root)
	if err != nil {
		return err
	}
	changed, err := fn(reg)
	if err != nil || !changed {
		return err
	}
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(registryPath(root), append(data, '\n'), 0o644)
}

// Listed is a registered project. Missing means its repository no longer holds a vteam project; RenamedTo is the
// key its repository uses now, when that changed (the state moves on the next command run there). ClashesWith is
// the repository that already uses RenamedTo, which blocks the move.
type Listed struct {
	Project
	Missing     bool
	RenamedTo   string
	ClashesWith string
}

func inspect(p Project) Listed {
	l := Listed{Project: p}
	if _, err := os.Stat(config.ConfigPath(p.Repo)); err != nil {
		l.Missing = true
	} else if key := Key(ProjectName(p.Repo)); key != p.Key {
		l.RenamedTo = key
	}
	return l
}

// List returns the registered projects sorted by key.
func List(root string) ([]Listed, error) {
	reg, err := readRegistry(root)
	if err != nil {
		return nil, err
	}
	var out []Listed
	for key, e := range reg.Projects {
		l := inspect(Project{Name: e.Name, Key: key, Repo: e.Repo, Root: root})
		if other, ok := reg.Projects[l.RenamedTo]; ok && other.Repo != e.Repo && UsesKey(other.Repo, l.RenamedTo) {
			l.ClashesWith = other.Repo
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b Listed) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// Find returns the registered project with key.
func Find(root, key string) (Project, bool) {
	reg, err := readRegistry(root)
	if err != nil {
		return Project{}, false
	}
	e, ok := reg.Projects[key]
	if !ok {
		return Project{}, false
	}
	return Project{Name: e.Name, Key: key, Repo: e.Repo, Root: root}, true
}

// Prune unregisters the missing projects and deletes their state directories. Renamed projects are kept.
func Prune(root string) ([]Project, error) {
	var pruned []Project
	err := withRegistry(root, func(reg *Registry) (bool, error) {
		for key, e := range reg.Projects {
			p := Project{Name: e.Name, Key: key, Repo: e.Repo, Root: root}
			if !inspect(p).Missing {
				continue
			}
			if err := os.RemoveAll(p.Dir()); err != nil {
				return len(pruned) > 0, err
			}
			delete(reg.Projects, key)
			pruned = append(pruned, p)
		}
		return len(pruned) > 0, nil
	})
	slices.SortFunc(pruned, func(a, b Project) int { return strings.Compare(a.Key, b.Key) })
	return pruned, err
}

// Short abbreviates the home directory in path to ~.
func Short(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return filepath.Join("~", rest)
	}
	return path
}

// LegacyWorktreesDir is the in-repo worktree directory of vteam versions before the central state (worktreeDir
// in vteam.config.json, default .vteam-worktrees), or "" when it does not exist. Worktrees left there are still
// cleaned up, but no new ones go there.
func LegacyWorktreesDir(repo string) string {
	var raw struct {
		WorktreeDir string `json:"worktreeDir"`
	}
	dir := ".vteam-worktrees"
	if data, err := os.ReadFile(config.ConfigPath(repo)); err == nil && json.Unmarshal(data, &raw) == nil && raw.WorktreeDir != "" {
		dir = raw.WorktreeDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repo, dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// WorktreeDirs are the directories vteam's worktrees of repo live in: the central one, then the legacy one.
func WorktreeDirs(state, repo string) []string {
	dirs := []string{WorktreesDir(state)}
	if legacy := LegacyWorktreesDir(repo); legacy != "" {
		dirs = append(dirs, legacy)
	}
	return dirs
}
