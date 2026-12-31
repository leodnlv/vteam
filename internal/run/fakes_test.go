package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/workmux"
)

type fakeClaude struct {
	mu        sync.Mutex
	calls     []claude.Options
	responses []func(claude.Options) claude.Result
	fallback  func(claude.Options) claude.Result
}

func result(text string, exitCode int) claude.Result {
	cost := 0.01
	return claude.Result{ExitCode: exitCode, ResultText: text, CostUSD: &cost}
}

func (f *fakeClaude) then(fn func(claude.Options) claude.Result) *fakeClaude {
	f.responses = append(f.responses, fn)
	return f
}

func (f *fakeClaude) thenText(text string) *fakeClaude {
	return f.then(func(claude.Options) claude.Result { return result(text, 0) })
}

// Run calls the next response. Like claude.CLI, it fails when the context is already cancelled, but a response that
// cancels the run to stop it ends in a non-zero exit code without an error.
func (f *fakeClaude) Run(ctx context.Context, opts claude.Options) (claude.Result, error) {
	if err := ctx.Err(); err != nil {
		return claude.Result{}, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, opts)
	var fn func(claude.Options) claude.Result
	if len(f.responses) > 0 {
		fn, f.responses = f.responses[0], f.responses[1:]
	} else {
		fn = f.fallback
	}
	f.mu.Unlock()
	if fn == nil {
		return claude.Result{}, errors.New("unexpected claude call")
	}
	res := fn(opts)
	if ctx.Err() != nil && res.ExitCode == 0 {
		res.ExitCode = 1
	}
	return res, nil
}

func (f *fakeClaude) Calls() []claude.Options {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]claude.Options(nil), f.calls...)
}

type pushCall struct{ Path, Branch, RemoteSHA string }

// fakeWorktrees fakes creating, checking out, merging, and pushing, but commits with real git in a scratch repo.
type fakeWorktrees struct {
	t        *testing.T
	root     string
	real     *git.Git
	mu       sync.Mutex
	order    []string
	created  []string
	checked  []string
	pushes   []pushCall
	merges   []string
	removed  []string
	conflict []string
	mergeErr error
	newSHA   string
	onPush   func()
	// onAdd runs while the worktree at the given path is being created; an error fails the creation.
	onAdd    func(path string) error
	onMerge  func()
	branches []string
	deleted  []string
	pushErr  error
	// realSHA reads HEAD from the scratch repo instead of returning a fixed sha.
	realSHA bool
}

func newFakeWorktrees(t *testing.T, root string) *fakeWorktrees {
	return &fakeWorktrees{t: t, root: root, real: git.New(log.Discard()), newSHA: ""}
}

func (f *fakeWorktrees) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order = append(f.order, event)
}

func (f *fakeWorktrees) scratchRepo(branch string) string {
	path := filepath.Join(f.root, ".worktrees", branch)
	if err := os.MkdirAll(path, 0o755); err != nil {
		f.t.Fatal(err)
	}
	gittest.Run(f.t, path, "init", "-q")
	gittest.Run(f.t, path, "config", "user.email", "test@example.com")
	gittest.Run(f.t, path, "config", "user.name", "test")
	gittest.Run(f.t, path, "commit", "-q", "--allow-empty", "-m", "init")
	return path
}

func (f *fakeWorktrees) adding(path string) error {
	if f.onAdd == nil {
		return nil
	}
	return f.onAdd(path)
}

func (f *fakeWorktrees) CreateWorktree(_ context.Context, _, slug, _, dir string) (git.Session, error) {
	f.created = append(f.created, slug)
	if err := f.adding(git.WorktreePath(dir, git.TaskBranch(slug))); err != nil {
		return git.Session{}, err
	}
	branch := "vteam/test-agent-run"
	return git.Session{Path: f.scratchRepo(branch), Branch: branch, RemoteSHA: f.newSHA}, nil
}

func (f *fakeWorktrees) CheckoutWorktree(_ context.Context, root, branch, dir string) (git.Session, error) {
	f.checked = append(f.checked, root+"|"+branch+"|"+dir)
	if err := f.adding(git.WorktreePath(dir, branch)); err != nil {
		return git.Session{}, err
	}
	return git.Session{Path: f.scratchRepo(branch), Branch: branch, RemoteSHA: "pr-head-sha"}, nil
}

func (f *fakeWorktrees) RemoveWorktree(ctx context.Context, _, path string) {
	if ctx.Err() != nil {
		return
	}
	f.removed = append(f.removed, path)
}

func (f *fakeWorktrees) MergeBaseBranch(_ context.Context, wt, base string) ([]string, error) {
	f.merges = append(f.merges, wt+"|"+base)
	if f.onMerge != nil {
		f.onMerge()
	}
	return f.conflict, f.mergeErr
}

