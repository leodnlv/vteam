package identity

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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

const appID = 42

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// fakeGitHub answers the endpoints GitHubApp calls and records each request as "METHOD path".
type fakeGitHub struct {
	t       *testing.T
	now     func() time.Time
	mu      sync.Mutex
	calls   []string
	minted  int
	missing bool
}

func (f *fakeGitHub) checkJWT(r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		f.t.Errorf("%s %s: authorization is not a JWT", r.Method, r.URL.Path)
		return
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if err := rsa.VerifyPKCS1v15(&testKey().PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		f.t.Errorf("%s %s: JWT signature: %v", r.Method, r.URL.Path, err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Iat, Exp, Iss int64 }
	if err := json.Unmarshal(payload, &claims); err != nil {
		f.t.Errorf("JWT claims: %v", err)
	}
	now := f.now().Unix()
	if claims.Iss != appID || claims.Iat != now-60 || claims.Exp != now+540 {
		f.t.Errorf("JWT claims = %+v, now %d", claims, now)
	}
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.Method + " " + r.URL.Path {
	case "GET /repos/acme/app/installation":
		f.checkJWT(r)
		if f.missing {
			w.WriteHeader(http.StatusNotFound)
			answer(map[string]string{"message": "Not Found"})
			return
		}
		answer(map[string]int64{"id": 7})
	case "GET /app":
		f.checkJWT(r)
		answer(map[string]string{"slug": "vteam-bot"})
	case "POST /app/installations/7/access_tokens":
		f.checkJWT(r)
		var body struct{ Repositories []string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if diff := cmp.Diff([]string{"app"}, body.Repositories); diff != "" {
			f.t.Errorf("token repositories (-want +got):\n%s", diff)
		}
		f.minted++
		answer(map[string]any{"token": "ghs_" + string(rune('0'+f.minted)), "expires_at": f.now().Add(time.Hour).Format(time.RFC3339)})
	case "GET /users/vteam-bot[bot]":
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ghs_") {
			f.t.Errorf("users lookup authorization = %q", got)
		}
		answer(map[string]int64{"id": 9001})
	default:
		w.WriteHeader(http.StatusNotFound)
		answer(map[string]string{"message": "unexpected request"})
	}
}

func origin(url string) *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
		switch {
		case c.Name == "git" && strings.Join(c.Args, " ") == "remote get-url origin":
			return url + "\n", nil
		case c.Name == "ssh":
			return "hostname github.com\n", nil
		}
		return "", execx.Failure(c, "unexpected")
	}}
}

func newApp(t *testing.T, remote string) (*GitHubApp, *fakeGitHub, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fake := &fakeGitHub{t: t, now: clock}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	app := &GitHubApp{AppID: appID, Key: testKey(), Exec: origin(remote), Dir: "/repo", HTTP: srv.Client(), Now: clock, API: srv.URL}
	return app, fake, &now
}

