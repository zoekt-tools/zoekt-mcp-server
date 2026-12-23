package access_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/access"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

func TestToolRules(t *testing.T) {
	t.Parallel()

	policy := access.New(config.Authorization{Tools: map[string]config.ToolRule{
		"read_file": {AllowedEmails: []string{"alice@partner.example"}, AllowedDomains: []string{"example.com"}},
	}}, nil, discard)

	tests := []struct {
		email string
		tool  tools.Tool
		allow bool
	}{
		{email: "bob@example.com", tool: tools.ReadFile, allow: true},
		{email: "Bob@Example.COM", tool: tools.ReadFile, allow: true},
		{email: "alice@partner.example", tool: tools.ReadFile, allow: true},
		{email: "carol@partner.example", tool: tools.ReadFile, allow: false},
		{email: "mallory@example.com.evil.example", tool: tools.ReadFile, allow: false},
		{email: "@example.com", tool: tools.ReadFile, allow: false},
		{email: "", tool: tools.ReadFile, allow: false},
		{email: "", tool: tools.KeywordSearch, allow: true},
		{email: "carol@partner.example", tool: tools.ListRepos, allow: true},
	}
	for _, tt := range tests {
		_, err := policy(t.Context(), tools.Caller{Subject: "s", Email: tt.email}, tt.tool)
		if tt.allow && err != nil {
			t.Errorf("%q on %s: denied: %v", tt.email, tt.tool, err)
		}

		if !tt.allow && !errors.Is(err, tools.ErrDenied) {
			t.Errorf("%q on %s: got %v, want ErrDenied", tt.email, tt.tool, err)
		}
	}
}

func TestRepositoryAuthorizer(t *testing.T) {
	t.Parallel()

	gh := &access.GitHub{Identity: identity{}, Grants: grants{}}
	for _, tt := range []struct {
		name  string
		repos config.Repositories
		gh    *access.GitHub
		all   bool
	}{
		{name: "none", repos: config.Repositories{None: &config.None{}}, all: true},
		{name: "no known authorizer", repos: config.Repositories{}},
		{name: "none and github", repos: config.Repositories{None: &config.None{}, GitHub: githubConfig()}, gh: gh},
		{name: "github without sources", repos: config.Repositories{GitHub: githubConfig()}},
		{name: "github with app and token", repos: config.Repositories{GitHub: func() *config.GitHub {
			g := githubConfig()
			g.App = &config.GitHubApp{ID: 1}

			return g
		}()}, gh: gh},
		{name: "github without identity", repos: config.Repositories{GitHub: func() *config.GitHub {
			g := githubConfig()
			g.Identity = config.GitHubIdentity{}

			return g
		}()}, gh: gh},
	} {
		got, err := access.New(
			config.Authorization{Repositories: tt.repos},
			tt.gh,
			discard,
		)(
			t.Context(),
			tools.Caller{Email: "alice@example.com"},
			tools.KeywordSearch,
		)
		if err != nil || got.Scope.Contains(restricted) != tt.all || got.Scope.Contains(api) != tt.all {
			t.Errorf("%s: got %+v, %v, want every repository = %v", tt.name, got, err, tt.all)
		}
	}
}

const (
	api        = "github.com/example-org/api"
	restricted = "github.com/example-private/secret"
)

var discard = slog.New(slog.DiscardHandler)

func githubConfig() *config.GitHub {
	return &config.GitHub{
		Orgs:     []string{"example-org"},
		Token:    &config.SecretRef{Env: "GITHUB_TOKEN"},
		Identity: config.GitHubIdentity{File: &config.IdentityFile{Path: "users.yaml"}},
	}
}

var errDirectoryDown = errors.New("directory down")

// identity knows alice and bob, and fails for anyone at down.example.
type identity struct{}

func (identity) User(_ context.Context, c tools.Caller) (github.UserID, error) {
	switch {
	case c.Email == "alice@example.com":
		return 101, nil
	case c.Email == "bob@example.com":
		return 102, nil
	case strings.HasSuffix(c.Email, "@down.example"):
		return 0, fmt.Errorf("%w for %s", errDirectoryDown, c.Email)
	default:
		return 0, github.ErrUnlinked
	}
}

// grants gives alice api, gives bob nothing, and has no fresh org when
// stale is set.
type grants struct{ stale bool }

func (g grants) Access(u github.UserID, _ time.Time) github.Grant {
	if g.stale {
		return github.Grant{}
	}

	if u == 101 {
		return github.Grant{Scope: tools.OnlyRepos(api), Fresh: 2, Age: 90 * time.Second}
	}

	return github.Grant{Fresh: 2, Age: 90 * time.Second}
}

