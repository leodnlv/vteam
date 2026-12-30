package platform

import (
	"strings"
	"testing"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/model"
)

func TestRemoteHost(t *testing.T) {
	cases := []struct {
		remote string
		host   string
		viaSSH bool
	}{
		{"git@github.com:owner/repo.git", "github.com", true},
		{"github-work:owner/repo.git", "github-work", true},
		{"ssh://git@gitlab.acme.io:2222/group/repo.git", "gitlab.acme.io", true},
		{"git+ssh://git@gitlab.com/group/repo", "gitlab.com", true},
		{"https://github.com/owner/repo.git", "github.com", false},
		{"https://user:token@gitlab.com/group/repo.git", "gitlab.com", false},
		{"/srv/git/repo.git", "", false},
		{"./relative/repo", "", false},
		{"file:///srv/git/repo.git", "", false},
	}
	for _, c := range cases {
		host, viaSSH := remoteHost(c.remote)
		if host != c.host || viaSSH != c.viaSSH {
			t.Errorf("remoteHost(%q) = %q, %v; want %q, %v", c.remote, host, viaSSH, c.host, c.viaSSH)
		}
	}
}

func TestPlatformForHost(t *testing.T) {
	for host, want := range map[string]model.Platform{
		"github.com":         model.GitHub,
		"GitHub.acme.com":    model.GitHub,
		"ssh.github.com":     model.GitHub,
		"gitlab.com":         model.GitLab,
		"gitlab.acme.io":     model.GitLab,
		"git.acme.io":        "",
		"github.gitlab.test": "",
	} {
		if got := platformForHost(host); got != want {
			t.Errorf("platformForHost(%q) = %q, want %q", host, got, want)
		}
	}
}

func remotes(origin, sshConfig string) *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		switch c.Name + " " + strings.Join(c.Args, " ") {
		case "git remote get-url origin":
			if origin == "" {
				return "", execx.Failure(c, "error: No such remote 'origin'")
			}
			return origin + "\n", nil
		}
		if c.Name == "ssh" && sshConfig != "" {
			return sshConfig, nil
		}
		return "", execx.Failure(c, "unexpected")
	}}
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name, origin, ssh string
		want              model.Platform
		err               string
	}{
		{name: "github", origin: "git@github.com:o/r.git", want: model.GitHub},
		{name: "gitlab https", origin: "https://gitlab.com/g/r.git", want: model.GitLab},
		{name: "ssh alias", origin: "work:o/r.git", ssh: "user git\nhostname gitlab.acme.io\nport 22\n", want: model.GitLab},
		{name: "unknown host", origin: "https://git.acme.io/o/r.git", err: "can't tell whether git.acme.io"},
		{name: "unknown alias", origin: "work:o/r.git", ssh: "hostname git.acme.io\n", err: "can't tell whether git.acme.io"},
		{name: "no origin", err: "read the origin remote"},
		{name: "local path", origin: "/srv/git/r.git", err: "has no host"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Detect(ctx, remotes(c.origin, c.ssh), "/r")
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) || !strings.Contains(err.Error(), `set "platform"`) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("Detect = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestDetectSkipsSSHForHTTPS(t *testing.T) {
	f := remotes("https://git.acme.io/o/r.git", "hostname github.com\n")
	if _, err := Detect(ctx, f, "/r"); err == nil {
		t.Fatal("expected an error")
	}
	for _, args := range f.Args() {
		if args[0] == "ssh" {
			t.Errorf("ran %v for an https remote", args)
		}
	}
}

func TestNewDetectsWhenUnset(t *testing.T) {
	if _, ok := New("", "/r").(*auto); !ok {
		t.Error("empty platform should detect")
	}
}

func TestAutoDetectsOnceAndDelegates(t *testing.T) {
	f := &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		if c.Name == "git" {
			return "https://gitlab.com/g/r.git\n", nil
		}
		return "", nil
	}}
	a := &auto{exec: f, dir: "/r"}
	for range 2 {
		if err := a.PostComment(ctx, 7, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	var git, glab int
	for _, c := range f.Calls() {
		switch c.Name {
		case "git":
			git++
		case "glab":
			glab++
			if c.Dir != "/r" {
				t.Errorf("glab ran in %q", c.Dir)
			}
		default:
			t.Errorf("unexpected %s", c)
		}
	}
	if git != 1 || glab != 2 {
		t.Errorf("git calls = %d, glab calls = %d; want 1, 2", git, glab)
	}
}

func TestAutoReturnsTheDetectionError(t *testing.T) {
	a := &auto{exec: remotes("https://git.acme.io/o/r.git", ""), dir: "/r"}
	if _, err := a.CreatePR(ctx, PRRequest{}); err == nil || !strings.Contains(err.Error(), "git.acme.io") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadOrigin(t *testing.T) {
	cases := []struct {
		name, origin, ssh string
		want              Origin
		err               string
	}{
		{name: "scp-like", origin: "git@github.com:o/r.git", ssh: "hostname github.com\n",
			want: Origin{URL: "git@github.com:o/r.git", Host: "github.com", Path: "o/r"}},
		{name: "ssh alias", origin: "github-work:o/r.git", ssh: "user git\nhostname github.com\n",
			want: Origin{URL: "github-work:o/r.git", Host: "github.com", Path: "o/r"}},
		{name: "ssh url with port", origin: "ssh://git@ghe.acme.io:2222/o/r.git", ssh: "hostname ghe.acme.io\n",
			want: Origin{URL: "ssh://git@ghe.acme.io:2222/o/r.git", Host: "ghe.acme.io", Path: "o/r"}},
		{name: "https without suffix", origin: "https://github.com/o/r/",
			want: Origin{URL: "https://github.com/o/r/", Host: "github.com", Path: "o/r"}},
		{name: "local path", origin: "/srv/git/r.git", err: "has no host"},
		{name: "no origin", err: "read the origin remote"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ReadOrigin(t.Context(), remotes(c.origin, c.ssh), "/repo")
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want it to contain %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestAutoListsOpenPRsWithTheirBranch(t *testing.T) {
	for origin, list := range map[string]string{
		"https://github.com/o/r.git": `[{"number":3,"headRefName":"vteam/x","url":"u"}]`,
		"https://gitlab.com/g/r.git": `[{"iid":3,"source_branch":"vteam/x","web_url":"u","source_project_id":1,"target_project_id":1}]`,
	} {
		a := &auto{exec: responder(map[string]string{"git remote get-url origin": origin, "gh pr list": list, "glab api": list}), dir: "/r"}
		prs, err := a.OpenPRs(ctx)
		if err != nil || len(prs) != 1 || prs[0].Branch != "vteam/x" || prs[0].URL != "u" || prs[0].Fork {
			t.Errorf("%s: prs %+v err %v", origin, prs, err)
		}
	}
}
