package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/prompt"
)

// recordMemory appends the run's durable facts to facts.md and its memoryUpdate, headed by what the orchestrator
// knows about the run, to the rolling log. Once the log passes its budget, the curation agent compacts it. The
// curation agent never sees or rewrites the facts.
func (r *runner) recordMemory() {
	mem := r.agent.Memory
	if mem == nil || (r.memUpdate == "" && len(r.memFacts) == 0) {
		return
	}
	r.Log.Section(sectionTitle("Memory", mem.Model))
	if len(r.memFacts) > 0 {
		r.appendFacts()
	}
	if r.memUpdate != "" {
		r.appendLog(mem)
	}
}

func (r *runner) appendFacts() {
	added, err := memory.AppendFacts(r.State, r.agent.Name, r.memFacts)
	switch {
	case err != nil:
		r.Log.Warn("failed to record memory facts: " + err.Error())
	case added == 0:
		r.Log.Step("no new memory facts")
	default:
		r.Log.OK(fmt.Sprintf("%d memory fact(s) recorded", added))
	}
}

func (r *runner) appendLog(mem *config.Subagent) {
	previous := memory.ReadLog(r.State, r.agent.Name)
	log, err := memory.AppendLog(r.State, r.agent.Name, r.logEntry())
	if err != nil {
		r.Log.Warn("failed to update the memory log: " + err.Error())
		return
	}
	if r.submitted != nil {
		// Saved before the slow compaction: a finalize killed in it must not append the entry again.
		r.submitted.MemoryDone = true
		r.saveProgress()
	}
	lines, budget := memory.Lines(log), mem.LogBudget()
	r.Log.OK(fmt.Sprintf("memory log updated (%d/%d lines)", lines, budget))
	if lines <= budget {
		return
	}
	compacted, err := r.compactLog(mem, log)
	if err == nil {
		err = memory.CheckCompacted(previous, compacted)
	}
	if err == nil {
		err = memory.ReplaceLog(r.State, r.agent.Name, compacted)
	}
	if err != nil {
		r.Log.Warn("memory compaction failed, the log is kept as is: " + err.Error())
		return
	}
	if n := memory.Lines(compacted); n > budget {
		r.Log.Warn(fmt.Sprintf("memory log compacted to %d lines, still over its budget of %d", n, budget))
		return
	}
	r.Log.OK(fmt.Sprintf("memory log compacted to %d lines", memory.Lines(compacted)))
}

func (r *runner) compactLog(mem *config.Subagent, log string) (string, error) {
	parts, err := prompt.MemoryCuration(mem, log)
	if err != nil {
		return "", err
	}
	res, err := r.Claude.Run(r.stopCtx, claude.Options{SystemPrompt: parts.SystemPrompt, UserPrompt: parts.UserPrompt, Dir: r.Cwd,
		Model: mem.Model, AllowedTools: mem.AllowedTools, DisallowedTools: mem.DisallowedTools, JSONSchema: parts.OutputSchema})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("the curation agent exited with code %d", res.ExitCode)
	}
	answer := res.StructuredOutput
	if answer == "" {
		answer = strings.TrimSpace(res.ResultText)
	}
	var out struct {
		Log string `json:"log"`
	}
	if err := json.Unmarshal([]byte(answer), &out); err != nil {
		return "", errors.New("the curation agent did not return a log")
	}
	return out.Log, nil
}

// logEntry is the run's memoryUpdate under a heading with the date, status, task, and pull request, which the
// orchestrator knows for certain and the agent might leave out.
func (r *runner) logEntry() string {
	o := r.outcome
	head := []string{entryTime(o.CompletedAt), entryStatus(*o)}
	if r.task != nil {
		head = append(head, fmt.Sprintf("task %q", r.task.Title))
	}
	if r.codeReview != nil {
		pr := r.codeReview.PR
		head = append(head, fmt.Sprintf("reviewed #%d %q by @%s", pr.Number, pr.Title, pr.Author))
	} else if o.ReviewedPR != nil {
		head = append(head, fmt.Sprintf("PR #%d %q", o.ReviewedPR.Number, o.ReviewedPR.Title))
	}
	if o.PRURL != "" {
		head = append(head, "PR "+o.PRURL)
	}
	if n := len(o.TasksCreated); n > 0 {
		head = append(head, fmt.Sprintf("%d task(s) created", n))
	}
	entry := "### " + strings.Join(head, " · ") + "\n"
	if focus := firstLine(o.Focus, 100); focus != "" {
		entry += "Focus: " + focus + "\n"
	}
	return entry + strings.TrimSpace(r.memUpdate)
}

func entryTime(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.Local().Format("2006-01-02 15:04")
}

func entryStatus(o model.RunOutcome) string {
	if o.Status == "completed" && o.AgentStatus != "" {
		return string(o.AgentStatus)
	}
	return o.Status
}

func firstLine(s string, limit int) string {
	line, _, cut := strings.Cut(strings.TrimSpace(s), "\n")
	if runes := []rune(line); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	if cut {
		return line + " …"
	}
	return line
}
