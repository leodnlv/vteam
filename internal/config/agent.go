package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// TaskFilter maps aven metadata keys to accepted values. Keys AND, values OR.
// The empty string stands for JSON null: the key is missing or empty on the task.
type TaskFilter map[string][]string

type Subagent struct {
	MDPath          string
	Model           string   `json:"model"`
	AllowedTools    []string `json:"allowedTools"`
	DisallowedTools []string `json:"disallowedTools"`
	// MaxLines is the memory log's budget of non-blank lines; only the memory section accepts it.
	MaxLines int `json:"maxLines"`
}

// DefaultMemoryMaxLines is the memory log's budget when agent.json's memory section sets no maxLines.
const DefaultMemoryMaxLines = 40

// LogBudget is the number of non-blank lines the memory log may reach before the curation agent compacts it.
func (s *Subagent) LogBudget() int {
	if s.MaxLines > 0 {
		return s.MaxLines
	}
	return DefaultMemoryMaxLines
}

// ReviewFilter picks the pull requests an input: review agent reviews, or the ones without a task an input: task agent
// follows up on. Empty Authors means every author.
type ReviewFilter struct {
	Authors    []string `json:"authors"`
	Drafts     bool     `json:"drafts"`
	SkipLabels []string `json:"skipLabels"`
}

type Agent struct {
	Name           string
	AgentMDPath    string
	Model          string        `json:"model"`
	Cron           string        `json:"cron"`
	Worktree       bool          `json:"worktree"`
	ReadOnly       bool          `json:"readOnly"`
	Output         string        `json:"output"`
	Input          string        `json:"input"`
	TaskFilter     TaskFilter    `json:"-"`
	ReviewFilter   *ReviewFilter `json:"reviewFilter"`
	AutoPR         bool          `json:"autoPR"`
	PRCreateLabels []string      `json:"prCreateLabels"`
	ResolveThreads bool          `json:"resolveThreads"`
	// Approve lets an input: review agent approve the pull requests it finds ready to merge.
	Approve         bool      `json:"approve"`
	AllowedTools    []string  `json:"allowedTools"`
	DisallowedTools []string  `json:"disallowedTools"`
	Memory          *Subagent `json:"memory"`
	OnFinish        *Subagent `json:"onFinish"`
	// Identity names an entry of vteam.config.json's identities; empty means the user's own gh/glab login and git credentials.
	Identity string `json:"identity"`
}

// FollowsUpOnPRs reports whether the agent works on open pull requests that ask for changes before it picks a task. Those
// with a task are routed by TaskFilter like the task itself, the others need a ReviewFilter that accepts them.
func (a *Agent) FollowsUpOnPRs() bool {
	return a.Input == InputTask && a.Worktree && !a.ReadOnly
}

const (
	OutputTask = "task"
	InputTask  = "task"
	// InputReview reviews other people's open pull requests and posts the review; it never pushes.
	InputReview = "review"
)

var subagentRules = []rule{
	{key: "model", check: func(c *checker, p []string, v any) { c.str(p, v, 0) }},
	{key: "allowedTools", check: func(c *checker, p []string, v any) { c.strings(p, v) }},
	{key: "disallowedTools", check: func(c *checker, p []string, v any) { c.strings(p, v) }},
}

var memoryRules = append(append([]rule(nil), subagentRules...),
	rule{key: "maxLines", check: func(c *checker, p []string, v any) { c.positiveInt(p, v) }})

var reviewFilterRules = []rule{
	{key: "authors", check: func(c *checker, p []string, v any) { c.nonEmptyStrings(p, v) }},
	{key: "drafts", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "skipLabels", check: func(c *checker, p []string, v any) { c.nonEmptyStrings(p, v) }},
}

