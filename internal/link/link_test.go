package link_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authn"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/link"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	webClient = "zoekt-mcp-link"
	webSecret = "web-client-secret" //nolint:gosec // A test value, not a credential.
	cookie    = "zoekt_mcp_link"
)

var alice = tools.Caller{Subject: authtest.ValidSubject, Email: authtest.ValidEmail}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

type harness struct {
	iss   *authtest.Issuer
	gh    *githubtest.Server
	store string
	link  *link.Link
	base  string
	logs  *lockedBuffer
}

func newLink(
	t *testing.T,
	publicURL string,
	iss *authtest.Issuer,
	gh *githubtest.Server,
	store string,
	logger *slog.Logger,
) *link.Link {
	t.Helper()

	auth := config.Authentication{
		OIDC: &config.OIDC{Issuer: iss.URL, Audience: "zoekt-mcp", AllowedDomains: []string{authtest.AllowedDomain}},
	}

	p, err := authn.NewProvider(auth, webClient, []byte(webSecret), &http.Client{Timeout: 5 * time.Second}, logger)
	if err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(t.TempDir(), "github-client-secret")

	err = os.WriteFile(secret, []byte(githubtest.ClientSecret), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ua, err := github.NewUserAuth(
		&config.GitHub{APIURL: gh.URL, Identity: config.GitHubIdentity{Link: &config.IdentityLink{
			GitHub: config.LinkGitHub{
				ClientID:     githubtest.ClientID,
				ClientSecret: config.SecretRef{File: secret},
				WebURL:       gh.URL,
			},
		}}},
		nil,
		logger,
	)
	if err != nil {
		t.Fatal(err)
	}

	s, err := link.NewFileStore(store)
	if err != nil {
		t.Fatal(err)
	}

	return link.New(publicURL, p, ua, s, logger)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		iss:   authtest.ServeIssuer(t),
		gh:    githubtest.Serve(t, 100),
		store: filepath.Join(t.TempDir(), "github-links.json"),
		logs:  &lockedBuffer{},
	}
	h.iss.RegisterClient(webClient, webSecret)
	h.gh.SignIn(githubtest.User{ID: 101, Login: "alice-gh"})

	ts := httptest.NewUnstartedServer(nil)
	h.base = "http://" + ts.Listener.Addr().String()
	h.link = newLink(
		t,
		h.base,
		h.iss,
		h.gh,
		h.store,
		slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	)
	mux := http.NewServeMux()
	h.link.Mount(mux)
	ts.Config.Handler = mux
	ts.Start()
	t.Cleanup(ts.Close)

	return h
}

type browser struct {
	t      *testing.T
	hc     *http.Client
	visits []string
}

