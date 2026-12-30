package github_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/regexp"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const (
	alice github.UserID = 101
	bob   github.UserID = 102
	carol github.UserID = 103
	dave  github.UserID = 104
	eve   github.UserID = 105
)

var (
	created = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	indexed = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
)

// fakeIndex answers Repos like zoekt-webserver: it applies the pattern to
// every name it holds.
type fakeIndex struct {
	mu    sync.Mutex
	repos []index.Repo
	err   error
}

func (f *fakeIndex) Repos(_ context.Context, match string) ([]index.Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	re, err := regexp.Compile(match)
	if err != nil {
		return nil, err
	}
	var out []index.Repo
	for _, r := range f.repos {
		if re.MatchString(r.Name) {
			out = append(out, r)
		}
	}
	return out, nil
}

func indexOf(names ...string) *fakeIndex {
	f := &fakeIndex{}
	for _, n := range names {
		f.repos = append(f.repos, index.Repo{Name: n, IndexedAt: indexed})
	}
	return f
}

func user(id github.UserID, login string) githubtest.User {
	return githubtest.User{ID: int64(id), Login: login}
}

func reader(id github.UserID, login string) githubtest.Collaborator {
	return githubtest.Collaborator{User: user(id, login), Pull: true, Role: "read"}
}

// clock is the time a refresh starts at, which a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func writeSecret(t *testing.T, b []byte) config.SecretRef {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return config.SecretRef{File: path}
}

type setup struct {
	gh    *githubtest.Server
	idx   *fakeIndex
	clock *clock
	r     *github.Refresher
}

func newSetup(t *testing.T, gh *githubtest.Server, idx *fakeIndex, orgs []string, edit func(*config.GitHub)) setup {
	t.Helper()
	cfg := &config.GitHub{
		Orgs:     orgs,
		Token:    new(writeSecret(t, []byte(githubtest.Token+"\n"))),
		APIURL:   gh.URL,
		Refresh:  15 * time.Minute,
		MaxStale: time.Hour,
	}
	if edit != nil {
		edit(cfg)
	}
	r, err := github.NewRefresher(t.Context(), cfg, idx, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{now: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)}
	github.SetClock(r, c.Now)
	return setup{gh: gh, idx: idx, clock: c, r: r}
}

func repos(t *testing.T, s setup, u github.UserID, now time.Time, candidates ...string) []string {
	t.Helper()
	g := s.r.Access(u, now)
	var out []string
	for _, c := range candidates {
		if g.Scope.Contains(c) {
			out = append(out, c)
		}
	}
	return out
}

var everyIndexed = []string{
	"github.com/example-org/api",
	"github.com/Example-Org/Web",
	"github.com/example-private/secret",
	"github.com/example-private/ops",
	"github.com/example-private/unlisted",
	"github.com/example-orgx/api",
	"github.com/example-org/api/nested",
	"gitlab.com/example-org/api",
}

func twoOrgs() []githubtest.Org {
	return []githubtest.Org{
		{
			Login:   "Example-Org",
			Base:    "read",
			Members: []githubtest.User{user(alice, "alice"), user(bob, "bob")},
			Repos:   []githubtest.Repo{{Name: "api", Created: created}, {Name: "web", Created: created}},
		},
		{
			Login:   "example-private",
			Base:    "none",
			Members: []githubtest.User{user(alice, "alice"), user(bob, "bob"), user(carol, "carol")},
			Repos: []githubtest.Repo{
				{Name: "secret", Created: created, Collaborators: []githubtest.Collaborator{
					reader(alice, "alice"),
					{User: user(carol, "carol"), Pull: false, Role: "custom-reader"},
				}},
				{Name: "ops", Created: created, Collaborators: []githubtest.Collaborator{reader(dave, "dave")}},
			},
		},
	}
}