var agentRules = []rule{
	{key: "$schema", check: func(c *checker, p []string, v any) { c.str(p, v, 0) }},
	{key: "model", check: func(c *checker, p []string, v any) { c.str(p, v, 0) }},
	{key: "cron", check: func(c *checker, p []string, v any) { c.cronExpr(p, v) }},
	{key: "worktree", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "readOnly", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "output", check: func(c *checker, p []string, v any) { c.enum(p, v, OutputTask) }},
	{key: "input", check: checkInput},
	{key: "taskFilter", check: checkTaskFilter},
	{key: "reviewFilter", check: func(c *checker, p []string, v any) { c.object(p, v, true, reviewFilterRules) }},
	{key: "autoPR", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "prCreateLabels", check: func(c *checker, p []string, v any) { c.strings(p, v) }},
	{key: "resolveThreads", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "approve", check: func(c *checker, p []string, v any) { c.boolean(p, v) }},
	{key: "allowedTools", check: func(c *checker, p []string, v any) { c.strings(p, v) }},
	{key: "disallowedTools", check: func(c *checker, p []string, v any) { c.strings(p, v) }},
	{key: "memory", check: func(c *checker, p []string, v any) { c.object(p, v, true, memoryRules) }},
	{key: "onFinish", check: func(c *checker, p []string, v any) { c.object(p, v, true, subagentRules) }},
	{key: "identity", check: func(c *checker, p []string, v any) { c.str(p, v, 1) }},
}

// removedAgentRules reject fields vteam no longer has with what to use instead.
var removedAgentRules = []rule{
	{key: "prTriggerLabel", check: func(c *checker, p []string, _ any) {
		c.add(p, "no longer supported. Use mergeEnsurer.label in vteam.config.json instead: adding that label to a pull request sends your input: \"task\" agent to work on it. A pull request without a task also needs a reviewFilter on that agent")
	}},
}

func checkInput(c *checker, path []string, v any) {
	if v == "pr" {
		c.add(path, "\"pr\" is no longer supported. To send a pull request back for changes, add the label set as mergeEnsurer.label in vteam.config.json to it: your input: \"task\" agent then works on it. A pull request without a task also needs a reviewFilter on that agent")
		return
	}
	c.enum(path, v, InputTask, InputReview)
}

func filterValueOK(v any) bool {
	s, isStr := v.(string)
	return v == nil || (isStr && s != "")
}

func checkTaskFilter(c *checker, path []string, v any) {
	if !c.expect(path, v, "object") {
		return
	}
	obj := v.(map[string]any)
	for _, key := range sortedKeys(obj) {
		if key == "" {
			c.add(path, "Invalid key in record")
			continue
		}
		value := obj[key]
		switch value := value.(type) {
		case []any:
			if len(value) == 0 {
				c.add(at(path, key), "Too small: expected array to have >=1 items")
			} else if !slices.ContainsFunc(value, func(item any) bool { return !filterValueOK(item) }) {
				continue
			} else {
				c.add(at(path, key), "Invalid input")
			}
		case string:
			if value == "" {
				c.add(at(path, key), "Too small: expected string to have >=1 characters")
			}
		case nil:
		default:
			c.add(at(path, key), "Invalid input")
		}
	}
}

func toTaskFilter(v any) TaskFilter {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	filter := TaskFilter{}
	for key, value := range obj {
		items, isList := value.([]any)
		if !isList {
			items = []any{value}
		}
		for _, item := range items {
			s, _ := item.(string)
			filter[key] = append(filter[key], s)
		}
	}
	return filter
}

func (a *Agent) refinements() []string {
	var errs []string
	if a.Input == InputReview && (!a.Worktree || !a.ReadOnly) {
		errs = append(errs, `input: "review" requires worktree: true and readOnly: true`)
	}
	if a.ReviewFilter != nil && a.Input != InputReview && !a.FollowsUpOnPRs() {
		errs = append(errs, `reviewFilter requires input: "review", or input: "task" with worktree: true and without readOnly`)
	}
	if a.Approve && a.Input != InputReview {
		errs = append(errs, `approve requires input: "review"`)
	}
	if a.ReadOnly && !a.Worktree {
		errs = append(errs, "readOnly: true requires worktree: true")
	}
	if a.ReadOnly && a.AutoPR {
		errs = append(errs, "readOnly: true is incompatible with autoPR: true")
	}
	if a.Output == OutputTask && a.AutoPR {
		errs = append(errs, `output: "task" is incompatible with autoPR: true`)
	}
	if a.Output == OutputTask && a.ReadOnly {
		errs = append(errs, `output: "task" is incompatible with readOnly: true`)
	}
	if a.TaskFilter != nil && a.Input != InputTask {
		errs = append(errs, `taskFilter requires input: "task"`)
	}
	if a.ResolveThreads && (a.Input != InputTask || !a.Worktree) {
		errs = append(errs, `resolveThreads requires input: "task" and worktree: true`)
	}
	return errs
}

