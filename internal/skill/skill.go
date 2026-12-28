// Package skill installs the skills embedded in the vteam binary as plain files into a coding agent's skills directory.
package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/statedir"
)

// MarkerFile holds the hash of the files vteam wrote, so a later install or uninstall can tell its own untouched copy
// from one the user changed.
const MarkerFile = ".vteam-skill"

type Skill struct {
	Name  string
	Files fs.FS
}

type state int

const (
	missing state = iota
	symlink
	managed
	foreign
)

func ClaudeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "skills"), nil
}

// PiDir is the skills directory of the pi coding agent, which keeps its configuration in PI_CODING_AGENT_DIR.
func PiDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	switch {
	case dir == "":
		dir = filepath.Join(home, ".pi", "agent")
	case dir == "~" || strings.HasPrefix(dir, "~/"):
		dir = filepath.Join(home, dir[1:])
	}
	return filepath.Abs(filepath.Join(dir, "skills"))
}

func Discover(source fs.FS) ([]Skill, error) {
	entries, err := fs.ReadDir(source, ".")
	if err != nil {
		return nil, err
	}
	var skills []Skill
	for _, e := range entries {
		if _, err := fs.Stat(source, e.Name()+"/SKILL.md"); !e.IsDir() || err != nil {
			continue
		}
		files, err := fs.Sub(source, e.Name())
		if err != nil {
			return nil, err
		}
		skills = append(skills, Skill{Name: e.Name(), Files: files})
	}
	return skills, nil
}

// Install copies every skill in source into target. Symlinks to a checkout, which older versions of vteam created, are
// replaced; anything else vteam did not write, or that was changed since, is only replaced with force.
func Install(source fs.FS, target string, force bool, out io.Writer) error {
	skills, err := Discover(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	fmt.Fprintln(out, log.FormatBanner("skill install", statedir.Short(target)))
	for _, s := range skills {
		dest := filepath.Join(target, s.Name)
		want, err := hash(s.Files)
		if err != nil {
			return err
		}
		current, installed, err := inspect(dest, want)
		if err != nil {
			return err
		}
		if current == foreign && !force {
			printKept(out, s.Name)
			continue
		}
		if current == managed && installed == want && readMarker(dest) == want {
			printItem(out, ansi.Info("•"), s.Name, "up to date")
			continue
		}
		if err := replace(s, dest, want); err != nil {
			return err
		}
		outcome := "updated"
		switch current {
		case missing:
			outcome = "installed"
		case symlink:
			outcome = "installed, replacing a symlink"
		case foreign:
			outcome = "overwritten"
		}
		printItem(out, ansi.OK("✓"), s.Name, outcome)
	}
	return nil
}

// Uninstall removes the skills in source from target, keeping whatever Install would keep.
func Uninstall(source fs.FS, target string, force bool, out io.Writer) error {
	skills, err := Discover(source)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, log.FormatBanner("skill uninstall", statedir.Short(target)))
	for _, s := range skills {
		dest := filepath.Join(target, s.Name)
		want, err := hash(s.Files)
		if err != nil {
			return err
		}
		current, _, err := inspect(dest, want)
		if err != nil {
			return err
		}
		switch {
		case current == missing:
			printItem(out, ansi.Muted("·"), s.Name, "not installed")
			continue
		case current == foreign && !force:
			printKept(out, s.Name)
			continue
		}
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
		outcome := "removed"
		if current == symlink {
			outcome = "symlink removed"
		}
		printItem(out, ansi.OK("✓"), s.Name, outcome)
	}
	return nil
}

func printItem(out io.Writer, glyph, name, outcome string) {
	fmt.Fprintln(out, log.FormatListItem(glyph, ansi.Bold(name)+" "+outcome))
}

func printKept(out io.Writer, name string) {
	printItem(out, ansi.Warn("!"), name, "kept: changed by hand or not installed by vteam "+ansi.Muted("(use --force to discard it)"))
}

// inspect reports what is at dest and, for a directory, the hash of its files. A copy identical to the embedded skill
// counts as managed even without a marker.
func inspect(dest, want string) (state, string, error) {
	info, err := os.Lstat(dest)
	if os.IsNotExist(err) {
		return missing, "", nil
	}
	if err != nil {
		return missing, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if linksToCheckout(dest) {
			return symlink, "", nil
		}
		return foreign, "", nil
	}
	if !info.IsDir() {
		return foreign, "", nil
	}
	got, err := hash(os.DirFS(dest))
	if err != nil {
		return missing, "", err
	}
	if got == want || got == readMarker(dest) {
		return managed, got, nil
	}
	return foreign, got, nil
}

// linksToCheckout recognizes the links older versions of vteam created: absolute, to skills/<name> in a vteam checkout
// that may have been moved or deleted since.
func linksToCheckout(link string) bool {
	target, err := os.Readlink(link)
	if err != nil || !filepath.IsAbs(target) {
		return false
	}
	skillsDir := filepath.Dir(target)
	if filepath.Base(target) != filepath.Base(link) || filepath.Base(skillsDir) != "skills" {
		return false
	}
	if _, err := os.Stat(target); os.IsNotExist(err) {
		return true
	}
	_, err = os.Stat(filepath.Join(filepath.Dir(skillsDir), "cmd", "vteam"))
	return err == nil
}

func readMarker(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func hash(files fs.FS) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == MarkerFile || d.Name() == ".DS_Store" {
			return err
		}
		if !d.Type().IsRegular() {
			fmt.Fprintf(h, "%q %s\n", path, d.Type())
			return nil
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%q %d\n", path, len(data))
		h.Write(data)
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// replace writes the skill next to dest before swapping it in, so a failed write leaves the old copy in place.
func replace(s Skill, dest, sum string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".vteam-skill-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	staged := filepath.Join(tmp, s.Name)
	if err := write(s.Files, staged); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staged, MarkerFile), []byte(sum+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	return os.Rename(staged, dest)
}

func write(files fs.FS, dir string) error {
	return fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, filepath.FromSlash(path))
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o644)
	})
}