func TestGitHubReasons(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	policy := func(g grants) tools.Policy {
		return access.New(config.Authorization{Repositories: config.Repositories{GitHub: githubConfig()}},
			&access.GitHub{Identity: identity{}, Grants: g}, slog.New(slog.NewJSONHandler(&log, nil)))
	}

	tests := []struct {
		name   string
		email  string
		stale  bool
		repo   bool
		reason string
		audit  map[string]any
	}{
		{
			name:  "linked with a repository",
			email: "alice@example.com",
			repo:  true,
			audit: map[string]any{"github_user": "101", "grants_age_s": 90.0},
		},
		{
			name:   "linked with none",
			email:  "bob@example.com",
			reason: "Your GitHub account can read none of the indexed repositories",
			audit:  map[string]any{"github_user": "102", "grants_age_s": 90.0},
		},
		{
			name:   "unlinked",
			email:  "mallory@example.com",
			reason: "No GitHub account is linked to your email",
			audit:  map[string]any{"github_user": "unlinked"},
		},
		{
			name:   "no email",
			email:  "",
			reason: "No GitHub account is linked to your email",
			audit:  map[string]any{"github_user": "unlinked"},
		},
		{
			name:   "identity down",
			email:  "carol@down.example",
			reason: "could not be looked up",
			audit:  map[string]any{"github_user": "unknown"},
		},
		{
			name:   "no fresh org",
			email:  "alice@example.com",
			stale:  true,
			reason: "Repository permissions from GitHub are unavailable",
			audit:  map[string]any{"github_user": "101"},
		},
	}
	for _, tt := range tests {
		got, err := policy(
			grants{stale: tt.stale},
		)(
			t.Context(),
			tools.Caller{Subject: "s", Email: tt.email},
			tools.KeywordSearch,
		)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)

			continue
		}

		if got.Scope.Contains(api) != tt.repo || got.Scope.Contains(restricted) {
			t.Errorf(
				"%s: Scope holds api = %v, want %v, and never the restricted one",
				tt.name,
				got.Scope.Contains(api),
				tt.repo,
			)
		}

		if !strings.Contains(got.Reason, tt.reason) || (tt.repo && got.Reason != "") ||
			strings.Contains(got.Reason, "github.com/") {
			t.Errorf("%s: Reason = %q, want it to say %q and name no repository", tt.name, got.Reason, tt.reason)
		}

		attrs := map[string]any{}

		for _, a := range got.Audit {
			v := a.Value.Any()
			if n, ok := v.(int64); ok {
				v = float64(n)
			}

			attrs[a.Key] = v
		}

		if !reflect.DeepEqual(attrs, tt.audit) {
			t.Errorf("%s: Audit = %v, want %v", tt.name, attrs, tt.audit)
		}
	}

	if !strings.Contains(log.String(), "directory down for carol@down.example") {
		t.Errorf("the identity failure is not in the log: %s", log.String())
	}
}

func linkConfig() *config.GitHub {
	g := githubConfig()
	g.Identity = config.GitHubIdentity{
		Link: &config.IdentityLink{Store: config.LinkStore{File: &config.LinkStoreFile{Path: "links.json"}}},
	}

	return g
}

func TestLinkReasons(t *testing.T) {
	t.Parallel()

	const linkURL = "https://zoekt-mcp.example.com/link"

	unlinked := tools.Caller{Subject: "s", Email: "mallory@example.com"}
	for _, tt := range []struct {
		name string
		cfg  *config.GitHub
		gh   *access.GitHub
		want string
	}{
		{
			name: "unlinked", cfg: linkConfig(), gh: &access.GitHub{Identity: identity{}, Grants: grants{}, LinkURL: linkURL},
			want: "No GitHub account is linked to you, so you can read no repositories. Open " + linkURL + " in a browser to link one, then try again.",
		},
		{name: "no link URL", cfg: linkConfig(), gh: &access.GitHub{Identity: identity{}, Grants: grants{}}, want: "misconfigured"},
		{name: "file and link", cfg: func() *config.GitHub {
			g := linkConfig()
			g.Identity.File = &config.IdentityFile{Path: "users.yaml"}

			return g
		}(), gh: &access.GitHub{Identity: identity{}, Grants: grants{}, LinkURL: linkURL}, want: "misconfigured"},
	} {
		got, err := access.New(
			config.Authorization{Repositories: config.Repositories{GitHub: tt.cfg}},
			tt.gh,
			discard,
		)(
			t.Context(),
			unlinked,
			tools.KeywordSearch,
		)
		if err != nil || !got.Scope.Empty() || !strings.Contains(got.Reason, tt.want) {
			t.Errorf("%s: got %+v, %v, want an empty Scope and a Reason with %q", tt.name, got, err, tt.want)
		}
	}

	linked, _ := access.New(
		config.Authorization{Repositories: config.Repositories{GitHub: linkConfig()}},
		&access.GitHub{
			Identity: identity{},
			Grants:   grants{},
			LinkURL:  linkURL,
		},
		discard,
	)(
		t.Context(),
		tools.Caller{Subject: "s", Email: "alice@example.com"},
		tools.KeywordSearch,
	)
	if !linked.Scope.Contains(api) {
		t.Errorf("a linked caller: got %+v, want api", linked)
	}
}

func TestToolRulesComeBeforeGitHub(t *testing.T) {
	t.Parallel()

	policy := access.New(config.Authorization{
		Repositories: config.Repositories{GitHub: githubConfig()},
		Tools:        map[string]config.ToolRule{"read_file": {AllowedDomains: []string{"partner.example"}}},
	}, &access.GitHub{Identity: identity{}, Grants: grants{}}, discard)

	_, err := policy(t.Context(), tools.Caller{Email: "alice@example.com"}, tools.ReadFile)
	if !errors.Is(err, tools.ErrDenied) {
		t.Errorf("got %v, want ErrDenied", err)
	}
}