func TestAccess(t *testing.T) {
	t.Parallel()
	s := newSetup(t, githubtest.Serve(t, 100, twoOrgs()...), indexOf(everyIndexed...), []string{"example-org", "example-private"}, nil)
	if err := s.r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := s.clock.Now().Add(time.Minute)
	org := []string{"github.com/example-org/api", "github.com/Example-Org/Web"}
	tests := []struct {
		name string
		user github.UserID
		want []string
	}{
		{name: "member of an every-member org", user: bob, want: org},
		{name: "collaborator of a restricted repository and no member", user: dave, want: []string{"github.com/example-private/ops"}},
		{name: "both", user: alice, want: append(slices.Clone(org), "github.com/example-private/secret")},
		{name: "a collaborator without pull, whatever the role is called", user: carol},
		{name: "neither", user: eve},
	}
	for _, tt := range tests {
		got := repos(t, s, tt.user, now, everyIndexed...)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
	if g := s.r.Access(alice, now); g.Fresh != 2 || g.Age != time.Minute {
		t.Errorf("Access = %+v, want 2 fresh orgs and the age of the oldest, 1m", g)
	}
}

func TestAccessFollowsIDsNotLogins(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, twoOrgs()...)
	s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org", "example-private"}, nil)
	if err := s.r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	orgs := twoOrgs()
	// alice renames herself, bob leaves, and a new account takes the login
	// bob.
	const newBob github.UserID = 999
	orgs[0].Members = []githubtest.User{user(alice, "alice-renamed"), user(newBob, "bob")}
	orgs[1].Repos[0].Collaborators[0] = reader(alice, "alice-renamed")
	gh.SetOrgs(orgs...)
	if err := s.r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := s.clock.Now()
	if got := repos(t, s, alice, now, everyIndexed...); len(got) != 3 {
		t.Errorf("renamed login with the same ID: got %v, want her 3 repositories", got)
	}
	if got := repos(t, s, bob, now, everyIndexed...); len(got) != 0 {
		t.Errorf("the old ID of a recycled login: got %v, want nothing", got)
	}
	if got := repos(t, s, newBob, now, everyIndexed...); len(got) != 2 {
		t.Errorf("the new ID behind a recycled login: got %v, want what GitHub grants that ID", got)
	}
}

func TestBasePermissionDecidesThePath(t *testing.T) {
	t.Parallel()
	org := func(base string) githubtest.Org {
		return githubtest.Org{
			Login:   "example-org",
			Base:    base,
			Members: []githubtest.User{user(alice, "alice"), user(bob, "bob")},
			Repos:   []githubtest.Repo{{Name: "api", Created: created, Collaborators: []githubtest.Collaborator{reader(alice, "alice")}}},
		}
	}
	gh := githubtest.Serve(t, 100, org("write"))
	s := newSetup(t, gh, indexOf("github.com/example-org/api"), []string{"example-org"}, nil)
	for _, tt := range []struct {
		base      string
		bob       bool
		outsiders bool
	}{
		{base: "write", bob: true},
		{base: "admin", bob: true},
		{base: "read", bob: true},
		{base: "none"},
		{base: "null"},
		{base: ""},
		{base: "triage"},
	} {
		gh.SetOrgs(org(tt.base))
		if err := s.r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		now := s.clock.Now()
		if got := len(repos(t, s, alice, now, "github.com/example-org/api")) == 1; !got {
			t.Errorf("base %q: alice, a member and a reader, sees nothing", tt.base)
		}
		if got := len(repos(t, s, bob, now, "github.com/example-org/api")) == 1; got != tt.bob {
			t.Errorf("base %q: bob, a member and no collaborator, sees the repository = %v, want %v", tt.base, got, tt.bob)
		}
	}
}

func TestAnIndexOlderThanTheRepositoryIsLeftOut(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, githubtest.Org{
		Login: "example-org", Base: "read", Members: []githubtest.User{user(alice, "alice")},
		Repos: []githubtest.Repo{{Name: "api", Created: indexed.Add(time.Hour)}, {Name: "web", Created: created}},
	})
	s := newSetup(t, gh, indexOf("github.com/example-org/api", "github.com/example-org/web"), []string{"example-org"}, nil)
	if err := s.r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := repos(t, s, alice, s.clock.Now(), "github.com/example-org/api", "github.com/example-org/web"); !slices.Equal(got, []string{"github.com/example-org/web"}) {
		t.Errorf("got %v, want only web: api on GitHub was created after Zoekt indexed a repository of that name", got)
	}
}

