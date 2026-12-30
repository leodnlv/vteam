package statedir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/git/gittest"
)

func repo(t *testing.T, dirName, project string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), dirName)
	setProject(t, dir, project)
	return canonical(dir)
}

func setProject(t *testing.T, dir, project string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "vteam"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"baseBranch":"main","platform":"github","tasks":{"project":"` + project + `","maxRetries":3}}`
	if err := os.WriteFile(config.ConfigPath(dir), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, root, dir string) (Project, []string) {
	t.Helper()
	p, notices, err := OpenIn(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	return p, notices
}

func TestRoot(t *testing.T) {
	t.Setenv(Env, "")
	t.Setenv("XDG_STATE_HOME", "/xdg")
	if got, _ := Root(); got != "/xdg/vteam" {
		t.Errorf("XDG root = %s", got)
	}
	t.Setenv(Env, "/custom")
	if got, _ := Root(); got != "/custom" {
		t.Errorf("override root = %s", got)
	}
	t.Setenv(Env, "")
	t.Setenv("XDG_STATE_HOME", "")
	home, _ := os.UserHomeDir()
	if got, _ := Root(); got != filepath.Join(home, ".local", "state", "vteam") {
		t.Errorf("default root = %s", got)
	}
}

func TestKey(t *testing.T) {
	for in, want := range map[string]string{"my-app": "my-app", "My App": "my-app", "a/b": "a-b", "..": "project", "v1.2_x": "v1.2_x", "": "project"} {
		if got := Key(in); got != want {
			t.Errorf("Key(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectNameFallsBackToTheDirectoryName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	if got := ProjectName(dir); got != "shop" {
		t.Errorf("without config = %q", got)
	}
	setProject(t, dir, "storefront")
	if got := ProjectName(dir); got != "storefront" {
		t.Errorf("with config = %q", got)
	}
	_ = os.WriteFile(config.ConfigPath(dir), []byte(`{"tasks":{"project":"lenient"},"bogus":true}`), 0o644)
	if got := ProjectName(dir); got != "lenient" {
		t.Errorf("invalid config = %q", got)
	}
}

func TestOpenRegistersTheProject(t *testing.T) {
	root := t.TempDir()
	dir := repo(t, "app", "App")
	p, notices := open(t, root, dir)
	want := Project{Name: "App", Key: "app", Repo: dir, Root: root}
	if diff := cmp.Diff(want, p); diff != "" || len(notices) != 0 {
		t.Errorf("project %s notices %v", diff, notices)
	}
	if p.Dir() != filepath.Join(root, "projects", "app") || WorktreesDir(p.Dir()) != filepath.Join(root, "projects", "app", "worktrees") {
		t.Errorf("dirs = %s %s", p.Dir(), WorktreesDir(p.Dir()))
	}
	if listed, err := List(root); err != nil || len(listed) != 1 || listed[0].Project != p {
		t.Errorf("listed = %+v err %v", listed, err)
	}
	if _, notices = open(t, root, dir); len(notices) != 0 {
		t.Errorf("reopening noticed %v", notices)
	}
}

func TestOpenRefusesAKeyAnotherRepositoryUses(t *testing.T) {
	root := t.TempDir()
	open(t, root, repo(t, "one", "app"))
	_, _, err := OpenIn(root, repo(t, "two", "app"))
	if err == nil || !strings.Contains(err.Error(), `aven project "app" is already used by`) {
		t.Errorf("err = %v", err)
	}
}

func TestCheckoutsOfOneRepositoryShareTheProject(t *testing.T) {
	root := t.TempDir()
	main := gittest.Init(t)
	setProject(t, main, "app")
	wt := filepath.Join(t.TempDir(), "feature")
	gittest.Run(t, main, "worktree", "add", "-q", "-b", "feature", wt)
	setProject(t, wt, "app")

	first, _ := open(t, root, main)
	second, notices := open(t, root, wt)
	if second.Dir() != first.Dir() || second.Repo != canonical(wt) || len(notices) != 0 {
		t.Errorf("worktree project %+v notices %v", second, notices)
	}
	if listed, _ := List(root); len(listed) != 1 || listed[0].Key != "app" || listed[0].Repo != canonical(main) {
		t.Errorf("listed = %+v, want the first checkout", listed)
	}
}

func TestOpenTakesOverTheKeyOfAMovedRepository(t *testing.T) {
	root := t.TempDir()
	old := repo(t, "old", "app")
	p, _ := open(t, root, old)
	_ = os.MkdirAll(p.Dir(), 0o755)
	_ = os.WriteFile(filepath.Join(p.Dir(), "kept"), nil, 0o644)
	_ = os.RemoveAll(old)

	moved := repo(t, "new", "app")
	p, notices := open(t, root, moved)
	if p.Repo != moved || len(notices) != 1 || !strings.Contains(notices[0], "moved from "+old) {
		t.Errorf("project %+v notices %v", p, notices)
	}
	if _, err := os.Stat(filepath.Join(p.Dir(), "kept")); err != nil {
		t.Error("state lost on move")
	}
}

func TestOpenMovesTheStateOfARenamedProject(t *testing.T) {
	root := t.TempDir()
	dir := repo(t, "app", "app")
	p, _ := open(t, root, dir)
	_ = os.MkdirAll(p.Dir(), 0o755)
	_ = os.WriteFile(filepath.Join(p.Dir(), "kept"), nil, 0o644)

	setProject(t, dir, "shop")
	listed, _ := List(root)
	if len(listed) != 1 || listed[0].RenamedTo != "shop" || listed[0].Missing {
		t.Errorf("listed = %+v", listed)
	}
	renamed, notices := open(t, root, dir)
	if renamed.Key != "shop" || len(notices) != 1 || !strings.Contains(notices[0], "moved its state") {
		t.Errorf("project %+v notices %v", renamed, notices)
	}
	if _, err := os.Stat(filepath.Join(renamed.Dir(), "kept")); err != nil {
		t.Error("state not moved")
	}
	if listed, err := List(root); err != nil || len(listed) != 1 || listed[0].Key != "shop" {
		t.Errorf("listed = %+v err %v, want only the new key", listed, err)
	}
}

func TestOpenLeavesTheOldStateWhenTheRenamedKeyHasStateAlready(t *testing.T) {
	root := t.TempDir()
	dir := repo(t, "app", "app")
	p, _ := open(t, root, dir)
	_ = os.MkdirAll(p.Dir(), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "projects", "shop"), 0o755)

	setProject(t, dir, "shop")
	_, notices := open(t, root, dir)
	if len(notices) != 1 || !strings.Contains(notices[0], "the old state stays in") {
		t.Errorf("notices %v", notices)
	}
	if _, err := os.Stat(p.Dir()); err != nil {
		t.Error("old state removed")
	}
}

func TestPruneDeletesOnlyMissingProjects(t *testing.T) {
	root := t.TempDir()
	gone, renamed, kept := repo(t, "gone", "gone"), repo(t, "renamed", "renamed"), repo(t, "kept", "kept")
	var dirs []string
	for _, dir := range []string{gone, renamed, kept} {
		p, _ := open(t, root, dir)
		_ = os.MkdirAll(p.Dir(), 0o755)
		dirs = append(dirs, p.Dir())
	}
	_ = os.RemoveAll(gone)
	setProject(t, renamed, "other")

	pruned, err := Prune(root)
	if err != nil || len(pruned) != 1 || pruned[0].Key != "gone" {
		t.Fatalf("pruned %+v err %v", pruned, err)
	}
	if _, err := os.Stat(dirs[0]); !os.IsNotExist(err) {
		t.Error("state of the missing project kept")
	}
	for _, dir := range dirs[1:] {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s deleted", dir)
		}
	}
	listed, _ := List(root)
	var keys []string
	for _, l := range listed {
		keys = append(keys, l.Key)
	}
	if diff := cmp.Diff([]string{"kept", "renamed"}, keys); diff != "" {
		t.Error(diff)
	}
}

func TestLegacyWorktreesDir(t *testing.T) {
	dir := repo(t, "app", "app")
	if got := LegacyWorktreesDir(dir); got != "" {
		t.Errorf("without a legacy dir = %q", got)
	}
	_ = os.MkdirAll(filepath.Join(dir, ".vteam-worktrees"), 0o755)
	if got := LegacyWorktreesDir(dir); got != filepath.Join(dir, ".vteam-worktrees") {
		t.Errorf("default legacy dir = %q", got)
	}
	_ = os.WriteFile(config.ConfigPath(dir), []byte(`{"worktreeDir":".wt"}`), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".wt"), 0o755)
	if diff := cmp.Diff([]string{"/s/worktrees", filepath.Join(dir, ".wt")}, WorktreeDirs("/s", dir)); diff != "" {
		t.Error(diff)
	}
}

func TestShort(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := Short(filepath.Join(home, ".local", "state")); got != filepath.Join("~", ".local", "state") {
		t.Errorf("Short = %q", got)
	}
	if got := Short("/elsewhere"); got != "/elsewhere" {
		t.Errorf("Short = %q", got)
	}
}
