package run

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/identity"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/notify"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/workmux"
)

// Worktrees is the git work the orchestrator does; *git.Git implements it.
type Worktrees interface {
	CreateWorktree(ctx context.Context, repoRoot, taskSlug, baseBranch, worktreeDir string) (git.Session, error)
	CheckoutWorktree(ctx context.Context, repoRoot, remoteBranch, worktreeDir string) (git.Session, error)
	RemoveWorktree(ctx context.Context, repoRoot, path string)
	MergeBaseBranch(ctx context.Context, worktree, baseBranch string) ([]string, error)
	Push(ctx context.Context, worktree, branch, expectedRemoteSHA string) error
	RemoteBranchSHA(ctx context.Context, worktree, branch string) (string, error)
	CommitSHA(ctx context.Context, dir string) (string, error)
	HasUncommittedChanges(ctx context.Context, dir string) bool
	CommitAll(ctx context.Context, dir, subject, body string) error
	CreateBranch(ctx context.Context, repoRoot, branch, remoteBranch string) (string, error)
	DeleteBranch(ctx context.Context, repoRoot, branch string) error
	DeleteBranchAt(ctx context.Context, repoRoot, branch string, commits ...string) (bool, error)
}

type Deps struct {
	Cwd string
	// State is the project state directory (statedir.Project.Dir): run states, locks, sessions, memory, worktrees.
	State    string
	Config   *config.Config
	Log      *log.Logger
	Tasks    tasks.Manager
	Claude   claude.Runner
	Git      Worktrees
	Platform platform.Lazy
	Workmux  workmux.Client
	// Notifier is optional; nil means no notifications.
	Notifier notify.Notifier
	// Identity is who the agent acts as in git and on the platform; nil means the user.
	Identity Identity
	// Bin is the vteam executable an interactive session runs to submit.
	Bin string
	// InTmux means vteam runs inside tmux, so an interactive window opens in the user's session and gets focus.
	InTmux bool
	Now    func() time.Time
	PID    int
	Host   string
	// LockTimeout bounds the wait for the agent lock and the task claim lock.
	LockTimeout time.Duration
}

// Identity is an account other than the user's that the agent's git and platform commands run as.
type Identity interface {
	// Login names the account. It is called before any work, so it also reports a broken setup early.
	Login(ctx context.Context) (string, error)
}

// NewDeps wires the real dependencies. An agent with an identity gets git and the platform client running as it.
func NewDeps(cwd, state string, cfg *config.Config, logger *log.Logger, agent *config.Agent) (Deps, error) {
	var notifier notify.Notifier
	if cfg.NotificationsEnabled() {
		notifier = notify.New(execx.OS{})
	}
	var runner execx.Runner = execx.OS{}
	var id Identity
	if agent.Identity != "" {
		account, err := newAccount(cfg, agent, cwd)
		if err != nil {
			return Deps{}, err
		}
		runner, id = identity.Runner{Inner: runner, Account: account}, account
	}
	gitClient := git.New(logger)
	gitClient.Exec = runner
	return Deps{
		Cwd:         cwd,
		State:       state,
		Config:      cfg,
		Log:         logger,
		Tasks:       tasks.NewAven(cfg.Tasks),
		Claude:      claude.New(logger),
		Git:         gitClient,
		Platform:    platform.NewWith(cfg.Platform, runner, cwd),
		Workmux:     workmux.New(),
		Notifier:    notifier,
		Identity:    id,
		Bin:         executable(),
		InTmux:      os.Getenv("TMUX") != "",
		Now:         time.Now,
		PID:         os.Getpid(),
		Host:        tasks.Hostname(),
		LockTimeout: 30 * time.Second,
	}, nil
}

func newAccount(cfg *config.Config, agent *config.Agent, cwd string) (identity.Account, error) {
	id, ok := cfg.Identities[agent.Identity]
	if !ok {
		return nil, fmt.Errorf("agent %s: identity %q is not in vteam.config.json's identities", agent.Name, agent.Identity)
	}
	var account identity.Account
	var err error
	switch {
	case id.GitHub != nil && cfg.Platform == model.GitLab:
		return nil, fmt.Errorf("agent %s: identity %q is a GitHub App, but the platform is gitlab", agent.Name, agent.Identity)
	case id.GitLab != nil && cfg.Platform == model.GitHub:
		return nil, fmt.Errorf("agent %s: identity %q is a GitLab token, but the platform is github", agent.Name, agent.Identity)
	case id.GitHub != nil:
		account, err = identity.NewGitHubApp(*id.GitHub, cwd, execx.OS{})
	default:
		account, err = identity.NewGitLabToken(*id.GitLab, cwd, execx.OS{})
	}
	if err != nil {
		return nil, fmt.Errorf("agent %s: identity %q: %w", agent.Name, agent.Identity, err)
	}
	return account, nil
}

// executable is the running vteam binary, or "vteam" from PATH when it is a `go run` build that will be gone.
func executable() string {
	path, err := execx.Self()
	if err != nil || strings.HasPrefix(path, os.TempDir()) || strings.Contains(path, "go-build") {
		return "vteam"
	}
	return path
}
