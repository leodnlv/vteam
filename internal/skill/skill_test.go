package skill

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/skills"
)

func source(content string) fstest.MapFS {
	return fstest.MapFS{
		"SETUP.md":           {Data: []byte("not a skill")},
		"empty/notes.md":     {Data: []byte("not a skill")},
		"vteam/SKILL.md":     {Data: []byte(content)},
		"vteam/refs/more.md": {Data: []byte("more")},
	}
}

func install(t *testing.T, src fs.FS, target string, force bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := Install(src, target, force, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func uninstall(t *testing.T, src fs.FS, target string, force bool) string {
	t.Helper()
	var out bytes.Buffer
	if err := Uninstall(src, target, force, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func wantOutput(t *testing.T, out, want string) {
	t.Helper()
	if !strings.Contains(out, want) {
		t.Errorf("missing %q in:\n%s", want, out)
	}
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
}

func wantMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s exists (err %v)", path, err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func linkSkill(t *testing.T, source, target string) {
	t.Helper()
	if err := os.Symlink(source, filepath.Join(target, "vteam")); err != nil {
		t.Fatal(err)
	}
}

func symlinkedSkill(t *testing.T, target string) (sourceFile string) {
	t.Helper()
	checkout := t.TempDir()
	writeFile(t, filepath.Join(checkout, "cmd", "vteam", "main.go"), "package main")
	source := filepath.Join(checkout, "skills", "vteam")
	sourceFile = filepath.Join(source, "SKILL.md")
	writeFile(t, sourceFile, "checkout")
	linkSkill(t, source, target)
	return sourceFile
}

func TestEmbeddedSkills(t *testing.T) {
	found, err := Discover(skills.FS)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range found {
		names = append(names, s.Name)
	}
	if diff := cmp.Diff([]string{"create-vteam-agent", "vteam", "vteam-submit"}, names); diff != "" {
		t.Error(diff)
	}
}

func TestInstall(t *testing.T) {
	t.Run("writes plain files, creating the target directory", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "nested", "skills")
		wantOutput(t, install(t, source("v1"), target, false), "✓ vteam installed")
		wantFile(t, filepath.Join(target, "vteam", "SKILL.md"), "v1")
		wantFile(t, filepath.Join(target, "vteam", "refs", "more.md"), "more")
		entries, _ := os.ReadDir(target)
		if len(entries) != 1 {
			t.Errorf("entries = %v", entries)
		}
	})

	t.Run("is idempotent", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		wantOutput(t, install(t, source("v1"), target, false), "• vteam up to date")
	})

	t.Run("updates an untouched copy and drops files the new version lacks", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		next := source("v2")
		delete(next, "vteam/refs/more.md")
		wantOutput(t, install(t, next, target, false), "✓ vteam updated")
		wantFile(t, filepath.Join(target, "vteam", "SKILL.md"), "v2")
		wantMissing(t, filepath.Join(target, "vteam", "refs"))
	})

	t.Run("replaces a symlink without touching what it points at", func(t *testing.T) {
		target := t.TempDir()
		sourceFile := symlinkedSkill(t, target)
		wantOutput(t, install(t, source("v1"), target, false), "✓ vteam installed, replacing a symlink")
		wantFile(t, filepath.Join(target, "vteam", "SKILL.md"), "v1")
		wantFile(t, sourceFile, "checkout")
	})

	t.Run("replaces a symlink to a checkout that is gone", func(t *testing.T) {
		target := t.TempDir()
		linkSkill(t, "/does/not/exist/skills/vteam", target)
		install(t, source("v1"), target, false)
		wantFile(t, filepath.Join(target, "vteam", "SKILL.md"), "v1")
	})

	t.Run("keeps an edited copy unless forced", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		file := filepath.Join(target, "vteam", "SKILL.md")
		writeFile(t, file, "mine")
		wantOutput(t, install(t, source("v2"), target, false), "! vteam kept")
		wantFile(t, file, "mine")
		wantOutput(t, install(t, source("v2"), target, true), "✓ vteam overwritten")
		wantFile(t, file, "v2")
	})

	t.Run("keeps a copy with an added file", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		added := filepath.Join(target, "vteam", "notes.md")
		writeFile(t, added, "mine")
		wantOutput(t, install(t, source("v2"), target, false), "! vteam kept")
		wantFile(t, added, "mine")
	})

	t.Run("ignores .DS_Store files", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		writeFile(t, filepath.Join(target, "vteam", ".DS_Store"), "finder")
		wantOutput(t, install(t, source("v2"), target, false), "✓ vteam updated")
	})

	t.Run("keeps a directory it did not write", func(t *testing.T) {
		target := t.TempDir()
		file := filepath.Join(target, "vteam", "SKILL.md")
		writeFile(t, file, "someone else's")
		wantOutput(t, install(t, source("v1"), target, false), "! vteam kept")
		wantFile(t, file, "someone else's")
	})

	t.Run("adopts an identical copy without a marker", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		_ = os.Remove(filepath.Join(target, "vteam", MarkerFile))
		wantOutput(t, install(t, source("v1"), target, false), "✓ vteam updated")
		wantOutput(t, install(t, source("v2"), target, false), "✓ vteam updated")
	})
}

