// Package githubtest fakes the parts of GitHub's REST API that
// repository permissions read: an App's installations and their tokens, an
// org's repositories, base permission and members, and a repository's
// collaborators. It paginates with Link headers and can answer any path with
// a fault, such as a rate limit.
package githubtest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// Token is the read-only token the fake accepts.
	Token = "fake-github-token" //nolint:gosec // A test value, not a credential.
	// AppID identifies the test GitHub App.
	AppID = 4242
	// ClientID identifies the test OAuth client.
	ClientID = "Iv1.fakeclient"
	// ClientSecret is the test OAuth client secret.
	ClientSecret = "fake-client-secret" //nolint:gosec // A test value, not a credential.
)

// User identifies an account returned by the test GitHub API.
type User struct {
	ID    int64
	Login string
}

// Collaborator specifies repository access for a test user.
type Collaborator struct {
	User

	Pull bool
	// Role is what GitHub sends as role_name. Only Pull decides read access.
	Role string
}

// Repo describes a test repository and its collaborators.
type Repo struct {
	// Name is the repository name without the org, as GitHub spells it.
	Name          string
	Created       time.Time
	Collaborators []Collaborator
}

// Org describes a test organization, its members, and its repositories.
type Org struct {
	Login string
	// Base is default_repository_permission. Empty leaves the field out, and
	// "null" sends JSON null.
	Base    string
	Members []User
	Repos   []Repo
}

// Fault replaces an API response with the supplied status, headers, and body.
type Fault struct {
	Status int
	Header http.Header
	Body   string
}

// RateLimited is the primary rate limit as GitHub answers it.
func RateLimited() Fault {
	return Fault{
		Status: http.StatusForbidden,
		Header: http.Header{"X-Ratelimit-Remaining": {"0"}},
		Body:   `{"message":"API rate limit exceeded"}`,
	}
}

// SecondaryRateLimited is GitHub's secondary rate limit.
func SecondaryRateLimited() Fault {
	return Fault{
		Status: http.StatusForbidden,
		Header: http.Header{"Retry-After": {"60"}},
		Body:   `{"message":"You have exceeded a secondary rate limit."}`,
	}
}

// Server serves test GitHub API and OAuth responses and records requests.
type Server struct {
	URL string
	// AppKey is the PEM of the App's private key.
	AppKey []byte

	key      *rsa.PrivateKey
	pageSize int

	mu         sync.Mutex
	orgs       map[string]Org
	faults     map[string]Fault
	tokens     map[string]installationToken
	requests   []string
	signedIn   User
	codes      map[string]userCode
	userTokens map[string]User
	issued     []string
}

type userCode struct {
	user                   User
	redirectURI, challenge string
	expires                time.Time
}

type installationToken struct {
	org     string
	expires time.Time
}

// Serve starts a fake that answers at most pageSize items per page.
func Serve(tb testing.TB, pageSize int, orgs ...Org) *Server {
	tb.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		tb.Fatal(err)
	}

	s := &Server{
		AppKey:     pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		key:        key,
		pageSize:   pageSize,
		faults:     map[string]Fault{},
		tokens:     map[string]installationToken{},
		codes:      map[string]userCode{},
		userTokens: map[string]User{},
	}
	s.SetOrgs(orgs...)
	ts := httptest.NewServer(s)
	tb.Cleanup(ts.Close)
	s.URL = ts.URL

	return s
}

// SetOrgs replaces every org.
func (s *Server) SetOrgs(orgs ...Org) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.orgs = map[string]Org{}
	for _, o := range orgs {
		s.orgs[strings.ToLower(o.Login)] = o
	}
}

// Fail answers every request whose path starts with prefix with f. A zero
// Fault removes it.
func (s *Server) Fail(prefix string, f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if f.Status == 0 {
		delete(s.faults, prefix)

		return
	}

	s.faults[prefix] = f
}

// SignIn selects the account returned by subsequent user-authorization flows.
func (s *Server) SignIn(u User) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.signedIn = u
}

// UserTokens returns the number of test user tokens that remain valid.
func (s *Server) UserTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.userTokens)
}