func newBrowser(t *testing.T) *browser {
	t.Helper()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	return &browser{
		t: t,
		hc: &http.Client{
			Jar:           jar,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type page struct {
	status int
	body   string
	header http.Header
}

func (b *browser) get(raw string, extra ...*http.Cookie) (page, string) {
	b.t.Helper()

	req, err := http.NewRequestWithContext(b.t.Context(), http.MethodGet, raw, http.NoBody)
	if err != nil {
		b.t.Fatal(err)
	}

	for _, c := range extra {
		req.AddCookie(c)
	}

	b.visits = append(b.visits, raw)

	resp, err := b.hc.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	next := ""

	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther {
		loc, err := resp.Location()
		if err != nil {
			b.t.Fatal(err)
		}

		next = loc.String()
	}

	return page{status: resp.StatusCode, body: string(body), header: resp.Header}, next
}

func (b *browser) follow(raw string, tamper func(*url.URL), stop func(*url.URL) bool) (page, string) {
	b.t.Helper()

	for range 10 {
		u, err := url.Parse(raw)
		if err != nil {
			b.t.Fatal(err)
		}

		if tamper != nil {
			tamper(u)
		}

		p, next := b.get(u.String())
		if next == "" {
			return p, ""
		}

		if n, _ := url.Parse(next); stop != nil && stop(n) {
			return p, next
		}

		raw = next
	}

	b.t.Fatal("more than ten redirects")

	return page{}, ""
}

func (b *browser) cookie(base string) *http.Cookie {
	u, _ := url.Parse(base + "/link")
	for _, c := range b.hc.Jar.Cookies(u) {
		if c.Name == cookie {
			return c
		}
	}

	return nil
}

func at(path string) func(*url.URL) bool { return func(u *url.URL) bool { return u.Path == path } }

func (h *harness) lookup(t *testing.T, c tools.Caller) (github.UserID, error) {
	t.Helper()

	return h.link.User(t.Context(), c)
}

func (h *harness) checkClean(t *testing.T, what, text string, b *browser) {
	t.Helper()

	secrets := append(append(h.iss.Issued(), h.gh.Issued()...), webSecret, githubtest.ClientSecret)

	for _, visit := range b.visits {
		u, _ := url.Parse(visit)
		for _, k := range []string{"state", "code", "nonce", "code_challenge"} {
			if v := u.Query().Get(k); v != "" {
				secrets = append(secrets, v)
			}
		}
	}

	if c := b.cookie(h.base); c != nil {
		secrets = append(secrets, c.Value)
	}

	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Errorf("%s holds the secret %q:\n%s", what, s, text)
		}
	}
}

func TestLinkHappyPath(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	_, err := h.lookup(t, alice)
	if !errors.Is(err, github.ErrUnlinked) {
		t.Fatalf("before linking: %v, want ErrUnlinked", err)
	}

	b := newBrowser(t)

	start, next := b.get(h.base + "/link")
	if start.status != http.StatusFound || !strings.HasPrefix(next, h.iss.URL+"/authorize?") {
		t.Fatalf("GET /link: %d to %q, want a redirect to the issuer", start.status, next)
	}

	set := start.header.Get("Set-Cookie")
	for _, want := range []string{cookie + "=", "Path=/link", "HttpOnly", "SameSite=Lax", "Max-Age=600"} {
		if !strings.Contains(set, want) {
			t.Errorf("Set-Cookie %q lacks %s", set, want)
		}
	}

	if strings.Contains(set, "Secure") {
		t.Errorf("Set-Cookie %q is Secure on an http publicURL, which a browser would not send back", set)
	}

	done, _ := b.follow(next, nil, nil)
	if done.status != http.StatusOK || !strings.Contains(done.body, authtest.ValidEmail) ||
		!strings.Contains(done.body, "alice-gh") {
		t.Fatalf("the last page: %d %s, want 200 naming the email and the GitHub login", done.status, done.body)
	}

	for _, header := range []string{"Cache-Control", "Referrer-Policy", "Content-Security-Policy"} {
		if done.header.Get(header) == "" {
			t.Errorf("the last page has no %s", header)
		}
	}

	u, err := h.lookup(t, alice)
	if err != nil || u != 101 {
		t.Errorf("after linking: %d, %v, want 101", u, err)
	}

	if n := h.gh.UserTokens(); n != 0 {
		t.Errorf("%d GitHub user tokens are live, want the one the link used revoked", n)
	}

	stored, err := os.ReadFile(h.store)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{h.iss.URL, authtest.ValidSubject, `"githubID": 101`, "alice-gh"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("the store lacks %s:\n%s", want, stored)
		}
	}

	h.checkClean(t, "the store", string(stored), b)
	h.checkClean(t, "the page", done.body, b)
	h.checkClean(t, "the log", h.logs.String(), b)

	if b.cookie(h.base) != nil {
		t.Error("the session cookie outlived the link")
	}
}

func TestLinkSecureCookieOnHTTPS(t *testing.T) {
	t.Parallel()
	iss := authtest.ServeIssuer(t)
	iss.RegisterClient(webClient, webSecret)
	l := newLink(
		t,
		"https://zoekt-mcp.example.com",
		iss,
		githubtest.Serve(t, 100),
		filepath.Join(t.TempDir(), "s.json"),
		slog.New(slog.DiscardHandler),
	)
	mux := http.NewServeMux()
	l.Mount(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/link", http.NoBody))
	// The __Host- prefix keeps a sibling subdomain or a network attacker on
	// http from planting a session of their own in the victim's browser.
	set := rec.Header().Get("Set-Cookie")
	for _, want := range []string{"__Host-" + cookie + "=", "Path=/;", "Secure", "HttpOnly", "SameSite=Lax"} {
		if rec.Code != http.StatusFound || !strings.Contains(set+";", want) {
			t.Errorf("GET /link on https: %d, Set-Cookie %q, want %s", rec.Code, set, want)
		}
	}

	if strings.Contains(set, "Domain=") {
		t.Errorf("Set-Cookie %q names a Domain, which __Host- forbids", set)
	}

	if loc := rec.Header().
		Get("Location"); !strings.Contains(
		loc,
		url.QueryEscape("https://zoekt-mcp.example.com/link/callback/oidc"),
	) {
		t.Errorf("Location %q, want the publicURL's callback as redirect_uri", loc)
	}
}

func (h *harness) refused(t *testing.T, b *browser, p page, status int) {
	t.Helper()

	if p.status != status {
		t.Errorf("status %d, want %d:\n%s", p.status, status, p.body)
	}

	_, err := h.lookup(t, alice)
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("after a refused link alice is %v, want ErrUnlinked", err)
	}

	if b.cookie(h.base) != nil {
		t.Error("a refused link left its session cookie")
	}

	h.checkClean(t, "the error page", p.body, b)
	h.checkClean(t, "the log", h.logs.String(), b)
}

