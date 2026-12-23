package github_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
)

const (
	callback = "https://zoekt-mcp.example.com/link/callback/github"
	verifier = "github-verifier-0123456789-0123456789-0123456789"
)

func s256(v string) string {
	sum := sha256.Sum256([]byte(v))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newUserAuth(t *testing.T, gh *githubtest.Server, logs *bytes.Buffer) *github.UserAuth {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "client-secret")

	err := os.WriteFile(secret, []byte(githubtest.ClientSecret+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.GitHub{APIURL: gh.URL, Identity: config.GitHubIdentity{Link: &config.IdentityLink{
		GitHub: config.LinkGitHub{
			ClientID:     githubtest.ClientID,
			ClientSecret: config.SecretRef{File: secret},
			WebURL:       gh.URL,
		},
	}}}

	a, err := github.NewUserAuth(cfg, nil, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}

	return a
}

func authorize(t *testing.T, a *github.UserAuth, challenge string) string {
	t.Helper()

	raw := a.AuthorizeURL(callback, "the-state", challenge)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	back, err := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || err != nil || back.Query().Get("state") != "the-state" {
		t.Fatalf("authorize %s: %d to %q", raw, resp.StatusCode, resp.Header.Get("Location"))
	}

	return back.Query().Get("code")
}

func TestUserAuthAuthorizeURL(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100)

	u, err := url.Parse(newUserAuth(t, gh, &bytes.Buffer{}).AuthorizeURL(callback, "the-state", s256(verifier)))
	if err != nil {
		t.Fatal(err)
	}

	want := url.Values{
		"client_id": {githubtest.ClientID}, "redirect_uri": {callback}, "state": {"the-state"},
		"code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "allow_signup": {"false"},
	}
	if u.Scheme+"://"+u.Host+u.Path != gh.URL+"/login/oauth/authorize" || u.Query().Encode() != want.Encode() {
		t.Errorf("AuthorizeURL = %s, want %s/login/oauth/authorize?%s", u, gh.URL, want.Encode())
	}
}

func TestUserAuthIdentify(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100)
	gh.SignIn(githubtest.User{ID: 101, Login: "alice-gh"})

	var logs bytes.Buffer

	a := newUserAuth(t, gh, &logs)

	got, err := a.Identify(t.Context(), authorize(t, a, s256(verifier)), verifier, callback)
	if err != nil || got != (github.Account{ID: 101, Login: "alice-gh"}) {
		t.Fatalf("Identify = %+v, %v, want alice-gh 101", got, err)
	}

	if n := gh.UserTokens(); n != 0 {
		t.Errorf("%d user tokens are live after Identify, want the one it used revoked", n)
	}

	checkNoSecrets(t, gh, logs.String())
}

func TestUserAuthFailures(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		challenge string
		fail      string
		replay    bool
	}{
		{name: "PKCE verifier mismatch", challenge: s256("attacker-verifier")},
		{name: "replayed code", replay: true},
		{name: "GET /user fails", fail: "/user"},
		{name: "token endpoint down", fail: "/login/oauth/access_token"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gh := githubtest.Serve(t, 100)
			gh.SignIn(githubtest.User{ID: 101, Login: "alice-gh"})

			var logs bytes.Buffer

			a := newUserAuth(t, gh, &logs)

			challenge := s256(verifier)
			if tt.challenge != "" {
				challenge = tt.challenge
			}

			code := authorize(t, a, challenge)

			if tt.fail != "" {
				gh.Fail(tt.fail, githubtest.Fault{Status: http.StatusInternalServerError, Body: `{"message":"boom"}`})
			}

			if tt.replay {
				_, err := a.Identify(t.Context(), code, verifier, callback)
				if err != nil {
					t.Fatalf("first Identify: %v", err)
				}
			}

			got, err := a.Identify(t.Context(), code, verifier, callback)
			if err == nil {
				t.Errorf("Identify = %+v, want an error", got)
			}

			if strings.Contains(err.Error(), code) {
				t.Errorf("the error %q quotes the code", err)
			}

			if n := gh.UserTokens(); n != 0 {
				t.Errorf("%d user tokens are live, want every issued one revoked", n)
			}

			checkNoSecrets(t, gh, logs.String()+err.Error())
		})
	}
}

// A token GitHub would not revoke is still dropped. Failing the link would
// not revoke it either, and would only make the person try again.
func TestUserAuthRevokeFails(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100)
	gh.SignIn(githubtest.User{ID: 101, Login: "alice-gh"})

	var logs bytes.Buffer

	a := newUserAuth(t, gh, &logs)
	code := authorize(t, a, s256(verifier))

	gh.Fail("/applications/", githubtest.Fault{Status: http.StatusInternalServerError, Body: `{"message":"boom"}`})

	got, err := a.Identify(t.Context(), code, verifier, callback)
	if err != nil || got.ID != 101 {
		t.Errorf("Identify = %+v, %v, want alice-gh", got, err)
	}

	if !strings.Contains(logs.String(), "github user token not revoked") {
		t.Errorf("logs = %q, want the failed revocation", logs.String())
	}

	checkNoSecrets(t, gh, logs.String())
}

func checkNoSecrets(t *testing.T, gh *githubtest.Server, text string) {
	t.Helper()

	for _, s := range append(gh.Issued(), githubtest.ClientSecret) {
		if strings.Contains(text, s) {
			t.Errorf("%q holds the secret %q", text, s)
		}
	}
}
