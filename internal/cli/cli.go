// Package cli wires vteam's commands to cobra.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/clean"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/ensuremerge"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/reconcile"
	"github.com/leodnlv/vteam/internal/retention"
	"github.com/leodnlv/vteam/internal/run"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/scaffold"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/skill"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tui"
	"github.com/leodnlv/vteam/internal/workmux"
	"github.com/leodnlv/vteam/skills"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Main runs the CLI with os.Args and returns the process exit code.
func Main() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	root := NewRoot()
	root.SetArgs(os.Args[1:])
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	if errors.Is(err, log.ErrStopped) {
		return log.ExitStopped
	}
	if !errors.Is(err, log.ErrReported) {
		fmt.Fprintln(os.Stderr, ansi.Fail("error: "+err.Error()))
	}
	return 1
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "vteam",
		Short:         "Virtual development team framework powered by Claude Code",
		Version:       version(),
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE:          runTUI,
	}
	root.AddCommand(initCmd(), runCmd(), submitCmd(), sessionCmd(), statusCmd(), cleanCmd(), ensureMergeCmd(), cronCmd(), projectsCmd(), skillCmd())
	return root
}

func cwd() (string, error) {
	return os.Getwd()
}

func requireVteamDir(dir string, errOut io.Writer) error {
	if _, err := os.Stat(filepath.Join(dir, "vteam")); err != nil {
		fmt.Fprintln(errOut, ansi.Fail("No vteam/ directory found. Run 'vteam init' first."))
		return log.ErrReported
	}
	return nil
}

// openProject resolves the project in dir under the state root, registers it, and prints what changed to
// errOut.
func openProject(dir string, errOut io.Writer) (statedir.Project, error) {
	p, notices, err := statedir.Open(dir)
	if err != nil {
		return p, err
	}
	for _, n := range notices {
		fmt.Fprintln(errOut, log.FormatListItem(ansi.Warn("!"), ansi.Warn(n)))
	}
	return p, nil
}

func initCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Scaffold vteam/ directory with default agents and config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := cwd()
			if err != nil {
				return err
			}
			res, err := scaffold.Init(dir)
			if err != nil {
				return err
			}
			p, err := openProject(dir, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			lines := scaffold.Render(res, statedir.Short(p.Dir()))
			fmt.Fprintln(cmd.OutOrStdout(), strings.Join(append(lines, ""), "\n"))
			return nil
		},
	}
}

func runCmd() *cobra.Command {
	var focus, task string
	var interactive bool
	cmd := &cobra.Command{
		Use:    "run [agent]",
		Short:  "Run a specific agent (omit the agent to list available agents)",
		Hidden: true,
		Args:   cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := cwd()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				listAgents(dir, cmd.OutOrStdout())
				return nil
			}
			return runAgent(cmd.Context(), dir, args[0], run.Options{Focus: focus, Task: task, Interactive: interactive})
		},
	}
	cmd.Flags().StringVar(&focus, "focus", "", "priority context injected into the agent prompt")
	cmd.Flags().StringVar(&task, "task", "", "aven ref of the task to work on instead of the next one by priority (input: task agents)")
	cmd.Flags().BoolVar(&interactive, "interactive", false, "open the prompt in an interactive Claude session in a workmux window")
	return cmd
}

func listAgents(dir string, out io.Writer) {
	names := config.ListAgentNames(dir)
	if len(names) == 0 {
		fmt.Fprintln(out, "No agents found. Run 'vteam init' first.")
		return
	}
	fmt.Fprintln(out, "Available agents:")
	fmt.Fprintln(out)
	for _, name := range names {
		agent, err := config.ResolveAgent(name, dir)
		if err != nil {
			fmt.Fprintf(out, "  %s  (invalid config)\n", name)
			continue
		}
		var flags []string
		if agent.Worktree {
			flags = append(flags, "worktree")
		}
		if agent.ReadOnly {
			flags = append(flags, "readOnly")
		}
		if agent.Output != "" {
			flags = append(flags, "output: "+agent.Output)
		}
		if agent.Input != "" {
			flags = append(flags, "input: "+agent.Input)
		}
		if agent.AutoPR {
			flags = append(flags, "autoPR")
		}
		suffix := ""
		if len(flags) > 0 {
			suffix = "  (" + strings.Join(flags, ", ") + ")"
		}
		fmt.Fprintf(out, "  %s%s\n", name, suffix)
	}
}