func TestLinkRefusals(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		setup  func(h *harness)
		tamper func(*url.URL)
		status int
	}{
		{name: "wrong nonce", setup: func(h *harness) { h.iss.TamperIDToken(func(c jwt.MapClaims) { c["nonce"] = "other" }) }, status: http.StatusBadGateway},
		{name: "wrong audience", setup: func(h *harness) { h.iss.TamperIDToken(func(c jwt.MapClaims) { c["aud"] = "zoekt-mcp" }) }, status: http.StatusBadGateway},
		{name: "unverified email", setup: func(h *harness) { h.iss.TamperIDToken(func(c jwt.MapClaims) { c["email_verified"] = false }) }, status: http.StatusBadGateway},
		{name: "disallowed domain", setup: func(h *harness) {
			h.iss.SignIn(authtest.SignedIn{Subject: authtest.ValidSubject, Email: "alice@other.example"})
		}, status: http.StatusBadGateway},
		{name: "PKCE verifier mismatch at the issuer", tamper: func(u *url.URL) {
			if u.Path == "/authorize" {
				q := u.Query()
				q.Set("code_challenge", "attacker-challenge-0123456789-0123456789-01")
				u.RawQuery = q.Encode()
			}
		}, status: http.StatusBadGateway},
		{name: "PKCE verifier mismatch at GitHub", tamper: func(u *url.URL) {
			if u.Path == "/login/oauth/authorize" {
				q := u.Query()
				q.Set("code_challenge", "attacker-challenge-0123456789-0123456789-01")
				u.RawQuery = q.Encode()
			}
		}, status: http.StatusBadGateway},
		{name: "state changed on the way back from the issuer", tamper: func(u *url.URL) {
			if u.Path == "/link/callback/oidc" {
				q := u.Query()
				q.Set("state", "forged")
				u.RawQuery = q.Encode()
			}
		}, status: http.StatusBadRequest},
		{name: "the person refused at the issuer", tamper: func(u *url.URL) {
			if u.Path == "/link/callback/oidc" {
				q := u.Query()
				q.Del("code")
				q.Set("error", "access_denied")
				u.RawQuery = q.Encode()
			}
		}, status: http.StatusBadRequest},
		{name: "GitHub's /user fails", setup: func(h *harness) {
			h.gh.Fail("/user", githubtest.Fault{Status: http.StatusInternalServerError})
		}, status: http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			if tt.setup != nil {
				tt.setup(h)
			}

			b := newBrowser(t)
			p, _ := b.follow(h.base+"/link", tt.tamper, nil)
			h.refused(t, b, p, tt.status)

			if n := h.gh.UserTokens(); n != 0 {
				t.Errorf("%d GitHub user tokens are live", n)
			}
		})
	}
}

func TestLinkNeedsTheSessionCookie(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	b := newBrowser(t)
	_, callback := b.follow(h.base+"/link", nil, at("/link/callback/oidc"))
	cookieless := newBrowser(t)
	p, _ := cookieless.get(callback)
	h.refused(t, cookieless, p, http.StatusBadRequest)

	if !strings.Contains(p.body, h.base+"/link") {
		t.Errorf("the error page %q does not say where to start over", p.body)
	}
}

func TestLinkStateOfAnotherSession(t *testing.T) {
	t.Parallel()

	for _, step := range []string{"/link/callback/oidc", "/link/callback/github"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			attacker := newBrowser(t)
			_, lure := attacker.follow(h.base+"/link", nil, at(step))
			victim := newBrowser(t)
			victim.follow(h.base+"/link", nil, at(step))
			p, _ := victim.get(lure)
			h.refused(t, victim, p, http.StatusBadRequest)
		})
	}
}

func TestLinkCallbackReplay(t *testing.T) {
	t.Parallel()

	for _, step := range []string{"/link/callback/oidc", "/link/callback/github"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			b := newBrowser(t)
			_, callback := b.follow(h.base+"/link", nil, at(step))

			session := b.cookie(h.base)
			if p, _ := b.follow(callback, nil, nil); p.status != http.StatusOK {
				t.Fatalf("the link: %d %s", p.status, p.body)
			}

			p, _ := b.get(callback, session)
			if p.status != http.StatusBadRequest {
				t.Errorf("a replayed %s: %d, want 400:\n%s", step, p.status, p.body)
			}

			h.checkClean(t, "the error page", p.body, b)
		})
	}
}