func TestGitHubAppBot(t *testing.T) {
	app, fake, _ := newApp(t, "git@github.com:acme/app.git")
	bot, err := app.Bot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := Bot{Login: "vteam-bot[bot]", Name: "vteam-bot[bot]", Email: "9001+vteam-bot[bot]@users.noreply.github.com"}
	if bot != want {
		t.Errorf("bot = %+v, want %+v", bot, want)
	}
	if _, err := app.Bot(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{"GET /repos/acme/app/installation", "GET /app", "POST /app/installations/7/access_tokens", "GET /users/vteam-bot[bot]"}
	if diff := cmp.Diff(wantCalls, fake.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
}

func TestGitHubAppTokenRenewal(t *testing.T) {
	app, fake, now := newApp(t, "https://github.com/acme/app.git")
	first, err := app.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(54 * time.Minute)
	if again, _ := app.Token(t.Context()); again != first {
		t.Errorf("token with 6 minutes left = %q, want the cached %q", again, first)
	}
	*now = now.Add(2 * time.Minute)
	renewed, err := app.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if renewed == first || fake.minted != 2 {
		t.Errorf("token with 4 minutes left = %q after %d mints, want a new one", renewed, fake.minted)
	}
}

func TestGitHubAppNotInstalled(t *testing.T) {
	app, fake, _ := newApp(t, "git@github.com:acme/app.git")
	fake.missing = true
	_, err := app.Token(t.Context())
	if err == nil || !strings.Contains(err.Error(), "GitHub App 42 is not installed on acme/app") {
		t.Fatalf("err = %v", err)
	}
	fake.missing = false
	if _, err := app.Token(t.Context()); err != nil {
		t.Fatalf("a failed setup is retried, got %v", err)
	}
}

func TestRunnerEnv(t *testing.T) {
	app, _, _ := newApp(t, "work:acme/app.git")
	inner := &execx.Fake{}
	r := Runner{Inner: inner, Account: app}
	for _, c := range []execx.Cmd{
		{Name: "gh", Args: []string{"pr", "create"}},
		{Name: "git", Args: []string{"push", "--force-with-lease=refs/heads/b:", "origin", "HEAD:refs/heads/b"}},
		{Name: "git", Args: []string{"commit", "-m", "s", "-m", "b"}},
		{Name: "git", Args: []string{"fetch", "origin", "main"}},
		{Name: "aven", Args: []string{"list"}},
	} {
		if _, err := r.Run(t.Context(), c); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_1"))
	want := [][]string{
		{"GH_TOKEN=ghs_1", "GH_ENTERPRISE_TOKEN=ghs_1"},
		{
			"GIT_CONFIG_COUNT=4", "GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=",
			"GIT_CONFIG_KEY_1=credential.https://github.com.helper", "GIT_CONFIG_VALUE_1=",
			"GIT_CONFIG_KEY_2=url.https://github.com/acme/app.git.insteadOf", "GIT_CONFIG_VALUE_2=work:acme/app.git",
			"GIT_CONFIG_KEY_3=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_3=AUTHORIZATION: basic " + basic,
		},
		{
			"GIT_AUTHOR_NAME=vteam-bot[bot]", "GIT_AUTHOR_EMAIL=9001+vteam-bot[bot]@users.noreply.github.com",
			"GIT_COMMITTER_NAME=vteam-bot[bot]", "GIT_COMMITTER_EMAIL=9001+vteam-bot[bot]@users.noreply.github.com",
		},
		nil,
		nil,
	}
	calls := inner.Calls()
	for i, c := range calls {
		if diff := cmp.Diff(want[i], c.Env); diff != "" {
			t.Errorf("%s env (-want +got):\n%s", c, diff)
		}
		if strings.Contains(c.String(), "ghs_") {
			t.Errorf("token in the command line: %s", c)
		}
	}
}

func TestRunnerReportsSetupFailure(t *testing.T) {
	app, fake, _ := newApp(t, "git@github.com:acme/app.git")
	fake.missing = true
	inner := &execx.Fake{}
	_, err := Runner{Inner: inner, Account: app}.Run(t.Context(), execx.Cmd{Name: "gh", Args: []string{"pr", "list"}})
	if err == nil || !strings.Contains(err.Error(), "gh pr list: act as the GitHub App: GitHub App 42 is not installed") {
		t.Fatalf("err = %v", err)
	}
	if len(inner.Calls()) != 0 {
		t.Error("gh ran as the user after the app failed")
	}
}

func TestNewGitHubAppReadsKeys(t *testing.T) {
	dir := t.TempDir()
	pkcs8, err := x509.MarshalPKCS8PrivateKey(testKey())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, typ string, der []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("pkcs1.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(testKey()))
	write("pkcs8.pem", "PRIVATE KEY", pkcs8)
	if err := os.WriteFile(filepath.Join(dir, "junk.pem"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, wantErr := range map[string]string{
		"pkcs1.pem":                     "",
		filepath.Join(dir, "pkcs8.pem"): "",
		"junk.pem":                      "is not a PEM file",
		"missing.pem":                   "read the GitHub App private key",
	} {
		app, err := NewGitHubApp(config.GitHubApp{AppID: appID, PrivateKey: name}, dir, execx.OS{})
		switch {
		case wantErr == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case wantErr == "" && !app.Key.Equal(testKey()):
			t.Errorf("%s: wrong key", name)
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Errorf("%s: err = %v, want %q", name, err, wantErr)
		}
	}
}
