package platform

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

// Detect tells GitHub from GitLab by the host of the origin remote, resolving SSH host aliases with `ssh -G`.
func Detect(ctx context.Context, r execx.Runner, dir string) (model.Platform, error) {
	out, err := run(ctx, r, dir, "git", "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("detect platform: read the origin remote: %w; set \"platform\" in vteam/vteam.config.json", err)
	}
	remote := strings.TrimSpace(out)
	host, viaSSH := remoteHost(remote)
	if host == "" {
		return "", fmt.Errorf("detect platform: origin remote %q has no host; set \"platform\" in vteam/vteam.config.json", remote)
	}
	if p := platformForHost(host); p != "" {
		return p, nil
	}
	if viaSSH {
		if resolved := sshHostname(ctx, r, dir, host); resolved != "" {
			if p := platformForHost(resolved); p != "" {
				return p, nil
			}
			host = resolved
		}
	}
	return "", fmt.Errorf("detect platform: can't tell whether %s is GitHub or GitLab; set \"platform\" in vteam/vteam.config.json", host)
}

// remoteHost returns the host of a git remote URL and whether git reaches it over SSH.
func remoteHost(remote string) (host string, viaSSH bool) {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", false
		}
		return u.Hostname(), strings.Contains(u.Scheme, "ssh")
	}
	colon := strings.Index(remote, ":")
	if colon <= 0 || strings.Contains(remote[:colon], "/") {
		return "", false
	}
	host = remote[:colon]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return host, true
}

func platformForHost(host string) model.Platform {
	host = strings.ToLower(host)
	hub, lab := strings.Contains(host, "github"), strings.Contains(host, "gitlab")
	switch {
	case hub && !lab:
		return model.GitHub
	case lab && !hub:
		return model.GitLab
	}
	return ""
}

func sshHostname(ctx context.Context, r execx.Runner, dir, alias string) string {
	out, err := run(ctx, r, dir, "ssh", "-G", alias)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(line, "hostname "); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

// auto detects the platform on its first call, so commands that never talk to a platform never pay for detection.
type auto struct {
	exec execx.Runner
	dir  string

	once     sync.Once
	platform Platform
	err      error
}

func (a *auto) resolve(ctx context.Context) (Platform, error) {
	a.once.Do(func() {
		p, err := Detect(ctx, a.exec, a.dir)
		if err != nil {
			a.err = err
			return
		}
		a.platform = forPlatform(p, a.exec, a.dir)
	})
	return a.platform, a.err
}

func (a *auto) FindReviewablePR(ctx context.Context, labels []string) (*model.ReviewablePR, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.FindReviewablePR(ctx, labels)
}

func (a *auto) ReviewComments(ctx context.Context, number int) ([]model.ReviewComment, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.ReviewComments(ctx, number)
}

func (a *auto) RepoSlug(ctx context.Context) (string, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return "", err
	}
	return p.RepoSlug(ctx)
}

func (a *auto) PullRequest(ctx context.Context, url string) (model.PullRequestInfo, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return model.PullRequestInfo{}, err
	}
	return p.PullRequest(ctx, url)
}

func (a *auto) OpenReviewThreads(ctx context.Context, number int) ([]model.ReviewThread, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.OpenReviewThreads(ctx, number)
}

func (a *auto) ReplyToThread(ctx context.Context, number int, threadID, body string) error {
	p, err := a.resolve(ctx)
	if err != nil {
		return err
	}
	return p.ReplyToThread(ctx, number, threadID, body)
}

func (a *auto) ResolveThread(ctx context.Context, number int, threadID string) error {
	p, err := a.resolve(ctx)
	if err != nil {
		return err
	}
	return p.ResolveThread(ctx, number, threadID)
}

func (a *auto) PostComment(ctx context.Context, number int, body string) error {
	p, err := a.resolve(ctx)
	if err != nil {
		return err
	}
	return p.PostComment(ctx, number, body)
}

func (a *auto) RemoveLabel(ctx context.Context, number int, label string) error {
	p, err := a.resolve(ctx)
	if err != nil {
		return err
	}
	return p.RemoveLabel(ctx, number, label)
}

func (a *auto) CreatePR(ctx context.Context, req PRRequest) (string, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return "", err
	}
	return p.CreatePR(ctx, req)
}

func (a *auto) OpenPRs(ctx context.Context) ([]model.OpenPR, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.OpenPRs(ctx)
}

func (a *auto) ReviewBodies(ctx context.Context, number int) ([]model.ReviewBody, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.ReviewBodies(ctx, number)
}

func (a *auto) CurrentLogin(ctx context.Context) (string, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return "", err
	}
	return p.CurrentLogin(ctx)
}

func (a *auto) PRDiff(ctx context.Context, pr model.OpenPR) (model.PRDiff, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return model.PRDiff{}, err
	}
	return p.PRDiff(ctx, pr)
}

func (a *auto) PostReview(ctx context.Context, number int, refs model.DiffRefs, review model.CodeReview) ([]int, error) {
	p, err := a.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return p.PostReview(ctx, number, refs, review)
}

func (a *auto) WithdrawApproval(ctx context.Context, number int, message string, mine func(author, body string) bool) error {
	p, err := a.resolve(ctx)
	if err != nil {
		return err
	}
	return p.WithdrawApproval(ctx, number, message, mine)
}

// Origin is the origin remote as git has it, and the host and repository path it points at.
type Origin struct {
	URL  string
	Host string
	// Path is the repository path without slashes around it or a .git suffix, e.g. "owner/repo".
	Path string
}

// ReadOrigin reads the origin remote, resolving an SSH host alias with `ssh -G`.
func ReadOrigin(ctx context.Context, r execx.Runner, dir string) (Origin, error) {
	out, err := run(ctx, r, dir, "git", "remote", "get-url", "origin")
	if err != nil {
		return Origin{}, fmt.Errorf("read the origin remote: %w", err)
	}
	o := Origin{URL: strings.TrimSpace(out)}
	host, viaSSH := remoteHost(o.URL)
	o.Path = strings.TrimSuffix(strings.Trim(remotePath(o.URL), "/"), ".git")
	if host == "" || o.Path == "" {
		return Origin{}, fmt.Errorf("origin remote %q has no host or repository path", o.URL)
	}
	o.Host = host
	if viaSSH {
		if resolved := sshHostname(ctx, r, dir, host); resolved != "" {
			o.Host = resolved
		}
	}
	return o, nil
}

func remotePath(remote string) string {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return ""
		}
		return u.Path
	}
	_, path, _ := strings.Cut(remote, ":")
	return path
}
