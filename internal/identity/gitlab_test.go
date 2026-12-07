package identity

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
)

// fakeGitLab answers the endpoints GitLabToken calls and records each request as "GET escaped-path".
type fakeGitLab struct {
	mu         sync.Mutex
	calls      []string
	user       map[string]any
	self       map[string]any
	rejected   bool
	noProject  bool
	noSelfInfo bool
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.EscapedPath())
	answer := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" || f.rejected {
		answer(http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
		return
	}
	switch r.URL.EscapedPath() {
	case "/user":
		answer(http.StatusOK, f.user)
	case "/personal_access_tokens/self":
		if f.noSelfInfo {
			answer(http.StatusNotFound, map[string]string{"error": "404 Not Found"})
			return
		}
		answer(http.StatusOK, f.self)
	case "/projects/acme%2Ftools%2Fapp":
		if f.noProject {
			answer(http.StatusNotFound, map[string]string{"message": "404 Project Not Found"})
			return
		}
		answer(http.StatusOK, map[string]int64{"id": 12})
	default:
		answer(http.StatusNotFound, map[string]string{"message": "unexpected request"})
	}
}

func gitlabOrigin(url string) *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		switch {
		case c.Name == "git" && strings.Join(c.Args, " ") == "remote get-url origin":
			return url + "\n", nil
		case c.Name == "ssh":
			return "hostname gitlab.example.com\n", nil
		}
		return "", execx.Failure(c, "unexpected")
	}}
}

func newGitLabToken(t *testing.T, remote string) (*GitLabToken, *fakeGitLab) {
	t.Helper()
	fake := &fakeGitLab{

		user: map[string]any{
			"id": 77, "username": "project_12_bot_abc", "name": "vteam-coder",
			"email": "project_12_bot_abc@noreply.gitlab.example.com",
		},
		self: map[string]any{"scopes": []string{"api", "write_repository"}, "expires_at": "2027-06-01"},
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	tok := &GitLabToken{Token: "glpat-secret", Exec: gitlabOrigin(remote), Dir: "/repo", HTTP: srv.Client(), Now: func() time.Time { return now }, API: srv.URL}
	return tok, fake
}

func TestGitLabTokenBot(t *testing.T) {
	tok, fake := newGitLabToken(t, "git@gitlab.example.com:acme/tools/app.git")
	bot, err := tok.Bot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := Bot{Login: "project_12_bot_abc", Name: "vteam-coder", Email: "project_12_bot_abc@noreply.gitlab.example.com"}
	if bot != want {
		t.Errorf("bot = %+v, want %+v", bot, want)
	}
	if login, err := tok.Login(t.Context()); err != nil || login != "project_12_bot_abc" {
		t.Errorf("login = %q, %v", login, err)
	}
	wantCalls := []string{"GET /user", "GET /personal_access_tokens/self", "GET /projects/acme%2Ftools%2Fapp"}
	if diff := cmp.Diff(wantCalls, fake.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
}

func TestGitLabTokenEmailFallback(t *testing.T) {
	tok, fake := newGitLabToken(t, "https://gitlab.example.com/acme/tools/app.git")
	fake.user = map[string]any{"id": 77, "username": "svc-vteam"}
	fake.noSelfInfo = true
	bot, err := tok.Bot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := Bot{Login: "svc-vteam", Name: "svc-vteam", Email: "77-svc-vteam@users.noreply.gitlab.example.com"}
	if bot != want {
		t.Errorf("bot = %+v, want %+v", bot, want)
	}
}

func TestGitLabTokenSetupErrors(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*fakeGitLab)
		err    string
	}{
		"rejected":      {func(f *fakeGitLab) { f.rejected = true }, "GitLab rejected the token for gitlab.example.com"},
		"missing scope": {func(f *fakeGitLab) { f.self["scopes"] = []string{"read_api"} }, "the GitLab token has scopes read_api; it needs api"},
		"no access":     {func(f *fakeGitLab) { f.noProject = true }, "GitLab user project_12_bot_abc cannot see acme/tools/app"},
	} {
		t.Run(name, func(t *testing.T) {
			tok, fake := newGitLabToken(t, "git@gitlab.example.com:acme/tools/app.git")
			c.change(fake)
			if _, err := tok.Login(t.Context()); err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("err = %v, want %q", err, c.err)
			}
		})
	}
}