// ParseAgentConfig validates the decoded agent.json document. Refinements run only once the shape is valid.
func ParseAgentConfig(doc any) (*Agent, []Issue) {
	c := &checker{}
	if !c.object(nil, doc, true, slices.Concat(agentRules, removedAgentRules)) || len(c.issues) > 0 {
		return nil, c.issues
	}
	agent := &Agent{}
	if err := decodeChecked(doc, agent); err != nil {
		return nil, []Issue{{Message: err.Error()}}
	}
	agent.TaskFilter = toTaskFilter(doc.(map[string]any)["taskFilter"])
	for _, msg := range agent.refinements() {
		c.issues = append(c.issues, Issue{Message: msg})
	}
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	return agent, nil
}

func formatIssues(issues []Issue) string {
	lines := make([]string, len(issues))
	for i, issue := range issues {
		path := strings.Join(issue.Path, ".")
		if path == "" {
			path = "(root)"
		}
		lines[i] = "  - " + path + ": " + issue.Message
	}
	return strings.Join(lines, "\n")
}

func assertNoFrontmatter(path, label string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimPrefix(string(raw), "\uFEFF"), "---") {
		return fmt.Errorf("%s starts with YAML frontmatter, which is no longer supported. Move its fields to agent.json and leave only the prompt in the markdown file", label)
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func AgentsDir(cwd string) string {
	return filepath.Join(cwd, "vteam", "agents")
}

var agentNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func ValidAgentName(name string) error {
	if !agentNamePattern.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid agent name %q: use lowercase letters, digits, '.', '_' or '-' (max 64 characters, starting with a letter or digit)", name)
	}
	return nil
}

func ResolveAgent(name, cwd string) (*Agent, error) {
	if err := ValidAgentName(name); err != nil {
		return nil, err
	}
	dir := filepath.Join(AgentsDir(cwd), name)
	agentMD := filepath.Join(dir, "AGENT.md")
	if !fileExists(agentMD) {
		return nil, fmt.Errorf("agent %q not found at %s", name, agentMD)
	}
	if err := assertNoFrontmatter(agentMD, name+"/AGENT.md"); err != nil {
		return nil, err
	}

	var doc any = map[string]any{}
	if data, err := os.ReadFile(filepath.Join(dir, "agent.json")); err == nil {
		if doc, err = decodeDocument(data); err != nil {
			return nil, fmt.Errorf("invalid JSON in %s/agent.json: %w", name, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	agent, issues := ParseAgentConfig(doc)
	if len(issues) > 0 {
		return nil, fmt.Errorf("invalid config in %s/agent.json:\n%s", name, formatIssues(issues))
	}
	agent.Name = name
	agent.AgentMDPath = agentMD

	var err error
	if agent.OnFinish, err = attachSubagent(dir, name, "ON_FINISH.md", "onFinish", agent.OnFinish); err != nil {
		return nil, err
	}
	if agent.Memory, err = attachSubagent(dir, name, "MEMORY.md", "memory", agent.Memory); err != nil {
		return nil, err
	}
	return agent, nil
}

func attachSubagent(dir, name, file, section string, cfg *Subagent) (*Subagent, error) {
	path := filepath.Join(dir, file)
	if !fileExists(path) {
		if cfg != nil {
			return nil, fmt.Errorf("%s/agent.json has a %q section but %s/%s does not exist", name, section, name, file)
		}
		return nil, nil
	}
	if err := assertNoFrontmatter(path, name+"/"+file); err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = &Subagent{}
	}
	cfg.MDPath = path
	return cfg, nil
}

// ListAgentNames returns the agent directories under vteam/agents that contain an AGENT.md, sorted.
func ListAgentNames(cwd string) []string {
	entries, err := os.ReadDir(AgentsDir(cwd))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && fileExists(filepath.Join(AgentsDir(cwd), e.Name(), "AGENT.md")) {
			names = append(names, e.Name())
		}
	}
	return names
}
