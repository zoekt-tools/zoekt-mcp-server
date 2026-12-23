// Package link binds a caller's identity to a GitHub account that the
// caller proves, in one browser session, that they control.
//
// Sessions live in memory, so the link pages need a single instance or
// sticky sessions.
package link

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"html/template"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authn"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	startPath  = "/link"
	oidcPath   = "/link/callback/oidc"
	githubPath = "/link/callback/github"
	cookieName = "zoekt_mcp_link"
	// hostPrefix makes a browser refuse the cookie from any origin but this
	// one over https, so no sibling subdomain or network attacker can plant
	// a session of their own. It requires Path=/ and Secure.
	hostPrefix   = "__Host-"
	sessionTTL   = 10 * time.Minute
	defaultLimit = 10000
	randomBytes  = 32
)

// Link serves browser sign-in flows and resolves stored GitHub account bindings.
type Link struct {
	start   string
	oidcURI string
	ghURI   string
	secure  bool
	// cookieName and cookiePath are __Host- and / on https, and the plain
	// name on /link on a loopback http publicURL.
	cookieName string
	cookiePath string
	provider   *authn.Provider
	github     *github.UserAuth
	store      Store
	logger     *slog.Logger
	now        func() time.Time

	mu       sync.Mutex
	sessions map[string]session
	limit    int
}

// New configures the link URLs, identity providers, store, and in-memory sessions.
func New(publicURL string, p *authn.Provider, gh *github.UserAuth, store Store, logger *slog.Logger) *Link {
	origin := strings.TrimSuffix(publicURL, "/")
	secure := strings.HasPrefix(origin, "https://")

	name, path := cookieName, startPath
	if secure {
		name, path = hostPrefix+cookieName, "/"
	}

	return &Link{
		cookieName: name,
		cookiePath: path,
		start:      origin + startPath,
		oidcURI:    origin + oidcPath,
		ghURI:      origin + githubPath,
		secure:     secure,
		provider:   p,
		github:     gh,
		store:      store,
		logger:     logger,
		now:        time.Now,
		sessions:   map[string]session{},
		limit:      defaultLimit,
	}
}

// URL returns the browser address used to start account linking.
func (l *Link) URL() string { return l.start }

// User never keys on the email, so a reused email inherits nothing.
func (l *Link) User(ctx context.Context, c tools.Caller) (github.UserID, error) {
	b, ok, err := l.store.Lookup(ctx, l.provider.Issuer(), c.Subject)
	switch {
	case err != nil:
		return 0, err
	case !ok:
		return 0, github.ErrUnlinked
	}

	return b.GitHubID, nil
}

// Mount registers the sign-in page and OAuth callbacks.
func (l *Link) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET "+startPath, l.begin)
	mux.HandleFunc("GET "+oidcPath, l.signedIn)
	mux.HandleFunc("GET "+githubPath, l.authorized)
}

// Each callback takes its session out of the map before it checks
// anything, so a session serves one callback at most, whether that callback
// succeeds or not.
type session struct {
	expires time.Time
	step    step
}

// step is exactly one of signingIn and authorizing.
type step interface{ expected() string }

type signingIn struct {
	state, verifier, nonce string
}

type authorizing struct {
	state, verifier string
	caller          tools.Caller
}

func (s signingIn) expected() string   { return s.state }
func (s authorizing) expected() string { return s.state }

type failure int

const (
	failNoSession failure = iota
	failRefused
	failSignIn
	failGitHub
	failTaken
	failStore
	failBusy
	failProvider
)

