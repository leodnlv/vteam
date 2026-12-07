package identity

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/platform"
)

// expiryWarning is how soon before a GitLab token expires the run log says so. GitLab tokens are not renewed.
const expiryWarning = 14 * 24 * time.Hour

// GitLabToken acts as the user a GitLab access token belongs to: the bot user of a project or group access token,
// a service account, or a person. Everything it learns from GitLab is fetched on first use and cached.
type GitLabToken struct {
	Token string
	// Exec runs git and ssh as the user, to read the origin remote.
	Exec execx.Runner
	Dir  string
	HTTP *http.Client
	Now  func() time.Time
	// API is the REST API root; empty means the one of the origin remote's host.
	API string

	mu      sync.Mutex
	origin  platform.Origin
	bot     Bot
	expires time.Time
}

// NewGitLabToken reads the token from its file. A relative path is relative to dir.
func NewGitLabToken(cfg config.GitLabToken, dir string, exec execx.Runner) (*GitLabToken, error) {
	token, err := readGitLabToken(cfg, dir)
	if err != nil {
		return nil, err
	}
	return &GitLabToken{Token: token, Exec: exec, Dir: dir, HTTP: &http.Client{Timeout: 30 * time.Second}, Now: time.Now}, nil
}

func readGitLabToken(cfg config.GitLabToken, dir string) (string, error) {
	tokenPath, err := expandPath(cfg.TokenFile, dir)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		return "", fmt.Errorf("read the GitLab token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("GitLab token file %s is empty", tokenPath)
	}
	return token, nil
}

func (g *GitLabToken) kind() string { return "GitLab token's user" }

func (g *GitLabToken) cli() string { return "glab" }

func (g *GitLabToken) cliEnv(ctx context.Context) ([]string, error) {
	if err := g.ready(ctx); err != nil {
		return nil, err
	}
	return []string{"GITLAB_TOKEN=" + g.Token}, nil
}

func (g *GitLabToken) pushConfig(ctx context.Context) ([]string, error) {
	if err := g.ready(ctx); err != nil {
		return nil, err
	}
	return httpsAuthConfig(g.origin.Host, g.origin.Path, g.origin.URL, "oauth2", g.Token), nil
}

func (g *GitLabToken) ready(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.setup(ctx)
}

// gitlabAPIError is a non-2xx answer from the GitLab API.
type gitlabAPIError struct {
	Path    string
	Status  int
	Message string
}

func (e *gitlabAPIError) Error() string {
	return fmt.Sprintf("GitLab API GET %s: %d %s", e.Path, e.Status, e.Message)
}

func (g *GitLabToken) get(ctx context.Context, apiPath string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.API+apiPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", g.Token)
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("GitLab API GET %s: %w", apiPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Message any    `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error
		if e.Message != nil {
			msg = fmt.Sprint(e.Message)
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &gitlabAPIError{Path: apiPath, Status: resp.StatusCode, Message: msg}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("GitLab API GET %s: parse the answer: %w", apiPath, err)
	}
	return nil
}

func statusIs(err error, status int) bool {
	apiErr, ok := errors.AsType[*gitlabAPIError](err)
	return ok && apiErr.Status == status
}

// setup finds the token's user and checks it can reach the repository. Failures are not cached.
func (g *GitLabToken) setup(ctx context.Context) error {
	if g.bot.Login != "" {
		return nil
	}
	origin, err := platform.ReadOrigin(ctx, g.Exec, g.Dir)
	if err != nil {
		return err
	}
	if g.API == "" {
		g.API = "https://" + origin.Host + "/api/v4"
	}
	var user struct {
		ID          int64  `json:"id"`
		Username    string `json:"username"`
		Name        string `json:"name"`
		Email       string `json:"email"`
		CommitEmail string `json:"commit_email"`
	}
	if err := g.get(ctx, "/user", &user); err != nil {
		if statusIs(err, http.StatusUnauthorized) {
			return fmt.Errorf("GitLab rejected the token for %s: it is wrong, revoked, or expired", origin.Host)
		}
		return err
	}
	var self struct {
		Scopes    []string `json:"scopes"`
		ExpiresAt string   `json:"expires_at"`
	}
	if err := g.get(ctx, "/personal_access_tokens/self", &self); err == nil {
		if !slices.Contains(self.Scopes, "api") {
			return fmt.Errorf("the GitLab token has scopes %s; it needs api (and write_repository to push)", strings.Join(self.Scopes, ", "))
		}
		if day, err := time.Parse(time.DateOnly, self.ExpiresAt); err == nil {
			g.expires = day
		}
	}
	project := "/projects/" + strings.ReplaceAll(url.PathEscape(origin.Path), "/", "%2F")
	var found struct {
		ID int64 `json:"id"`
	}
	if err := g.get(ctx, project, &found); err != nil {
		if statusIs(err, http.StatusNotFound) {
			return fmt.Errorf("GitLab user %s cannot see %s: make it a Developer member of the project, or create the token in it", user.Username, origin.Path)
		}
		return err
	}
	email := cmp.Or(user.CommitEmail, user.Email, fmt.Sprintf("%d-%s@users.noreply.%s", user.ID, user.Username, origin.Host))
	g.origin = origin
	g.bot = Bot{Login: user.Username, Name: cmp.Or(user.Name, user.Username), Email: email}
	return nil
}

// Bot returns the token's user, who commits are authored by.
func (g *GitLabToken) Bot(ctx context.Context) (Bot, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.setup(ctx); err != nil {
		return Bot{}, err
	}
	return g.bot, nil
}

// Login names the token's user, adding a reminder when the token expires soon: GitLab tokens are rotated by hand.
func (g *GitLabToken) Login(ctx context.Context) (string, error) {
	bot, err := g.Bot(ctx)
	if err != nil {
		return "", err
	}
	if g.expires.IsZero() {
		return bot.Login, nil
	}
	left := g.expires.Sub(g.Now())
	if left > expiryWarning {
		return bot.Login, nil
	}
	return fmt.Sprintf("%s (token expires %s, rotate it)", bot.Login, g.expires.Format(time.DateOnly)), nil
}