// Issued returns a copy of the test user tokens issued by the server.
func (s *Server) Issued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.issued...)
}

// Requests are the method and request URI of every request so far.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.requests...)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests = append(s.requests, r.Method+" "+r.URL.RequestURI())
	if s.serveFault(w, r) {
		return
	}

	switch r.URL.Path {
	case "/login/oauth/authorize":
		s.authorizeUser(w, r)
	case "/login/oauth/access_token":
		s.userAccessToken(w, r)
	default:
		s.api(w, r)
	}
}

func (s *Server) serveFault(w http.ResponseWriter, r *http.Request) bool {
	for prefix, f := range s.faults {
		if strings.HasPrefix(r.URL.Path, prefix) {
			maps.Copy(w.Header(), f.Header)
			w.WriteHeader(f.Status)
			_, _ = w.Write([]byte(f.Body))

			return true
		}
	}

	return false
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Github-Api-Version") == "" {
		fail(w, http.StatusBadRequest, "X-GitHub-Api-Version is required")

		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet:
		s.apiGet(w, r, parts)
	case r.Method == http.MethodPost && matchPath(parts, "app", "installations", "*", "access_tokens"):
		s.accessToken(w, r, parts[2])
	case r.Method == http.MethodDelete && matchPath(parts, "applications", "*", "token"):
		s.revoke(w, r, parts[1])
	default:
		fail(w, http.StatusNotFound, "Not Found")
	}
}

func (s *Server) apiGet(w http.ResponseWriter, r *http.Request, parts []string) {
	switch {
	case matchPath(parts, "orgs", "*", "installation"):
		s.installation(w, r, parts[1])
	case r.URL.Path == "/installation/repositories":
		s.installationRepositories(w, r)
	case len(parts) >= 2 && parts[0] == "orgs":
		s.org(w, r, parts[1], parts[2:])
	case matchPath(parts, "repos", "*", "*", "collaborators"):
		s.collaborators(w, r, parts[1], parts[2])
	case r.URL.Path == "/user":
		s.user(w, r)
	default:
		fail(w, http.StatusNotFound, "Not Found")
	}
}

// matchPath reports whether parts has the segments of pattern, where *
// matches any segment.
func matchPath(parts []string, pattern ...string) bool {
	if len(parts) != len(pattern) {
		return false
	}

	for i, p := range pattern {
		if p != "*" && p != parts[i] {
			return false
		}
	}

	return true
}

func (s *Server) installationRepositories(w http.ResponseWriter, r *http.Request) {
	org, ok := s.installationOrg(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "Bad credentials")

		return
	}

	repos := s.repos(org)
	if page, ok := s.page(w, r, len(repos)); ok {
		writeJSON(w, map[string]any{"total_count": len(repos), "repositories": repos[page.lo:page.hi]})
	}
}

func (s *Server) user(w http.ResponseWriter, r *http.Request) {
	raw, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

	u, ok := s.userTokens[raw]
	if !ok {
		fail(w, http.StatusUnauthorized, "Bad credentials")

		return
	}

	writeJSON(w, map[string]any{"id": u.ID, "login": u.Login, "type": "User"})
}

func (s *Server) appJWT(r *http.Request) bool {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}

	var claims jwt.RegisteredClaims

	_, err := jwt.ParseWithClaims(
		raw,
		&claims,
		func(*jwt.Token) (any, error) { return &s.key.PublicKey, nil },
		jwt.WithValidMethods(
			[]string{"RS256"},
		),
		jwt.WithIssuer(strconv.Itoa(AppID)),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
	)

	return err == nil && claims.ExpiresAt.Sub(claims.IssuedAt.Time) <= 10*time.Minute
}

