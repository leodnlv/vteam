package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/leodnlv/vteam/internal/atomicfile"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/cron"
	"github.com/leodnlv/vteam/internal/ensuremerge"
	"github.com/leodnlv/vteam/internal/statedir"
)

// The enabled crons of a project are local state in <project state>/schedules.json; one scheduler per user runs
// the enabled crons of every registered project. The cron in agent.json and mergeEnsurer.cron in
// vteam.config.json are only the default patterns offered when enabling.

// Dir holds the scheduler's own files under the state root: its pid file and the log of a detached scheduler.
func Dir(root string) string { return filepath.Join(root, "scheduler") }

// StatePath takes the project state directory (statedir.Project.Dir).
func StatePath(state string) string { return filepath.Join(state, "schedules.json") }

// LogPath is where a scheduler started in the background (StartDetached) writes its output.
func LogPath(root string) string { return filepath.Join(Dir(root), "scheduler.log") }

type stateFile struct {
	Jobs map[string]stateJob `json:"jobs"`
}

type stateJob struct {
	Cron string `json:"cron"`
}

// Enabled returns the cron pattern of every enabled job of the project by name. A missing state file means none.
func Enabled(state string) (map[string]string, error) {
	data, err := os.ReadFile(StatePath(state))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s stateFile
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", StatePath(state), err)
	}
	out := make(map[string]string, len(s.Jobs))
	for name, j := range s.Jobs {
		out[name] = j.Cron
	}
	return out, nil
}

// Enable turns on the cron of an agent or the merge ensurer of p, replacing its pattern if already on.
func Enable(p statedir.Project, name, expr string) error {
	schedule, err := cron.Parse(expr)
	if err != nil {
		return fmt.Errorf("invalid cron expression: %w", err)
	}
	if schedule.Next(time.Now()).IsZero() {
		return fmt.Errorf("invalid cron expression: %q never fires", expr)
	}
	if err := checkJobName(p.Repo, name); err != nil {
		return err
	}
	jobs, err := Enabled(p.Dir())
	if err != nil {
		return err
	}
	jobs[name] = expr
	return writeState(p.Dir(), jobs)
}

func Disable(p statedir.Project, name string) error {
	jobs, err := Enabled(p.Dir())
	if err != nil {
		return err
	}
	if _, ok := jobs[name]; !ok {
		return fmt.Errorf("%s has no cron enabled", name)
	}
	delete(jobs, name)
	return writeState(p.Dir(), jobs)
}

// Merge enables the jobs in jobs that are not enabled in the project with state directory state yet, and
// returns how many it added.
func Merge(state string, jobs map[string]string) (int, error) {
	enabled, err := Enabled(state)
	if err != nil {
		return 0, err
	}
	added := 0
	for name, expr := range jobs {
		if _, ok := enabled[name]; !ok {
			enabled[name] = expr
			added++
		}
	}
	if added == 0 {
		return 0, nil
	}
	return added, writeState(state, enabled)
}

func checkJobName(cwd, name string) error {
	if name == ensuremerge.Name {
		return nil
	}
	if _, err := config.ResolveAgent(name, cwd); err != nil {
		return err
	}
	return nil
}

func writeState(state string, jobs map[string]string) error {
	if err := os.MkdirAll(state, 0o755); err != nil {
		return err
	}
	s := stateFile{Jobs: make(map[string]stateJob, len(jobs))}
	for name, expr := range jobs {
		s.Jobs[name] = stateJob{Cron: expr}
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(StatePath(state), append(data, '\n'), 0o644)
}

// DefaultCron is the pattern from agent.json, or mergeEnsurer.cron for the merge ensurer; "" when there is none.
func DefaultCron(cwd, name string) string {
	if name == ensuremerge.Name {
		if cfg, err := config.Load(cwd); err == nil {
			return cfg.MergeEnsurer.Cron
		}
		return ""
	}
	if agent, err := config.ResolveAgent(name, cwd); err == nil {
		return agent.Cron
	}
	return ""
}

// SaveDefaultCron writes expr as the default pattern: agent.json for an agent, vteam.config.json for the merge ensurer.
func SaveDefaultCron(cwd, name, expr string) error {
	if name == ensuremerge.Name {
		return config.SetMergeEnsurerCron(cwd, expr)
	}
	return config.SetAgentCron(cwd, name, expr)
}

// DefaultCronFile names the file SaveDefaultCron writes for name.
func DefaultCronFile(name string) string {
	if name == ensuremerge.Name {
		return "vteam.config.json"
	}
	return "agent.json"
}

// JobCommand is the vteam subcommand that runs a job once.
func JobCommand(name string) []string {
	if name == ensuremerge.Name {
		return []string{"ensure-merge"}
	}
	return []string{"run", name}
}