func TestPagination(t *testing.T) {
	t.Parallel()
	members := []githubtest.User{user(alice, "alice"), user(bob, "bob"), user(carol, "carol")}
	collaborators := []githubtest.Collaborator{reader(alice, "alice"), reader(bob, "bob"), reader(carol, "carol")}
	gh := githubtest.Serve(t, 1,
		githubtest.Org{Login: "example-org", Base: "read", Members: members, Repos: []githubtest.Repo{{Name: "a", Created: created}, {Name: "b", Created: created}, {Name: "c", Created: created}}},
		githubtest.Org{Login: "example-private", Repos: []githubtest.Repo{{Name: "s", Created: created, Collaborators: collaborators}}},
	)
	names := []string{"github.com/example-org/a", "github.com/example-org/b", "github.com/example-org/c", "github.com/example-private/s"}
	for _, auth := range []string{"token", "app"} {
		t.Run(auth, func(t *testing.T) {
			t.Parallel()
			s := newSetup(t, gh, indexOf(names...), []string{"example-org", "example-private"}, func(c *config.GitHub) {
				if auth == "app" {
					c.Token, c.App = nil, &config.GitHubApp{ID: githubtest.AppID, PrivateKey: new(writeSecret(t, gh.AppKey))}
				}
			})
			if err := s.r.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, u := range []github.UserID{alice, bob, carol} {
				if got := repos(t, s, u, s.clock.Now(), names...); !slices.Equal(got, names) {
					t.Errorf("user %d: got %v, want every repository from three pages each", u, got)
				}
			}
		})
	}
}

func TestAppTokensAreCachedPerOrg(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, twoOrgs()...)
	s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org", "example-private"}, func(c *config.GitHub) {
		c.Token, c.App = nil, &config.GitHubApp{ID: githubtest.AppID, PrivateKey: new(writeSecret(t, gh.AppKey))}
	})
	for range 3 {
		if err := s.r.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var lookups, tokens int
	for _, r := range gh.Requests() {
		switch {
		case strings.HasSuffix(r, "/installation"):
			lookups++
		case strings.HasSuffix(r, "/access_tokens"):
			tokens++
		}
	}
	if lookups != 2 || tokens != 2 {
		t.Errorf("three refreshes of two orgs made %d installation lookups and %d tokens, want 2 and 2", lookups, tokens)
	}
	if got := repos(t, s, alice, s.clock.Now(), everyIndexed...); len(got) != 3 {
		t.Errorf("alice through the App: got %v", got)
	}
}

func TestAFailedOrgKeepsItsLastSnapshotUntilMaxStale(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]githubtest.Fault{
		"403 on one repository": {Status: 403, Body: `{"message":"Resource not accessible by integration"}`},
		"404 on one repository": {Status: 404, Body: `{"message":"Not Found"}`},
		"rate limit":            githubtest.RateLimited(),
		"secondary rate limit":  githubtest.SecondaryRateLimited(),
		"429":                   {Status: 429, Header: map[string][]string{"Retry-After": {"30"}}},
		"500":                   {Status: 500},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gh := githubtest.Serve(t, 100, twoOrgs()...)
			s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org", "example-private"}, nil)
			t0 := s.clock.Now()
			if err := s.r.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}

			gh.Fail("/repos/example-private/ops/collaborators", fault)
			s.clock.set(t0.Add(50 * time.Minute))
			err := s.r.Refresh(t.Context())
			if err == nil || !strings.Contains(err.Error(), "example-private") || strings.Contains(err.Error(), "example-org:") {
				t.Errorf("refresh: got %v, want an error for example-private only", err)
			}
			rateLimited := strings.Contains(name, "rate limit") || name == "429"
			if got := errors.Is(err, github.ErrRateLimited); got != rateLimited {
				t.Errorf("errors.Is(%v, ErrRateLimited) = %v, want %v", err, got, rateLimited)
			}

			if got := repos(t, s, alice, t0.Add(59*time.Minute), "github.com/example-private/secret"); len(got) != 1 {
				t.Errorf("before maxStale: got %v, want the last snapshot of example-private", got)
			}
			late := t0.Add(time.Hour)
			if got := repos(t, s, alice, late, everyIndexed...); !slices.Equal(got, []string{"github.com/example-org/api", "github.com/Example-Org/Web"}) {
				t.Errorf("at maxStale: got %v, want example-org only", got)
			}
			if g := s.r.Access(alice, late); g.Fresh != 1 || g.Age != 10*time.Minute {
				t.Errorf("at maxStale: Access = %+v, want 1 fresh org aged 10m", g)
			}
			if got := repos(t, s, dave, late, "github.com/example-private/ops"); len(got) != 0 {
				t.Errorf("a stale org: got %v, want nothing", got)
			}
		})
	}
}

