// Package memory stores an agent's memory under <project state>/memory/<agent>/: durable facts that only the orchestrator
// appends to (facts.md) and a rolling log (store.md) that the orchestrator appends one entry to per run and the curation
// agent compacts once it passes its line budget. The log before the last compaction is kept in store.md.prev.
package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FactsWarnLines is the facts.md size above which vteam status asks a human to prune it.
const FactsWarnLines = 50

func Dir(state, agent string) string {
	return filepath.Join(state, "memory", agent)
}

func LogPath(state, agent string) string {
	return filepath.Join(Dir(state, agent), "store.md")
}

// PrevLogPath is the log as it was before the last compaction, kept so a bad compaction can be undone by hand.
func PrevLogPath(state, agent string) string {
	return filepath.Join(Dir(state, agent), "store.md.prev")
}

func FactsPath(state, agent string) string {
	return filepath.Join(Dir(state, agent), "facts.md")
}

func read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func ReadLog(state, agent string) string { return read(LogPath(state, agent)) }

func ReadFacts(state, agent string) string { return read(FactsPath(state, agent)) }

// AppendLog adds entry to the end of the log and returns the whole log.
func AppendLog(state, agent, entry string) (string, error) {
	content := strings.TrimSpace(entry)
	if current := ReadLog(state, agent); current != "" {
		content = current + "\n\n" + content
	}
	return content, write(LogPath(state, agent), content+"\n")
}

// ReplaceLog writes a compacted log, first saving the current one to store.md.prev.
func ReplaceLog(state, agent, content string) error {
	if current := ReadLog(state, agent); current != "" {
		if err := write(PrevLogPath(state, agent), current+"\n"); err != nil {
			return err
		}
	}
	return write(LogPath(state, agent), strings.TrimSpace(content)+"\n")
}

// CheckCompacted rejects a compaction that cannot be a rewrite of the log: an empty one, or one with under a quarter of
// the non-blank lines of the log as it was before this run's entry, which means the curation agent dropped the log
// (returning only the new entry, say). It counts lines, not bytes, like the budget the compaction aims for: a faithful
// summary shortens long lines far more than it removes them.
func CheckCompacted(previous, compacted string) error {
	if strings.TrimSpace(compacted) == "" {
		return errors.New("the compacted log is empty")
	}
	if got, was := Lines(compacted), Lines(previous); got*4 < was {
		return fmt.Errorf("the compacted log has %d lines, under a quarter of the previous %d", got, was)
	}
	return nil
}

// write replaces path through a temporary file, so a crash never leaves it half-written.
func write(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(content)
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Lines is the number of non-blank lines in s.
func Lines(s string) int {
	n := 0
	for line := range strings.Lines(s) {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// CountFacts is the number of non-blank lines in facts.md.
func CountFacts(state, agent string) int {
	return Lines(ReadFacts(state, agent))
}

func normalizeFact(fact string) string {
	fact = strings.Join(strings.Fields(fact), " ")
	return strings.TrimSpace(strings.TrimPrefix(fact, "- "))
}

// AppendFacts adds each fact to facts.md as a "- " line, skipping blank ones and ones already in the file, and
// returns how many it added. Facts are never removed by vteam; humans prune the file.
func AppendFacts(state, agent string, facts []string) (int, error) {
	current := ReadFacts(state, agent)
	known := map[string]bool{}
	for line := range strings.Lines(current) {
		known[normalizeFact(line)] = true
	}
	var added []string
	for _, f := range facts {
		f = normalizeFact(f)
		if f == "" || known[f] {
			continue
		}
		known[f] = true
		added = append(added, "- "+f)
	}
	if len(added) == 0 {
		return 0, nil
	}
	content := strings.Join(added, "\n") + "\n"
	if current != "" {
		content = current + "\n" + content
	}
	return len(added), write(FactsPath(state, agent), content)
}