func (s *Server) installation(w http.ResponseWriter, r *http.Request, org string) {
	if !s.appJWT(r) {
		fail(w, http.StatusUnauthorized, "A JSON web token could not be decoded")

		return
	}

	if _, ok := s.orgs[strings.ToLower(org)]; !ok {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	writeJSON(w, map[string]any{"id": installationID(org)})
}

func installationID(org string) int64 {
	var id int64 = 7
	for _, c := range strings.ToLower(org) {
		id = id*31 + int64(c)
	}

	return id & 0xffffff
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request, id string) {
	if !s.appJWT(r) {
		fail(w, http.StatusUnauthorized, "A JSON web token could not be decoded")

		return
	}

	for org := range s.orgs {
		if strconv.FormatInt(installationID(org), 10) != id {
			continue
		}

		token := "ghs_" + randomHex(12)
		expires := time.Now().Add(time.Hour)
		s.tokens[token] = installationToken{org: org, expires: expires}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		encodeJSON(w, map[string]any{"token": token, "expires_at": expires.UTC().Format(time.RFC3339)})

		return
	}

	fail(w, http.StatusNotFound, "Not Found")
}

// installationOrg is the org of the installation token on r.
func (s *Server) installationOrg(r *http.Request) (string, bool) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	t, found := s.tokens[raw]

	return t.org, ok && found && time.Now().Before(t.expires)
}

// authorized reports whether r carries Token or an installation token of
// org.
func (s *Server) authorized(r *http.Request, org string) bool {
	if r.Header.Get("Authorization") == "Bearer "+Token {
		return true
	}

	o, ok := s.installationOrg(r)

	return ok && strings.EqualFold(o, org)
}

func (s *Server) repos(org string) []map[string]any {
	o := s.orgs[strings.ToLower(org)]

	out := make([]map[string]any, len(o.Repos))
	for i, repo := range o.Repos {
		out[i] = map[string]any{
			"id":         i + 1,
			"name":       repo.Name,
			"full_name":  o.Login + "/" + repo.Name,
			"owner":      map[string]any{"login": o.Login},
			"private":    true,
			"created_at": repo.Created.UTC().Format(time.RFC3339),
		}
	}

	return out
}