// details returns the HTTP status, the logged reason, and the page message.
// The message is fixed text and never echoes the request.
func (f failure) details() (int, string, string) {
	switch f {
	case failNoSession:
		return http.StatusBadRequest, "no session or wrong state",
			"This link attempt has expired, was already used, or was started in another browser."
	case failRefused:
		return http.StatusBadRequest, "sign-in refused", "Sign-in was canceled or refused."
	case failSignIn:
		return http.StatusBadGateway, "identity provider sign-in failed", "Signing in to your identity provider did not work."
	case failGitHub:
		return http.StatusBadGateway, "github authorization failed", "Authorizing GitHub did not work."
	case failTaken:
		return http.StatusConflict, "github account taken",
			"This GitHub account is already linked to someone else. Ask the operator of this server for help."
	case failStore:
		return http.StatusInternalServerError, "store failed", "The link could not be saved."
	case failBusy:
		return http.StatusServiceUnavailable, "too many sessions", "Too many links are in progress."
	default:
		return http.StatusBadGateway, "identity provider unavailable", "Your identity provider could not be reached."
	}
}

func (l *Link) begin(w http.ResponseWriter, r *http.Request) {
	headers(w)

	for _, id := range l.sessionIDs(r) {
		l.take(id)
	}

	step := signingIn{state: random(), verifier: random(), nonce: random()}

	target, err := l.provider.AuthCodeURL(r.Context(), l.oidcURI, step.state, step.nonce, challenge(step.verifier))
	if err != nil {
		l.fail(w, r, failProvider, err)

		return
	}

	if !l.open(w, step) {
		l.fail(w, r, failBusy, nil)

		return
	}

	http.Redirect(w, r, target, http.StatusFound)
}

func (l *Link) signedIn(w http.ResponseWriter, r *http.Request) {
	headers(w)

	step, ok := callback[signingIn](l, r)
	if !ok {
		l.fail(w, r, failNoSession, nil)

		return
	}

	code, refused := codeOf(r)
	if refused {
		l.fail(w, r, failRefused, nil)

		return
	}

	caller, err := l.provider.Exchange(r.Context(), code, step.verifier, l.oidcURI, step.nonce)
	if err != nil {
		l.fail(w, r, failSignIn, err)

		return
	}

	next := authorizing{state: random(), verifier: random(), caller: caller}
	if !l.open(w, next) {
		l.fail(w, r, failBusy, nil)

		return
	}

	http.Redirect(w, r, l.github.AuthorizeURL(l.ghURI, next.state, challenge(next.verifier)), http.StatusFound)
}

func (l *Link) authorized(w http.ResponseWriter, r *http.Request) {
	headers(w)

	step, ok := callback[authorizing](l, r)
	if !ok {
		l.fail(w, r, failNoSession, nil)

		return
	}

	code, refused := codeOf(r)
	if refused {
		l.fail(w, r, failRefused, nil)

		return
	}

	account, err := l.github.Identify(r.Context(), code, step.verifier, l.ghURI)
	if err != nil {
		l.fail(w, r, failGitHub, err)

		return
	}

	b := Binding{
		Issuer: l.provider.Issuer(), Subject: step.caller.Subject, GitHubID: account.ID,
		Login: account.Login, Email: step.caller.Email, Linked: l.now().UTC(),
	}
	switch err := l.store.Bind(r.Context(), b); {
	case errors.Is(err, ErrTaken):
		l.fail(w, r, failTaken, nil, slog.String("caller_subject", b.Subject), slog.Int64("github_user", int64(b.GitHubID)))

		return
	case err != nil:
		l.fail(w, r, failStore, err)

		return
	}

	l.end(w, r)
	l.logger.InfoContext(r.Context(), "github linked", "caller_subject", b.Subject, "github_user", int64(b.GitHubID))
	render(w, http.StatusOK, view{Title: "Linked", Email: b.Email, Login: b.Login})
}

// callback refuses a request that carries two session cookies, because a
// planted cookie with a longer path would be the one the browser sends
// first.
func callback[S step](l *Link, r *http.Request) (S, bool) {
	var zero S

	ids := l.sessionIDs(r)
	if len(ids) != 1 {
		return zero, false
	}

	st, ok := l.take(ids[0]).(S)

	got := r.URL.Query().Get("state")
	if !ok || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(st.expected())) != 1 {
		return zero, false
	}

	return st, true
}