func TestGitLabTokenExpiryReminder(t *testing.T) {
	tok, fake := newGitLabToken(t, "git@gitlab.example.com:acme/tools/app.git")
	fake.self["expires_at"] = "2026-12-10"
	login, err := tok.Login(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := "project_12_bot_abc (token expires 2026-12-10, rotate it)"; login != want {
		t.Errorf("login = %q, want %q", login, want)
	}
}

func TestGitLabRunnerEnv(t *testing.T) {
	tok, _ := newGitLabToken(t, "work:acme/tools/app.git")
	inner := &execx.Fake{}
	r := Runner{Inner: inner, Account: tok}
	for _, c := range []execx.Cmd{
		{Name: "glab", Args: []string{"api", "projects/:id"}},
		{Name: "git", Args: []string{"push", "--force-with-lease=refs/heads/b:", "origin", "HEAD:refs/heads/b"}},
		{Name: "git", Args: []string{"commit", "-m", "s"}},
		{Name: "gh", Args: []string{"pr", "list"}},
		{Name: "git", Args: []string{"fetch", "origin", "main"}},
	} {
		if _, err := r.Run(t.Context(), c); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
	}
	basic := base64.StdEncoding.EncodeToString([]byte("oauth2:glpat-secret"))
	want := [][]string{
		{"GITLAB_TOKEN=glpat-secret"},
		{
			"GIT_CONFIG_COUNT=4", "GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=",
			"GIT_CONFIG_KEY_1=credential.https://gitlab.example.com.helper", "GIT_CONFIG_VALUE_1=",
			"GIT_CONFIG_KEY_2=url.https://gitlab.example.com/acme/tools/app.git.insteadOf", "GIT_CONFIG_VALUE_2=work:acme/tools/app.git",
			"GIT_CONFIG_KEY_3=http.https://gitlab.example.com/.extraheader", "GIT_CONFIG_VALUE_3=AUTHORIZATION: basic " + basic,
		},
		{
			"GIT_AUTHOR_NAME=vteam-coder", "GIT_AUTHOR_EMAIL=project_12_bot_abc@noreply.gitlab.example.com",
			"GIT_COMMITTER_NAME=vteam-coder", "GIT_COMMITTER_EMAIL=project_12_bot_abc@noreply.gitlab.example.com",
		},
		nil,
		nil,
	}
	for i, c := range inner.Calls() {
		if diff := cmp.Diff(want[i], c.Env); diff != "" {
			t.Errorf("%s env (-want +got):\n%s", c, diff)
		}
		if strings.Contains(c.String(), "glpat-") {
			t.Errorf("token in the command line: %s", c)
		}
	}
}

func TestGitLabRunnerReportsSetupFailure(t *testing.T) {
	tok, fake := newGitLabToken(t, "git@gitlab.example.com:acme/tools/app.git")
	fake.rejected = true
	inner := &execx.Fake{}
	_, err := Runner{Inner: inner, Account: tok}.Run(t.Context(), execx.Cmd{Name: "glab", Args: []string{"mr", "list"}})
	if err == nil || !strings.Contains(err.Error(), "glab mr list: act as the GitLab token's user: GitLab rejected the token") {
		t.Fatalf("err = %v", err)
	}
	if len(inner.Calls()) != 0 {
		t.Error("glab ran as the user after the token failed")
	}
}

func TestNewGitLabTokenReadsToken(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bot.token"), []byte("glpat-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.token"), []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		cfg config.GitLabToken
		err string
	}{
		"relative file": {cfg: config.GitLabToken{TokenFile: "bot.token"}},
		"absolute file": {cfg: config.GitLabToken{TokenFile: filepath.Join(dir, "bot.token")}},
		"empty file":    {cfg: config.GitLabToken{TokenFile: "empty.token"}, err: "is empty"},
		"missing file":  {cfg: config.GitLabToken{TokenFile: "missing.token"}, err: "read the GitLab token"},
	} {
		t.Run(name, func(t *testing.T) {
			tok, err := NewGitLabToken(c.cfg, dir, execx.OS{})
			switch {
			case c.err == "" && err != nil:
				t.Fatal(err)
			case c.err == "" && tok.Token != "glpat-secret":
				t.Errorf("token = %q", tok.Token)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("err = %v, want %q", err, c.err)
			}
		})
	}
}
