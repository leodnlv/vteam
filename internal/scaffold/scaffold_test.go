package scaffold

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leodnlv/vteam/internal/config"
)

func initProject(t *testing.T) (string, string) {
	t.Helper()
	cwd := filepath.Join(t.TempDir(), "my-app")
	_ = os.Mkdir(cwd, 0o755)
	res, err := Init(cwd)
	if err != nil {
		t.Fatal(err)
	}
	return cwd, strings.Join(Render(res, "~/state/my-app"), "\n")
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInitScaffoldsTheVteamDirectory(t *testing.T) {
	cwd, out := initProject(t)
	for _, agent := range DefaultAgents {
		for _, file := range []string{"agent.json", "AGENT.md", "MEMORY.md"} {
			if _, err := os.Stat(filepath.Join(cwd, "vteam", "agents", agent, file)); err != nil {
				t.Errorf("%s/%s: %v", agent, file, err)
			}
		}
		if _, err := config.ResolveAgent(agent, cwd); err != nil {
			t.Errorf("default agent %s does not load: %v", agent, err)
		}
	}
	if read(t, filepath.Join(cwd, "vteam", "agent.schema.json")) != string(config.AgentSchemaJSON) {
		t.Error("schema differs")
	}
	if !strings.Contains(out, "aven project: my-app") {
		t.Errorf("output:\n%s", out)
	}
}

func TestInitWritesAValidConfigForTheDirectory(t *testing.T) {
	cwd, _ := initProject(t)
	cfg, err := config.Load(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tasks.Project != "my-app" || cfg.Tasks.Label != "vteam" || cfg.MergeEnsurer.Cron == "" {
		t.Errorf("config = %+v", cfg)
	}
	if !strings.HasSuffix(read(t, config.ConfigPath(cwd)), "}\n") {
		t.Error("config does not end with a newline")
	}
}

func TestInitScaffoldsTheSecurityAnalystAndRoutesItToTheCoder(t *testing.T) {
	cwd, _ := initProject(t)
	analyst, _ := config.ResolveAgent("security-analyst", cwd)
	if analyst.Output != "task" || analyst.Worktree || analyst.AutoPR {
		t.Errorf("security-analyst = %+v", analyst)
	}
	coder, _ := config.ResolveAgent("coder", cwd)
	foundBy := coder.TaskFilter["found-by"]
	for _, want := range []string{"improver", "security-analyst", "test-writer", ""} {
		found := false
		for _, v := range foundBy {
			found = found || v == want
		}
		if !found {
			t.Errorf("coder taskFilter %v misses %q", foundBy, want)
		}
	}
}

func TestInitLeavesGitignoreAlone(t *testing.T) {
	cwd, out := initProject(t)
	if _, err := os.Stat(filepath.Join(cwd, ".gitignore")); !os.IsNotExist(err) {
		t.Errorf(".gitignore created: %v", err)
	}
	if strings.Contains(out, ".gitignore") {
		t.Errorf("output:\n%s", out)
	}
}

func TestInitRefusesAnExistingVteamDirectory(t *testing.T) {
	cwd := t.TempDir()
	_ = os.Mkdir(filepath.Join(cwd, "vteam"), 0o755)
	if _, err := Init(cwd); !errors.Is(err, ErrExists) {
		t.Errorf("err = %v", err)
	}
}

func TestInitReportsWriteFailures(t *testing.T) {
	readOnly := t.TempDir()
	_ = os.Chmod(readOnly, 0o555)
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o755) })
	if _, err := Init(readOnly); err == nil {
		t.Error("read-only project accepted")
	}

	if _, err := Template("missing.md"); err == nil {
		t.Error("missing template found")
	}
}

func TestReviewerTemplateRunsNoPRControlledScripts(t *testing.T) {
	cwd, _ := initProject(t)
	agent, err := config.ResolveAgent("reviewer", cwd)
	if err != nil {
		t.Fatal(err)
	}
	runners := []string{"just", "make", "npm", "pnpm", "yarn", "go test"}
	for _, tool := range agent.AllowedTools {
		rest, ok := strings.CutPrefix(tool, "Bash(")
		if !ok {
			continue
		}
		for _, runner := range runners {
			if strings.HasPrefix(rest, runner+" ") {
				t.Errorf("reviewer template allows %q, which runs PR-controlled code", tool)
			}
		}
	}
}