func TestNoSnapshotMeansNothing(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, twoOrgs()...)
	gh.Fail("/orgs/example-org/members", githubtest.RateLimited())
	idx := indexOf(everyIndexed...)
	s := newSetup(t, gh, idx, []string{"example-org"}, nil)
	now := s.clock.Now()
	if g := s.r.Access(alice, now); !g.Scope.Empty() || g.Fresh != 0 {
		t.Errorf("before any refresh: %+v, want nothing and no fresh org", g)
	}
	if err := s.r.Refresh(t.Context()); err == nil {
		t.Fatal("refresh succeeded through a rate limit")
	}
	if got := repos(t, s, bob, now, everyIndexed...); len(got) != 0 {
		t.Errorf("an org whose first refresh failed: got %v, want nothing", got)
	}

	idx.mu.Lock()
	idx.err = errors.New("zoekt is down")
	idx.mu.Unlock()
	gh.Fail("/orgs/example-org/members", githubtest.Fault{})
	if err := s.r.Refresh(t.Context()); err == nil || !strings.Contains(err.Error(), "zoekt is down") {
		t.Errorf("refresh with Zoekt down: got %v", err)
	}
	if g := s.r.Access(alice, now); g.Fresh != 0 {
		t.Errorf("Zoekt down: %+v, want no fresh org", g)
	}
}

func TestPaginationStaysOnTheAPIHost(t *testing.T) {
	t.Parallel()
	var leaked atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Add(1)
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(elsewhere.Close)
	gh := githubtest.Serve(t, 100, twoOrgs()...)
	gh.Fail("/orgs/example-org/members", githubtest.Fault{
		Status: 200,
		Header: map[string][]string{"Link": {"<" + elsewhere.URL + `/orgs/example-org/members?page=2>; rel="next"`}},
		Body:   `[{"id":102,"login":"bob"}]`,
	})
	s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org"}, nil)
	if err := s.r.Refresh(t.Context()); err == nil {
		t.Error("a next page on another host: the refresh succeeded")
	}
	if n := leaked.Load(); n != 0 {
		t.Errorf("the other host got %d requests, want 0", n)
	}
}

func TestRunRefreshesAtStartAndStopsWithItsContext(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, twoOrgs()...)
	s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org"}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.r.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for s.r.Access(bob, s.clock.Now()).Fresh == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run did not refresh at start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was canceled")
	}
}

func TestNewRefresherChecksCredentials(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100)
	for name, edit := range map[string]func(*config.GitHub){
		"missing token file": func(c *config.GitHub) { c.Token = &config.SecretRef{File: filepath.Join(t.TempDir(), "none")} },
		"key that is no key": func(c *config.GitHub) {
			c.Token, c.App = nil, &config.GitHubApp{ID: githubtest.AppID, PrivateKey: new(writeSecret(t, []byte("not a key")))}
		},
		"app and token": func(c *config.GitHub) {
			c.App = &config.GitHubApp{ID: githubtest.AppID, PrivateKey: new(writeSecret(t, gh.AppKey))}
		},
	} {
		cfg := &config.GitHub{Orgs: []string{"example-org"}, Token: new(writeSecret(t, []byte(githubtest.Token))), APIURL: gh.URL, Refresh: time.Minute, MaxStale: time.Hour}
		edit(cfg)
		if _, err := github.NewRefresher(t.Context(), cfg, indexOf(), nil, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("%s: NewRefresher succeeded", name)
		}
	}
}

func TestNewRefresherWithGoogleKMS(t *testing.T) {
	adc := writeSecret(t, []byte(`{"type":"authorized_user","client_id":"test-client","client_secret":"test-secret","refresh_token":"test-refresh"}`))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adc.File)
	cfg := &config.GitHub{
		App: &config.GitHubApp{
			ID:                  githubtest.AppID,
			GoogleKMSKeyVersion: "projects/example-project/locations/global/keyRings/github/cryptoKeys/app/cryptoKeyVersions/1",
		},
		APIURL: config.DefaultGitHubAPIURL,
	}
	if _, err := github.NewRefresher(t.Context(), cfg, indexOf(), nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("initialize with Cloud KMS and ADC: %v", err)
	}
}