func runAgent(ctx context.Context, dir, name string, opts run.Options) error {
	agent, err := config.ResolveAgent(name, dir)
	if err != nil {
		return err
	}
	if opts.Task != "" && agent.Input != config.InputTask {
		return fmt.Errorf("--task only works for agents with input: %q", config.InputTask)
	}
	if opts.Interactive {
		if _, err := exec.LookPath("workmux"); err != nil {
			return errors.New("interactive runs need workmux on PATH (https://github.com/raine/workmux)")
		}
	}
	p, err := openProject(dir, os.Stderr)
	if err != nil {
		return err
	}
	ctx, stop := stopKeepingWorktreeOnSignal(ctx)
	defer stop()
	logger := log.Std()
	runLog, err := runlog.Start(p.Dir(), agent.Name, time.Now(), logger)
	if err != nil {
		return err
	}
	defer func() { _ = runLog.Close() }()
	logger.StartClock()
	logger.Banner(agent.Name, "log: "+statedir.Short(runLog.Path))

	cfg, err := config.Load(dir)
	if err != nil {
		logger.WriteFile(err.Error() + "\n")
		return err
	}
	deps, err := run.NewDeps(dir, p.Dir(), cfg, logger, agent)
	if err != nil {
		logger.WriteFile(err.Error() + "\n")
		return err
	}
	opts.LogPath = runLog.Path
	return run.Run(ctx, deps, agent, opts)
}

// stopKeepingWorktreeOnSignal cancels ctx with run.ErrStopKeepWorktree on runstate.StopKeepWorktreeSignal.
func stopKeepingWorktreeOnSignal(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, runstate.StopKeepWorktreeSignal)
	go func() {
		select {
		case <-sigs:
			cancel(run.ErrStopKeepWorktree)
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(sigs)
		cancel(nil)
	}
}

func statusDeps(dir string, p statedir.Project, cfg *config.Config) status.Deps {
	return status.Deps{
		Cwd: dir, Project: p, Config: cfg, Tasks: tasks.NewAven(cfg.Tasks), Now: time.Now, Host: tasks.Hostname(),
		IsAlive: lock.IsProcessAlive, Orphans: git.New(log.Discard()).FindOrphaned,
	}
}

func renderStatus(ctx context.Context, dir string, p statedir.Project) ([]string, error) {
	cfg, err := config.Load(dir)
	if err != nil {
		return nil, err
	}
	return status.Render(ctx, statusDeps(dir, p, cfg))
}

// loadAllStatus loads vteam status --all over every registered project whose repository still uses it.
// A non-zero pipeline adds the pipeline sections, as on the TUI's Overview. A nil cache reads every task again.
func loadAllStatus(ctx context.Context, pipeline time.Duration, cache *tasks.DetailCache) (status.Overview, error) {
	root, err := statedir.Root()
	if err != nil {
		return status.Overview{}, err
	}
	listed, err := statedir.List(root)
	if err != nil {
		return status.Overview{}, err
	}
	var projects []status.Project
	for _, l := range listed {
		if l.Missing || l.RenamedTo != "" {
			continue
		}
		sp := status.Project{Name: l.Name, Repo: l.Repo}
		if cfg, err := config.Load(l.Repo); err != nil {
			sp.Err = err
		} else {
			sp.Deps = statusDeps(l.Repo, l.Project, cfg)
			if cache != nil {
				sp.Deps.Tasks = cache.NewAven(cfg.Tasks)
			}
		}
		projects = append(projects, sp)
	}
	return status.LoadOverview(ctx, root, projects, time.Now(), pipeline), nil
}

