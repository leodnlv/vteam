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
	o, viaSSH, err := parseOrigin(ctx, r, dir)
	if err != nil {
		return "", fmt.Errorf("detect platform: %w; set \"platform\" in vteam/vteam.config.json", err)
	}
	if o.Host == "" {
		return "", fmt.Errorf("detect platform: origin remote %q has no host; set \"platform\" in vteam/vteam.config.json", o.URL)
	}
	if p := platformForHost(o.Host); p != "" {
		return p, nil
	}
	if viaSSH {
		o.Host = sshHostname(ctx, r, dir, o.Host)
		if p := platformForHost(o.Host); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("detect platform: can't tell whether %s is GitHub or GitLab; set \"platform\" in vteam/vteam.config.json", o.Host)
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

// sshHostname returns the host an SSH alias stands for, or the alias itself when ssh does not say.
func sshHostname(ctx context.Context, r execx.Runner, dir, alias string) string {
	out, err := run(ctx, r, dir, "ssh", "-G", alias)
	if err != nil {
		return alias
	}
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(line, "hostname "); ok && strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	return alias
}

// Lazy returns the platform client. A detecting one reads the origin remote on its first call, so commands that never
// talk to a platform work without a detectable origin.
type Lazy func(ctx context.Context) Platform

// Fixed is a Lazy with nothing to detect.
func Fixed(p Platform) Lazy {
	return func(context.Context) Platform { return p }
}

func detecting(r execx.Runner, dir string) Lazy {
	var once sync.Once
	var client Platform
	return func(ctx context.Context) Platform {
		once.Do(func() {
			p, err := Detect(ctx, r, dir)
			if err != nil {
				r = failing{err}
			}
			client = forPlatform(p, r, dir)
		})
		return client
	}
}

// failing makes every method of a client return the detection error, so callers handle it like any platform error.
type failing struct{ err error }

func (f failing) Run(context.Context, execx.Cmd) (string, error) { return "", f.err }

// Origin is the origin remote as git has it, and the host and repository path it points at.
type Origin struct {
	URL  string
	Host string
	// Path is the repository path without slashes around it or a .git suffix, e.g. "owner/repo".
	Path string
}

// ReadOrigin reads the origin remote, resolving an SSH host alias with `ssh -G`.
func ReadOrigin(ctx context.Context, r execx.Runner, dir string) (Origin, error) {
	o, viaSSH, err := parseOrigin(ctx, r, dir)
	if err != nil {
		return Origin{}, err
	}
	if o.Host == "" || o.Path == "" {
		return Origin{}, fmt.Errorf("origin remote %q has no host or repository path", o.URL)
	}
	if viaSSH {
		o.Host = sshHostname(ctx, r, dir, o.Host)
	}
	return o, nil
}

// parseOrigin reads the origin remote as it is written: Host may be an SSH alias, and Host and Path may be empty.
func parseOrigin(ctx context.Context, r execx.Runner, dir string) (o Origin, viaSSH bool, err error) {
	out, err := run(ctx, r, dir, "git", "remote", "get-url", "origin")
	if err != nil {
		return Origin{}, false, fmt.Errorf("read the origin remote: %w", err)
	}
	o.URL = strings.TrimSpace(out)
	o.Host, viaSSH = remoteHost(o.URL)
	o.Path = strings.TrimSuffix(strings.Trim(remotePath(o.URL), "/"), ".git")
	return o, viaSSH, nil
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
