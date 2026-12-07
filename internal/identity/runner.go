package identity

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/leodnlv/vteam/internal/execx"
)

// Account is an identity other than the user's: a GitHub App or a GitLab access token.
type Account interface {
	// Login names the account, for the run log. It also proves the settings work before the agent does any work.
	Login(ctx context.Context) (string, error)
	// Bot is who commits are authored by.
	Bot(ctx context.Context) (Bot, error)
	kind() string
	// cli is the platform CLI the account authenticates, and cliEnv the variables that make it do so.
	cli() string
	cliEnv(ctx context.Context) ([]string, error)
	pushConfig(ctx context.Context) ([]string, error)
}

// Runner runs commands as the account: the platform CLI with its token, git push and ls-remote authenticated with
// it, and git commit and merge authored by its bot. Every other command runs as it would for the user.
type Runner struct {
	Inner   execx.Runner
	Account Account
}

func (r Runner) Run(ctx context.Context, c execx.Cmd) (string, error) {
	env, err := r.env(ctx, c)
	if err != nil {
		return "", fmt.Errorf("%s: act as the %s: %w", c, r.Account.kind(), err)
	}
	c.Env = append(append([]string(nil), c.Env...), env...)
	return r.Inner.Run(ctx, c)
}

func (r Runner) env(ctx context.Context, c execx.Cmd) ([]string, error) {
	if c.Name == r.Account.cli() {
		return r.Account.cliEnv(ctx)
	}
	if c.Name != "git" || len(c.Args) == 0 {
		return nil, nil
	}
	switch c.Args[0] {
	case "push", "ls-remote":
		return r.Account.pushConfig(ctx)
	case "commit", "merge":
		bot, err := r.Account.Bot(ctx)
		if err != nil {
			return nil, err
		}
		return []string{
			"GIT_AUTHOR_NAME=" + bot.Name, "GIT_AUTHOR_EMAIL=" + bot.Email,
			"GIT_COMMITTER_NAME=" + bot.Name, "GIT_COMMITTER_EMAIL=" + bot.Email,
		}, nil
	}
	return nil, nil
}

// httpsAuthConfig is git configuration, passed through GIT_CONFIG_* variables, that sends origin's fetches and pushes
// over HTTPS with basic auth, whatever transport origin uses. Credential helpers are switched off: if the token were
// rejected, a helper would answer with the user's own credentials and the push would go out as the user.
func httpsAuthConfig(host, repoPath, originURL, user, token string) []string {
	httpsURL := "https://" + host + "/" + repoPath + ".git"
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
	return gitConfigEnv(
		"credential.helper", "",
		"credential.https://"+host+".helper", "",
		"url."+httpsURL+".insteadOf", originURL,
		"http.https://"+host+"/.extraheader", "AUTHORIZATION: basic "+basic,
	)
}

func gitConfigEnv(pairs ...string) []string {
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(pairs)/2), "GIT_TERMINAL_PROMPT=0"}
	for i := 0; i < len(pairs); i += 2 {
		n := i / 2
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n, pairs[i]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, pairs[i+1]))
	}
	return env
}