// runTUI opens the TUI in a terminal inside a vteam project, and prints help everywhere else.
func runTUI(cmd *cobra.Command, _ []string) error {
	dir, err := cwd()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "vteam")); err != nil {
		if helpErr := cmd.Help(); helpErr != nil {
			return helpErr
		}
		fmt.Fprintln(cmd.ErrOrStderr(), ansi.Warn("\nNo vteam/ directory found. Run 'vteam init' to set one up."))
		return nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return cmd.Help()
	}
	p, err := openProject(dir, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	overviewTasks := tasks.NewDetailCache(time.Now)
	return tui.Run(cmd.Context(), tui.Deps{
		Project: loadProject(cmd.Context(), dir, p),
		RenderStatus: func(ctx context.Context, window time.Duration) (status.Overview, error) {
			return loadAllStatus(ctx, window, overviewTasks)
		},
		ForgetTasks:  overviewTasks.Forget,
		Agents:       func(now time.Time) []tui.Agent { return tui.LoadAgents(dir, p.Dir(), now) },
		LoadConfig:   func() (*config.Config, error) { return config.Load(dir) },
		SchedulerPID: func() int { return schedule.ReadPID(p.Root) },
		Now:          time.Now,
		RunOnce: func(name string, opts schedule.RunOptions) error {
			_, err := schedule.SpawnRun(p, name, opts, time.Now())
			return err
		},
		TaskChoices: func(ctx context.Context, name string) ([]tui.TaskChoice, error) {
			cfg, err := config.Load(dir)
			if err != nil {
				return nil, err
			}
			agent, err := config.ResolveAgent(name, dir)
			if err != nil {
				return nil, err
			}
			return tui.LoadTaskChoices(ctx, tasks.NewAven(cfg.Tasks), agent, cfg.Tasks.MaxRetries)
		},
		StopRun: func(name string, keepWorktree bool) error {
			_, err := runstate.Stop(p.Dir(), name, keepWorktree)
			return err
		},
		EnableCron:     func(name, expr string) error { return schedule.Enable(p, name, expr) },
		DisableCron:    func(name string) error { return schedule.Disable(p, name) },
		SaveCron:       func(name, expr string) error { return schedule.SaveDefaultCron(dir, name, expr) },
		StartScheduler: func() (int, error) { return schedule.StartDetached(p.Root) },
		AbandonedSessions: func(ctx context.Context) []reconcile.SessionLeftover {
			return sessionCleaner(dir, p).Leftovers(ctx)
		},
		CleanSessions: func(ctx context.Context, discardUnsaved bool) reconcile.SessionCleanup {
			return sessionCleaner(dir, p).Clean(ctx, discardUnsaved)
		},
	})
}

func sessionCleaner(dir string, p statedir.Project) reconcile.SessionCleaner {
	return reconcile.SessionCleaner{Cwd: dir, State: p.Dir(), Git: git.New(log.Discard()), Workmux: workmux.New()}
}

func loadProject(ctx context.Context, dir string, p statedir.Project) tui.Project {
	project := tui.Project{Name: filepath.Base(dir), Dir: dir, State: p.Dir()}
	if cfg, err := config.Load(dir); err == nil {
		project.Name, project.Label, project.FromAven = cfg.Tasks.Project, cfg.Tasks.Label, true
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		project.Branch = strings.TrimSpace(string(out))
	}
	return project
}

func statusCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show running agents, upcoming runs, and tasks that need attention",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var lines []string
			if all {
				o, err := loadAllStatus(cmd.Context(), 0, nil)
				if err != nil {
					return err
				}
				lines = o.Lines()
			} else {
				dir, err := cwd()
				if err != nil {
					return err
				}
				if err := requireVteamDir(dir, cmd.ErrOrStderr()); err != nil {
					return err
				}
				p, err := openProject(dir, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				if lines, err = renderStatus(cmd.Context(), dir, p); err != nil {
					return err
				}
			}
			fmt.Fprintln(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n")
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "show every registered project")
	return cmd
}

func cleanCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clean",
		Short: "Remove worktrees, delete local branches of earlier runs, break stale locks, return orphaned active tasks to todo, and delete old run states and logs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := cwd()
			if err != nil {
				return err
			}
			if err := requireVteamDir(dir, cmd.ErrOrStderr()); err != nil {
				return err
			}
			p, err := openProject(dir, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			g := git.New(log.Discard())
			clean.Run(cmd.Context(), clean.Deps{
				Cwd: dir, State: p.Dir(), Out: cmd.OutOrStdout(), Cleanup: g.CleanupOrphaned, Git: g,
				Tasks: func() (tasks.Manager, error) {
					cfg, err := config.Load(dir)
					if err != nil {
						return nil, err
					}
					return tasks.NewAven(cfg.Tasks), nil
				},
				IsAlive: lock.IsProcessAlive, Host: tasks.Hostname(),
			})
			return nil
		},
	}
}

func ensureMergeCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "ensure-merge",
		Short:  "Record merged PRs, cancel tasks with closed PRs, reopen tasks whose PRs need changes or conflict, and recover unfinished runs",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := cwd()
			if err != nil {
				return err
			}
			return ensureMerge(cmd.Context(), dir)
		},
	}
}

func ensureMerge(ctx context.Context, dir string) error {
	p, err := openProject(dir, os.Stderr)
	if err != nil {
		return err
	}
	logger := log.Std()
	runLog, err := runlog.Start(p.Dir(), ensuremerge.Name, time.Now(), logger)
	if err != nil {
		return err
	}
	defer func() { _ = runLog.Close() }()
	logger.StartClock()
	logger.Banner("ensure-merge", "log: "+statedir.Short(runLog.Path))

	err = func() error {
		cfg, err := config.Load(dir)
		if err != nil {
			return err
		}
		logger.Section("Setup")
		if err := os.MkdirAll(runstate.LocksDir(p.Dir()), 0o755); err != nil {
			return err
		}
		l, err := lock.Acquire(ctx, filepath.Join(runstate.LocksDir(p.Dir()), ensuremerge.Name), ensuremerge.Name, 30*time.Second)
		if err != nil {
			return err
		}
		defer l.Release()
		defer func() { retention.PruneAndLog(p.Dir(), ensuremerge.Name, time.Now(), logger) }()
		logger.Step("lock acquired")
		res, err := ensuremerge.Sweep(ctx, ensuremerge.Deps{Cwd: dir, State: p.Dir(), Config: cfg, Log: logger, Tasks: tasks.NewAven(cfg.Tasks), Platform: platform.New(cfg.Platform, dir), Workmux: workmux.New(),
			Git: git.New(logger), IsAlive: lock.IsProcessAlive, Host: tasks.Hostname(),
			Finalize: func(s session.Session) error {
				logPath := s.LogPath
				if logPath == "" {
					logPath = runlog.Path(p.Dir(), s.Agent, time.Now())
				}
				return schedule.SpawnFinalize(dir, s.RunID, logPath)
			}})
		if err != nil {
			return err
		}
		ensuremerge.LogSummary(logger, res)
		return nil
	}()
	if ctx.Err() != nil {
		logger.Stopped(ensuremerge.Name)
		return log.ErrStopped
	}
	if err != nil {
		logger.WriteFile(err.Error() + "\n")
		logger.Finished(ensuremerge.Name, err.Error())
		return log.ErrReported
	}
	logger.Finished(ensuremerge.Name, "")
	return nil
}

func cronCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "cron", Short: "Enable agent crons and run them in a long-lived scheduler"}
	inProject := func(fn func(cmd *cobra.Command, dir string, p statedir.Project, args []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			dir, err := cwd()
			if err != nil {
				return err
			}
			if err := requireVteamDir(dir, cmd.ErrOrStderr()); err != nil {
				return err
			}
			p, err := openProject(dir, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return fn(cmd, dir, p, args)
		}
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "start",
		Short: "Start the scheduler for the enabled crons of every project (runs in foreground)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := statedir.Root()
			if err != nil {
				return err
			}
			return schedule.New(root, log.Std()).Run(cmd.Context())
		},
	}, &cobra.Command{
		Use:   "enable <agent> [cron expression]",
		Short: "Enable an agent's cron (default: the cron in its agent.json)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: inProject(func(cmd *cobra.Command, dir string, p statedir.Project, args []string) error {
			return cronEnable(cmd.OutOrStdout(), dir, p, args)
		}),
	}, &cobra.Command{
		Use:   "disable <agent>",
		Short: "Disable an agent's cron",
		Args:  cobra.ExactArgs(1),
		RunE: inProject(func(cmd *cobra.Command, _ string, p statedir.Project, args []string) error {
			if err := schedule.Disable(p, args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), log.FormatListItem(ansi.OK("✓"), ansi.Bold(args[0])+" cron disabled"))
			return nil
		}),
	})
	return cmd
}

func cronEnable(out io.Writer, dir string, p statedir.Project, args []string) error {
	name, expr := args[0], schedule.DefaultCron(dir, args[0])
	if len(args) == 2 {
		expr = args[1]
	}
	if expr == "" {
		return fmt.Errorf("%s has no default cron in %s; pass a cron expression", name, schedule.DefaultCronFile(name))
	}
	if err := schedule.Enable(p, name, expr); err != nil {
		return err
	}
	now := time.Now()
	lines := []string{log.FormatListItem(ansi.OK("✓"), ansi.Bold(name)+" cron enabled "+ansi.Muted(expr))}
	if next := schedule.NextRun(expr, now); !next.IsZero() {
		lines = append(lines, log.FormatListDetail("next", log.FormatTimeOfDay(next, now)+" "+ansi.Muted("(in "+log.FormatAge(next.Sub(now))+")")))
	}
	if pid := schedule.ReadPID(p.Root); pid != 0 {
		lines = append(lines, log.FormatListDetail("scheduler", fmt.Sprintf("running (pid %d), picks it up within %s", pid, schedule.PollInterval)))
	} else {
		lines = append(lines, log.FormatListDetail("scheduler", ansi.Warn("not running")+" "+ansi.Muted("(start it with 'vteam cron start')")))
	}
	fmt.Fprintln(out, strings.Join(lines, "\n"))
	return nil
}

func skillCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "skill", Short: "Install vteam's skills for Claude Code or pi"}
	cmd.AddCommand(
		skillActionCmd("install", "Copy vteam's skills into ~/.claude/skills/", "overwrite skills that were changed by hand or not installed by vteam", skill.Install),
		skillActionCmd("uninstall", "Remove vteam's skills from ~/.claude/skills/", "remove skills even when they were changed by hand or not installed by vteam", skill.Uninstall),
	)
	return cmd
}

func skillActionCmd(use, short, forceUsage string, action func(source fs.FS, target string, force bool, out io.Writer) error) *cobra.Command {
	var pi, force bool
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		targetDir := skill.ClaudeDir
		if pi {
			targetDir = skill.PiDir
		}
		target, err := targetDir()
		if err != nil {
			return err
		}
		return action(skills.FS, target, force, cmd.OutOrStdout())
	}}
	cmd.Flags().BoolVar(&pi, "pi", false, "use pi's skills directory (~/.pi/agent/skills/, or under $PI_CODING_AGENT_DIR)")
	cmd.Flags().BoolVar(&force, "force", false, forceUsage)
	return cmd
}
