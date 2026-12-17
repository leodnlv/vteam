package memory

import (
	"os"
	"strings"
	"testing"
)

func TestAppendFacts(t *testing.T) {
	cwd := t.TempDir()
	added, err := AppendFacts(cwd, "coder", []string{"  uses   just  ", "", "- uses just", "multi\nline"})
	if err != nil || added != 2 {
		t.Fatalf("added %d, err %v", added, err)
	}
	if got := ReadFacts(cwd, "coder"); got != "- uses just\n- multi line" {
		t.Errorf("facts = %q", got)
	}

	if err := os.WriteFile(FactsPath(cwd, "coder"), []byte("# edited by hand\n- uses just\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err = AppendFacts(cwd, "coder", []string{"uses just", "new"})
	if err != nil || added != 1 {
		t.Fatalf("added %d, err %v", added, err)
	}
	data, _ := os.ReadFile(FactsPath(cwd, "coder"))
	if string(data) != "# edited by hand\n- uses just\n- new\n" {
		t.Errorf("facts = %q", data)
	}
	if n := CountFacts(cwd, "coder"); n != 3 {
		t.Errorf("count = %d", n)
	}
}

func TestAppendNothingLeavesNoFile(t *testing.T) {
	cwd := t.TempDir()
	if added, err := AppendFacts(cwd, "coder", []string{" "}); err != nil || added != 0 {
		t.Fatalf("added %d, err %v", added, err)
	}
	if _, err := os.Stat(FactsPath(cwd, "coder")); !os.IsNotExist(err) {
		t.Errorf("facts.md created: %v", err)
	}
}

func TestLog(t *testing.T) {
	cwd := t.TempDir()
	if ReadLog(cwd, "coder") != "" || CountFacts(cwd, "coder") != 0 {
		t.Error("missing files must read as empty")
	}
	if err := ReplaceLog(cwd, "coder", "\n  entry\n\n"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(LogPath(cwd, "coder"))
	if string(data) != "entry\n" {
		t.Errorf("log = %q", data)
	}
}

func TestAppendLog(t *testing.T) {
	state := t.TempDir()
	got, err := AppendLog(state, "coder", "### first\n- a\n")
	if err != nil || got != "### first\n- a" {
		t.Fatalf("log = %q, err %v", got, err)
	}
	got, err = AppendLog(state, "coder", "### second\n- b")
	if err != nil || got != "### first\n- a\n\n### second\n- b" {
		t.Fatalf("log = %q, err %v", got, err)
	}
	if data, _ := os.ReadFile(LogPath(state, "coder")); string(data) != got+"\n" {
		t.Errorf("store.md = %q", data)
	}
	if Lines(got) != 4 {
		t.Errorf("lines = %d", Lines(got))
	}
}

func TestReplaceLogKeepsThePreviousLog(t *testing.T) {
	state := t.TempDir()
	if err := ReplaceLog(state, "coder", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(PrevLogPath(state, "coder")); !os.IsNotExist(err) {
		t.Errorf("store.md.prev written for an empty log: %v", err)
	}
	if err := ReplaceLog(state, "coder", "  second  "); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(PrevLogPath(state, "coder")); string(data) != "first\n" {
		t.Errorf("store.md.prev = %q", data)
	}
	if ReadLog(state, "coder") != "second" {
		t.Errorf("log = %q", ReadLog(state, "coder"))
	}
	entries, _ := os.ReadDir(Dir(state, "coder"))
	if len(entries) != 2 {
		t.Errorf("leftover temp files: %v", entries)
	}
}

func TestCheckCompacted(t *testing.T) {
	previous := strings.Repeat("- "+strings.Repeat("a long entry ", 20)+"\n", 20)
	for name, c := range map[string]struct {
		compacted string
		ok        bool
	}{
		"a real compaction":         {strings.Repeat("- entry\n", 8), true},
		"empty":                     {"  \n", false},
		"only the newest entry":     {"- entry", false},
		"anything for an empty log": {"- entry", true},
		"long lines summarized":     {strings.Repeat("- e\n", 5), true},
		"blank lines do not count":  {strings.Repeat("- entry\n\n\n", 4), false},
	} {
		t.Run(name, func(t *testing.T) {
			prev := previous
			if name == "anything for an empty log" {
				prev = ""
			}
			if err := CheckCompacted(prev, c.compacted); (err == nil) != c.ok {
				t.Errorf("err = %v, want ok %v", err, c.ok)
			}
		})
	}
}