func TestUninstall(t *testing.T) {
	t.Run("removes installed skills, also from an older version", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		wantOutput(t, uninstall(t, source("v2"), target, false), "✓ vteam removed")
		wantMissing(t, filepath.Join(target, "vteam"))
		wantOutput(t, uninstall(t, source("v2"), target, false), "· vteam not installed")
	})

	t.Run("removes a symlink without touching what it points at", func(t *testing.T) {
		target := t.TempDir()
		sourceFile := symlinkedSkill(t, target)
		wantOutput(t, uninstall(t, source("v1"), target, false), "✓ vteam symlink removed")
		wantMissing(t, filepath.Join(target, "vteam"))
		wantFile(t, sourceFile, "checkout")
	})

	t.Run("keeps an edited copy unless forced", func(t *testing.T) {
		target := t.TempDir()
		install(t, source("v1"), target, false)
		file := filepath.Join(target, "vteam", "SKILL.md")
		writeFile(t, file, "mine")
		wantOutput(t, uninstall(t, source("v1"), target, false), "! vteam kept")
		wantFile(t, file, "mine")
		uninstall(t, source("v1"), target, true)
		wantMissing(t, filepath.Join(target, "vteam"))
	})
}

func TestKeepsSymlinksVteamDidNotCreate(t *testing.T) {
	personal := filepath.Join(t.TempDir(), "skills", "vteam")
	writeFile(t, filepath.Join(personal, "SKILL.md"), "mine")
	for name, linked := range map[string]string{
		"skill outside a checkout": personal,
		"dangling elsewhere":       "/does/not/exist",
		"relative":                 "../../dotfiles/skills/vteam",
	} {
		t.Run(name, func(t *testing.T) {
			target := t.TempDir()
			linkSkill(t, linked, target)
			wantOutput(t, install(t, source("v1"), target, false), "! vteam kept")
			wantOutput(t, uninstall(t, source("v1"), target, false), "! vteam kept")
			if got, _ := os.Readlink(filepath.Join(target, "vteam")); got != linked {
				t.Errorf("link = %q, want %q", got, linked)
			}
			wantOutput(t, install(t, source("v1"), target, true), "✓ vteam overwritten")
			wantFile(t, filepath.Join(target, "vteam", "SKILL.md"), "v1")
		})
	}
	wantFile(t, filepath.Join(personal, "SKILL.md"), "mine")
}

func TestTargets(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	if got, _ := ClaudeDir(); got != "/home/me/.claude/skills" {
		t.Errorf("claude = %q", got)
	}
	for env, want := range map[string]string{
		"":           "/home/me/.pi/agent/skills",
		"/custom/pi": "/custom/pi/skills",
		"~/dots/pi":  "/home/me/dots/pi/skills",
	} {
		t.Setenv("PI_CODING_AGENT_DIR", env)
		if got, _ := PiDir(); got != want {
			t.Errorf("pi with %q = %q, want %q", env, got, want)
		}
	}
}