func (l *Link) sessionIDs(r *http.Request) []string {
	var ids []string

	for _, c := range r.Cookies() {
		if c.Name == l.cookieName {
			ids = append(ids, c.Value)
		}
	}

	return ids
}

func codeOf(r *http.Request) (string, bool) {
	q := r.URL.Query()
	code := q.Get("code")

	return code, q.Has("error") || code == ""
}

// open makes a new session ID for every step, so an ID that leaked before
// sign-in never reaches the step after it.
// Sessions that wait for GitHub follow a real sign-in, so they count
// against their own limit, and a flood of GET /link cannot crowd them out.
func (l *Link) open(w http.ResponseWriter, st step) bool {
	id := random()
	now := l.now()
	_, starting := st.(signingIn)

	l.mu.Lock()
	maps.DeleteFunc(l.sessions, func(_ string, s session) bool { return !now.Before(s.expires) })

	n := 0

	for _, s := range l.sessions {
		if _, ok := s.step.(signingIn); ok == starting {
			n++
		}
	}

	full := n >= l.limit
	if !full {
		l.sessions[id] = session{expires: now.Add(sessionTTL), step: st}
	}
	l.mu.Unlock()

	if full {
		return false
	}

	http.SetCookie(w, l.cookie(id, int(sessionTTL.Seconds())))

	return true
}

func (l *Link) take(id string) step {
	l.mu.Lock()
	defer l.mu.Unlock()

	s, ok := l.sessions[id]
	delete(l.sessions, id)

	if !ok || !l.now().Before(s.expires) {
		return nil
	}

	return s.step
}

func (l *Link) fail(w http.ResponseWriter, r *http.Request, f failure, err error, attrs ...slog.Attr) {
	l.end(w, r)

	status, reason, message := f.details()

	attrs = append(attrs, slog.String("step", r.URL.Path), slog.String("reason", reason))
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}

	l.logger.LogAttrs(r.Context(), slog.LevelWarn, "github link failed", attrs...)
	render(w, status, view{Title: "Not linked", Message: message, Start: l.start})
}

func (l *Link) end(w http.ResponseWriter, r *http.Request) {
	for _, id := range l.sessionIDs(r) {
		l.take(id)
	}

	http.SetCookie(w, l.cookie("", -1))
}

// cookie is Lax, so that the provider's and GitHub's redirects back, which
// are top-level navigations from another site, carry it.
func (l *Link) cookie(value string, maxAge int) *http.Cookie {
	//nolint:gosec // Secure exactly when publicURL is https. Validation allows http only on a loopback
	// listener, where a browser would drop a Secure cookie.
	return &http.Cookie{
		Name:     l.cookieName,
		Value:    value,
		Path:     l.cookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   l.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

func headers(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
}

type view struct {
	Title   string
	Message string
	Start   string
	Email   string
	Login   string
}

//nolint:gochecknoglobals // Parsed once at startup so a template error fails fast instead of per request.
var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>{{.Title}}</title>
<h1>{{.Title}}</h1>
{{if .Login}}<p>{{.Email}} is now linked to the GitHub account {{.Login}}. Code search shows you the indexed
repositories that {{.Login}} can read on GitHub. You can close this page.</p>
<p>If {{.Login}} is not your account, link again with the right one.</p>
{{else}}<p>{{.Message}}</p>
<p>To try again, open <a href="{{.Start}}">{{.Start}}</a>.</p>
{{end}}</html>
`))

func render(w http.ResponseWriter, status int, v view) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, v)
}

// random is 32 bytes, which encode to 43 characters, the shortest code
// verifier that RFC 7636 section 4.1 allows.
func random() string {
	b := make([]byte, randomBytes)
	_, _ = rand.Read(b)

	return base64.RawURLEncoding.EncodeToString(b)
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}