func (s *Server) org(w http.ResponseWriter, r *http.Request, login string, rest []string) {
	o, ok := s.orgs[strings.ToLower(login)]
	if !ok || !s.authorized(r, login) {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	switch {
	case len(rest) == 0:
		body := map[string]any{"login": o.Login, "id": 1}
		switch o.Base {
		case "":
		case "null":
			body["default_repository_permission"] = nil
		default:
			body["default_repository_permission"] = o.Base
		}

		writeJSON(w, body)
	case len(rest) == 1 && rest[0] == "repos":
		repos := s.repos(login)
		if page, ok := s.page(w, r, len(repos)); ok {
			writeJSON(w, repos[page.lo:page.hi])
		}
	case len(rest) == 1 && rest[0] == "members":
		users := make([]map[string]any, len(o.Members))
		for i, u := range o.Members {
			users[i] = map[string]any{"id": u.ID, "login": u.Login}
		}

		if page, ok := s.page(w, r, len(users)); ok {
			writeJSON(w, users[page.lo:page.hi])
		}
	default:
		fail(w, http.StatusNotFound, "Not Found")
	}
}

func (s *Server) collaborators(w http.ResponseWriter, r *http.Request, owner, name string) {
	o, ok := s.orgs[strings.ToLower(owner)]
	if !ok || !s.authorized(r, owner) {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	if r.URL.Query().Get("affiliation") != "all" {
		fail(w, http.StatusUnprocessableEntity, "this fake answers only affiliation=all")

		return
	}

	for _, repo := range o.Repos {
		if !strings.EqualFold(repo.Name, name) {
			continue
		}

		users := make([]map[string]any, len(repo.Collaborators))
		for i, c := range repo.Collaborators {
			users[i] = map[string]any{
				"id": c.ID, "login": c.Login, "role_name": c.Role,
				"permissions": map[string]bool{"pull": c.Pull, "triage": false, "push": false, "maintain": false, "admin": false},
			}
		}

		if page, ok := s.page(w, r, len(users)); ok {
			writeJSON(w, users[page.lo:page.hi])
		}

		return
	}

	fail(w, http.StatusNotFound, "Not Found")
}

type span struct{ lo, hi int }

// page picks the items of the page that r asks for and sets the Link header
// to the next one.
func (s *Server) page(w http.ResponseWriter, r *http.Request, n int) (span, bool) {
	q := r.URL.Query()
	per := 30

	if v := q.Get("per_page"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 100 {
			fail(w, http.StatusUnprocessableEntity, "per_page must be 1 to 100")

			return span{}, false
		}

		per = p
	}

	per = min(per, s.pageSize)
	page := 1

	if v := q.Get("page"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 {
			fail(w, http.StatusUnprocessableEntity, "page must be positive")

			return span{}, false
		}

		page = p
	}

	lo, hi := min((page-1)*per, n), min(page*per, n)
	if hi < n {
		next := url.URL{Scheme: "http", Host: r.Host, Path: r.URL.Path}

		q.Set("page", strconv.Itoa(page+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <%s>; rel="first"`, next.String(), r.URL.Path))
	}

	return span{lo, hi}, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	encodeJSON(w, v)
}

func encodeJSON(w http.ResponseWriter, v any) {
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encodeJSON(w, map[string]string{"message": msg})
}

func (s *Server) authorizeUser(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	redirect, err := url.Parse(q.Get("redirect_uri"))
	switch {
	case r.Method != http.MethodGet || q.Get("client_id") != ClientID || err != nil || !redirect.IsAbs():
		http.Error(w, "unknown client or redirect_uri", http.StatusBadRequest)

		return
	case q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		http.Error(w, "want a state and an S256 code_challenge", http.StatusBadRequest)

		return
	}

	code := randomHex(10)
	s.codes[code] = userCode{
		user:        s.signedIn,
		redirectURI: q.Get("redirect_uri"),
		challenge:   q.Get("code_challenge"),
		expires:     time.Now().Add(10 * time.Minute),
	}
	s.issued = append(s.issued, code)
	back := redirect.Query()
	back.Set("code", code)
	back.Set("state", q.Get("state"))
	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound) //nolint:gosec // A fake redirects wherever the test asks.
}

// userAccessToken answers a bad exchange with 200 and an error field, as
// GitHub does.
func (s *Server) userAccessToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	f := r.PostForm
	code := f.Get("code")
	c, ok := s.codes[code]
	delete(s.codes, code)

	sum := sha256.Sum256([]byte(f.Get("code_verifier")))

	var problem string

	switch {
	case f.Get("client_id") != ClientID || f.Get("client_secret") != ClientSecret:
		problem = "incorrect_client_credentials"
	case !ok || time.Now().After(c.expires) || (f.Has("redirect_uri") && f.Get("redirect_uri") != c.redirectURI):
		problem = "bad_verification_code"
	case base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge:
		problem = "invalid_grant"
	}

	answer := map[string]any{"error": problem, "error_description": "the fake refused the exchange"}
	if problem == "" {
		access, refresh := "ghu_"+randomHex(18), "ghr_"+randomHex(30)
		s.userTokens[access] = c.user
		s.issued = append(s.issued, access, refresh)
		answer = map[string]any{
			"access_token": access, "expires_in": 28800, "refresh_token": refresh,
			"refresh_token_expires_in": 15897600, "token_type": "bearer", "scope": "",
		}
	}

	if !strings.Contains(r.Header.Get("Accept"), "application/json") {
		form := url.Values{}
		for k, v := range answer {
			form.Set(k, fmt.Sprint(v))
		}

		w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
		_, _ = w.Write([]byte(form.Encode()))

		return
	}

	writeJSON(w, answer)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request, clientID string) {
	id, secret, ok := r.BasicAuth()
	if !ok || id != ClientID || secret != ClientSecret || clientID != ClientID {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	var body struct {
		AccessToken string `json:"access_token"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "Invalid request")

		return
	}

	if _, ok := s.userTokens[body.AccessToken]; !ok {
		fail(w, http.StatusNotFound, "Not Found")

		return
	}

	delete(s.userTokens, body.AccessToken)
	w.WriteHeader(http.StatusNoContent)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}