func TestRefreshPropagatesRepoGrantBounds(t *testing.T) {
	t.Parallel()
	const (
		apiRepo     = "github.com/example-org/api"
		webRepo     = "github.com/Example-Org/Web"
		privateRepo = "github.com/example-private/secret"
		opsRepo     = "github.com/example-private/ops"

		apiID     int64 = 5001
		webID     int64 = 5002
		privateID int64 = 6001
		opsID     int64 = 6002
	)
	apiCreated := time.Date(2024, 3, 10, 8, 0, 0, 0, time.UTC)
	webCreated := time.Date(2024, 4, 15, 9, 30, 0, 0, time.UTC)
	privateCreated := time.Date(2025, 1, 20, 14, 0, 0, 0, time.UTC)
	opsCreated := time.Date(2025, 2, 5, 16, 45, 0, 0, time.UTC)

	orgs := []githubtest.Org{
		{
			Login:   "Example-Org",
			Base:    "read",
			Members: []githubtest.User{user(alice, "alice"), user(bob, "bob")},
			Repos: []githubtest.Repo{
				{ID: apiID, Name: "api", Created: apiCreated},
				{ID: webID, Name: "web", Created: webCreated},
			},
		},
		{
			Login:   "example-private",
			Base:    "none",
			Members: []githubtest.User{user(alice, "alice"), user(bob, "bob")},
			Repos: []githubtest.Repo{
				{ID: privateID, Name: "secret", Created: privateCreated, Collaborators: []githubtest.Collaborator{reader(alice, "alice")}},
				{ID: opsID, Name: "ops", Created: opsCreated, Collaborators: []githubtest.Collaborator{reader(dave, "dave")}},
			},
		},
	}

	for _, tc := range []struct {
		name           string
		app            bool
		wantListPrefix string
		wantRequests   int
	}{
		{name: "token via orgs repos", app: false, wantListPrefix: "GET /orgs/example-org/repos", wantRequests: 7},
		{name: "app via installation repositories", app: true, wantListPrefix: "GET /installation/repositories", wantRequests: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := githubtest.Serve(t, 100, orgs...)
			s := newSetup(t, gh, indexOf(everyIndexed...), []string{"example-org", "example-private"}, func(c *config.GitHub) {
				if tc.app {
					c.Token, c.App = nil, &config.GitHubApp{ID: githubtest.AppID, PrivateKey: new(writeSecret(t, gh.AppKey))}
				}
			})
			if err := s.r.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}

			reqs := gh.Requests()
			if len(reqs) != tc.wantRequests {
				t.Errorf("Refresh made %d HTTP requests (%v), want %d (no extra repo metadata calls)", len(reqs), reqs, tc.wantRequests)
			}
			if !slices.ContainsFunc(reqs, func(r string) bool { return strings.HasPrefix(r, tc.wantListPrefix) }) {
				t.Errorf("requests %v did not include %s", reqs, tc.wantListPrefix)
			}

			now := s.clock.Now()
			cases := []struct {
				label   string
				user    github.UserID
				repo    string
				created time.Time
				repoID  int64
			}{
				{label: "everyMember org api (bob)", user: bob, repo: apiRepo, created: apiCreated, repoID: apiID},
				{label: "everyMember org web (bob)", user: bob, repo: webRepo, created: webCreated, repoID: webID},
				{label: "per-collaborator org secret (alice)", user: alice, repo: privateRepo, created: privateCreated, repoID: privateID},
				{label: "per-collaborator org ops (dave)", user: dave, repo: opsRepo, created: opsCreated, repoID: opsID},
			}
			for _, c := range cases {
				sc := s.r.Access(c.user, now).Scope
				if !sc.ContainsAt(c.repo, c.created, c.repoID) {
					t.Errorf("%s: exact created_at and matching id rejected", c.label)
				}
				if !sc.ContainsAt(c.repo, c.created.Add(time.Minute), c.repoID) {
					t.Errorf("%s: newer indexedAt and matching id rejected", c.label)
				}
				if !sc.ContainsAt(c.repo, c.created, 0) {
					t.Errorf("%s: zero artifact repoID with valid timestamp rejected", c.label)
				}
				if sc.ContainsAt(c.repo, c.created.Add(-time.Second), c.repoID) {
					t.Errorf("%s: stale indexedAt accepted", c.label)
				}
				if sc.ContainsAt(c.repo, time.Time{}, c.repoID) {
					t.Errorf("%s: zero indexedAt accepted", c.label)
				}
				if sc.ContainsAt(c.repo, c.created.Add(time.Hour), c.repoID+999) {
					t.Errorf("%s: mismatched repoID accepted", c.label)
				}
			}

			// Users without access still fail ContainsAt even with matching timestamp and ID.
			if s.r.Access(bob, now).Scope.ContainsAt(privateRepo, privateCreated, privateID) {
				t.Error("bob unexpectedly passed ContainsAt on privateRepo")
			}
			if s.r.Access(dave, now).Scope.ContainsAt(apiRepo, apiCreated, apiID) {
				t.Error("dave unexpectedly passed ContainsAt on apiRepo")
			}
		})
	}
}