func TestLinkSessionExpires(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	now := time.Now()

	link.SetClock(h.link, func() time.Time { return now })

	b := newBrowser(t)
	_, callback := b.follow(h.base+"/link", nil, at("/link/callback/oidc"))
	session := b.cookie(h.base)
	now = now.Add(11 * time.Minute)
	p, _ := b.get(callback, session)
	h.refused(t, b, p, http.StatusBadRequest)
}

func TestLinkRefusesAGitHubAccountOfAnotherCaller(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if p, _ := newBrowser(t).follow(h.base+"/link", nil, nil); p.status != http.StatusOK {
		t.Fatalf("alice: %d %s", p.status, p.body)
	}

	bob := tools.Caller{Subject: "bob-subject", Email: "bob@example.com"}
	h.iss.SignIn(authtest.SignedIn{Subject: bob.Subject, Email: bob.Email})

	b := newBrowser(t)

	p, _ := b.follow(h.base+"/link", nil, nil)
	if p.status != http.StatusConflict || !strings.Contains(p.body, "operator") {
		t.Errorf("bob claiming alice's GitHub account: %d %s, want 409 that says to ask the operator", p.status, p.body)
	}

	_, err := h.lookup(t, bob)
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("bob: %v, want ErrUnlinked", err)
	}

	u, err := h.lookup(t, alice)
	if err != nil || u != 101 {
		t.Errorf("alice after bob's attempt: %d, %v, want 101", u, err)
	}

	h.checkClean(t, "the error page", p.body, b)
}

func TestLinkAgainReplacesTheBinding(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	newBrowser(t).follow(h.base+"/link", nil, nil)
	h.gh.SignIn(githubtest.User{ID: 102, Login: "alice-work"})

	if p, _ := newBrowser(
		t,
	).follow(h.base+"/link", nil, nil); p.status != http.StatusOK ||
		!strings.Contains(p.body, "alice-work") {
		t.Fatalf("re-link: %d %s", p.status, p.body)
	}

	u, err := h.lookup(t, alice)
	if err != nil || u != 102 {
		t.Errorf("after re-linking: %d, %v, want 102", u, err)
	}
}

func TestLinkKeysOnTheSubjectNotTheEmail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	newBrowser(t).follow(h.base+"/link", nil, nil)

	successor := tools.Caller{Subject: "successor-subject", Email: authtest.ValidEmail}

	u, err := h.lookup(t, successor)
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("a new holder of alice's email: %d, %v, want ErrUnlinked", u, err)
	}
}

// An attacker who plants a cookie of the same name with a longer path makes
// the browser send it first. Two cookies of the name are refused.
func TestLinkRefusesTwoSessionCookies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	attacker := newBrowser(t)
	_, lure := attacker.follow(h.base+"/link", nil, at("/link/callback/github"))
	planted := attacker.cookie(h.base)
	victim := newBrowser(t)
	victim.follow(h.base+"/link", nil, at("/link/callback/github"))
	p, _ := victim.get(
		lure,
		//nolint:gosec // The planted cookie a request carries, not one the server sets.
		&http.Cookie{Name: cookie, Value: planted.Value},
	)
	h.refused(t, victim, p, http.StatusBadRequest)
}

// Sessions that wait for GitHub follow a real sign-in, so a flood of
// GET /link must not crowd them out.
func TestLinkBudgetsStartsApart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	link.SetMaxSessions(h.link, 1)

	signedIn := newBrowser(t)
	signedIn.follow(h.base+"/link", nil, at("/link/callback/github"))

	if p, _ := newBrowser(t).get(h.base + "/link"); p.status != http.StatusFound {
		t.Errorf("GET /link while one session waits for GitHub: %d, want a start", p.status)
	}
}

func TestLinkBoundsSessions(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	link.SetMaxSessions(h.link, 2)

	for range 2 {
		if p, _ := newBrowser(t).get(h.base + "/link"); p.status != http.StatusFound {
			t.Fatalf("GET /link under the bound: %d", p.status)
		}
	}

	if p, _ := newBrowser(t).get(h.base + "/link"); p.status != http.StatusServiceUnavailable {
		t.Errorf("GET /link over the bound: %d, want 503", p.status)
	}
}