func (f *fakeWorktrees) Push(ctx context.Context, path, branch, remoteSHA string) error {
	if f.onPush != nil {
		f.onPush()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.pushErr != nil {
		return f.pushErr
	}
	f.record("push")
	f.pushes = append(f.pushes, pushCall{path, branch, remoteSHA})
	return nil
}

func (f *fakeWorktrees) RemoteBranchSHA(context.Context, string, string) (string, error) {
	return "", nil
}

func (f *fakeWorktrees) CommitSHA(ctx context.Context, dir string) (string, error) {
	if f.realSHA {
		return f.real.CommitSHA(ctx, dir)
	}
	return "abc1234def", nil
}

func (f *fakeWorktrees) CreateBranch(_ context.Context, _, branch, remote string) (string, error) {
	f.branches = append(f.branches, branch+"<-"+remote)
	return "remote-" + remote + "-sha", nil
}

func (f *fakeWorktrees) DeleteBranch(_ context.Context, _, branch string) error {
	f.deleted = append(f.deleted, branch)
	return nil
}

func (f *fakeWorktrees) DeleteBranchAt(ctx context.Context, repoRoot, branch string, _ ...string) (bool, error) {
	return true, f.DeleteBranch(ctx, repoRoot, branch)
}

// pushHook is real git with a hook that runs after each push and may replace its error or panic, like a crash.
type pushHook struct {
	*git.Git
	afterPush func(err error) error
}

func (p *pushHook) Push(ctx context.Context, worktree, branch, remoteSHA string) error {
	err := p.Git.Push(ctx, worktree, branch, remoteSHA)
	if p.afterPush != nil {
		return p.afterPush(err)
	}
	return err
}

type fakeWorkmux struct {
	git       *fakeWorktrees
	added     []string
	opened    []workmux.OpenOptions
	removed   []string
	list      []workmux.Worktree
	openErr   error
	removeErr error
	// realRepo makes Add create a real worktree of this repository.
	realRepo string
}

func (f *fakeWorkmux) Add(_ context.Context, _, branch string) (workmux.Worktree, error) {
	f.added = append(f.added, branch)
	handle := strings.ReplaceAll(branch, "/", "-")
	if f.realRepo != "" {
		path := filepath.Join(f.realRepo, ".worktrees", handle)
		gittest.Run(f.git.t, f.realRepo, "worktree", "add", "-q", path, branch)
		return workmux.Worktree{Handle: handle, Branch: branch, Path: path}, nil
	}
	return workmux.Worktree{Handle: handle, Branch: branch, Path: f.git.scratchRepo(handle)}, nil
}

func (f *fakeWorkmux) Open(_ context.Context, _ string, o workmux.OpenOptions) error {
	f.opened = append(f.opened, o)
	return f.openErr
}

func (f *fakeWorkmux) Remove(_ context.Context, _, handle string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removed = append(f.removed, handle)
	return nil
}

func (f *fakeWorkmux) List(context.Context, string) ([]workmux.Worktree, error) { return f.list, nil }

func (f *fakeWorktrees) HasUncommittedChanges(ctx context.Context, dir string) bool {
	return f.real.HasUncommittedChanges(ctx, dir)
}

func (f *fakeWorktrees) CommitAll(ctx context.Context, dir, subject, body string) error {
	return f.real.CommitAll(ctx, dir, subject, body)
}

type replyCall struct {
	Number         int
	ThreadID, Body string
}

type fakePlatform struct {
	mu        sync.Mutex
	order     *[]string
	pr        *model.PullRequestInfo
	threads   []model.ReviewThread
	prURL     string
	createErr error
	replyErr  error
	// replyErrs fails replies by thread ID.
	replyErrs  map[string]error
	resolveErr error

	prLookups []string
	created   []platform.PRRequest
	replies   []replyCall
	resolved  []string
	posted    []string
	comments  []model.ReviewComment
	labels    []string
	labelErr  func(change string) error

	openPRs     []model.OpenPR
	openPRsErr  error
	bodies      map[int][]string
	foreign     map[int][]string
	login       string
	diff        model.PRDiff
	reviewErrs  []error
	diffErrs    map[int]error
	rejectLines []int
	reviews     []postedReview
	bodyLookups []int
	withdrawn   []int
}

type postedReview struct {
	Number int
	Refs   model.DiffRefs
	Review model.CodeReview
}

func (f *fakePlatform) OpenPRs(context.Context) ([]model.OpenPR, error) {
	return f.openPRs, f.openPRsErr
}
func (f *fakePlatform) ReviewBodies(_ context.Context, number int) ([]model.ReviewBody, error) {
	f.bodyLookups = append(f.bodyLookups, number)
	var out []model.ReviewBody
	for _, b := range f.foreign[number] {
		out = append(out, model.ReviewBody{Author: "mallory", Body: b})
	}
	for _, b := range f.bodies[number] {
		out = append(out, model.ReviewBody{Author: f.currentLogin(), Body: b})
	}
	return out, nil
}

func (f *fakePlatform) currentLogin() string {
	if f.login == "" {
		return "vteam-reviewer"
	}
	return f.login
}

func (f *fakePlatform) CurrentLogin(context.Context) (string, error) { return f.currentLogin(), nil }
func (f *fakePlatform) PRDiff(_ context.Context, pr model.OpenPR) (model.PRDiff, error) {
	if err := f.diffErrs[pr.Number]; err != nil {
		return model.PRDiff{}, err
	}
	return f.diff, nil
}

// PostReview fails with the next queued error, and otherwise rejects inline comments on the lines in rejectLines.
func (f *fakePlatform) PostReview(_ context.Context, number int, refs model.DiffRefs, review model.CodeReview) ([]int, error) {
	if len(f.reviewErrs) > 0 {
		err := f.reviewErrs[0]
		f.reviewErrs = f.reviewErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	f.reviews = append(f.reviews, postedReview{number, refs, review})
	var failed []int
	for i, c := range review.Comments {
		if slices.Contains(f.rejectLines, c.Line) {
			failed = append(failed, i)
		}
	}
	return failed, nil
}

func (f *fakePlatform) WithdrawApproval(_ context.Context, number int, _ string, mine func(author, body string) bool) error {
	for _, body := range f.bodies[number] {
		if mine(f.currentLogin(), body) {
			f.withdrawn = append(f.withdrawn, number)
			return nil
		}
	}
	return nil
}

func (f *fakePlatform) PullRequest(_ context.Context, url string) (model.PullRequestInfo, error) {
	f.prLookups = append(f.prLookups, url)
	if f.pr != nil {
		return *f.pr, nil
	}
	for _, pr := range f.openPRs {
		if pr.URL == url {
			return model.PullRequestInfo{ReviewablePR: pr.ReviewablePR, State: model.PROpen, BaseBranch: pr.BaseBranch, Labels: pr.Labels, Mergeable: pr.Mergeable}, nil
		}
	}
	return model.PullRequestInfo{}, errors.New("no PR configured")
}
func (f *fakePlatform) OpenReviewThreads(context.Context, int) ([]model.ReviewThread, error) {
	return f.threads, nil
}
func (f *fakePlatform) ReplyToThread(_ context.Context, number int, id, body string) error {
	if f.order != nil {
		*f.order = append(*f.order, "reply")
	}
	if f.replyErr != nil {
		return f.replyErr
	}
	if err := f.replyErrs[id]; err != nil {
		return err
	}
	f.replies = append(f.replies, replyCall{number, id, body})
	return nil
}
func (f *fakePlatform) ResolveThread(_ context.Context, _ int, id string) error {
	if f.resolveErr != nil {
		return f.resolveErr
	}
	f.resolved = append(f.resolved, id)
	return nil
}
func (f *fakePlatform) PostComment(_ context.Context, _ int, body string) error {
	f.posted = append(f.posted, body)
	return nil
}
func (f *fakePlatform) Comments(context.Context, int) ([]model.ReviewComment, error) {
	return f.comments, nil
}

func (f *fakePlatform) AddLabel(ctx context.Context, number int, label string) error {
	return f.relabel(ctx, number, "+"+label, func(labels []string) []string { return append(labels, label) })
}

func (f *fakePlatform) RemoveLabel(ctx context.Context, number int, label string) error {
	return f.relabel(ctx, number, "-"+label, func(labels []string) []string {
		return slices.DeleteFunc(labels, func(l string) bool { return l == label })
	})
}

// relabel records change as "#<number> <change>" and applies it to openPRs, unless labelErr rejects it.
func (f *fakePlatform) relabel(ctx context.Context, number int, change string, apply func([]string) []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.labelErr != nil {
		if err := f.labelErr(change); err != nil {
			return err
		}
	}
	f.labels = append(f.labels, fmt.Sprintf("#%d %s", number, change))
	for i := range f.openPRs {
		if f.openPRs[i].Number == number {
			f.openPRs[i].Labels = apply(slices.Clone(f.openPRs[i].Labels))
		}
	}
	return nil
}
func (f *fakePlatform) CreatePR(_ context.Context, req platform.PRRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	if f.createErr != nil {
		return "", f.createErr
	}
	if f.prURL == "" {
		return "https://github.com/org/repo/pull/99", nil
	}
	return f.prURL, nil
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	return gittest.Run(t, dir, args...)
}

type notification struct{ Title, Message string }

type fakeNotifier struct {
	mu   sync.Mutex
	sent []notification
	err  error
}

func (f *fakeNotifier) Notify(_ context.Context, title, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, notification{title, message})
	return f.err
}

func (f *fakeNotifier) Sent() []notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notification(nil), f.sent...)
}
