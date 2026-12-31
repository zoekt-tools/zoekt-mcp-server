package tools_test

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

func TestScopeRepoGrantsAndContainsAt(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	const (
		apiRepo = "github.com/org/api"
		webRepo = "github.com/org/web"
	)

	if sc := tools.OnlyRepoGrants(); !sc.Empty() {
		t.Errorf("OnlyRepoGrants(): Empty() = false, want true")
	}
	if sc := tools.OnlyRepoGrants(tools.RepoGrant{CreatedAt: t0, RepoID: 1}); !sc.Empty() {
		t.Errorf("OnlyRepoGrants with empty name: Empty() = false, want true")
	}

	if !tools.AllRepos().ContainsAt(apiRepo, time.Time{}, 0) {
		t.Error("AllRepos().ContainsAt returned false, want true")
	}
	if !tools.AllRepos().ContainsAt(webRepo, t0, 999) {
		t.Error("AllRepos().ContainsAt returned false for explicit repo, want true")
	}

	apiGrant := tools.OnlyRepoGrants(tools.RepoGrant{Name: apiRepo, CreatedAt: t0, RepoID: 101})
	if apiGrant.Empty() || !apiGrant.Contains(apiRepo) || apiGrant.Contains(webRepo) {
		t.Fatalf("OnlyRepoGrants Contains/Empty unexpected for %s", apiRepo)
	}
	if !apiGrant.ContainsAt(apiRepo, t0, 101) {
		t.Error("exact CreatedAt and matching RepoID rejected")
	}
	if !apiGrant.ContainsAt(apiRepo, t0.Add(time.Minute), 0) {
		t.Error("zero artifact RepoID with valid timestamp rejected")
	}
	if apiGrant.ContainsAt(apiRepo, t0.Add(-time.Second), 101) {
		t.Error("stale indexedAt accepted")
	}
	if apiGrant.ContainsAt(apiRepo, time.Time{}, 101) {
		t.Error("zero indexedAt accepted when CreatedAt is set")
	}
	if apiGrant.ContainsAt(apiRepo, t0.Add(time.Hour), 202) {
		t.Error("mismatched RepoID accepted")
	}

	union := tools.Union(
		tools.OnlyRepoGrants(tools.RepoGrant{Name: apiRepo, CreatedAt: t0.Add(time.Hour), RepoID: 999}),
		apiGrant,
		tools.OnlyRepos(webRepo),
	)
	if !union.ContainsAt(apiRepo, t0, 101) {
		t.Error("Union rejected artifact matching second grant")
	}
	if union.ContainsAt(apiRepo, t0.Add(-time.Second), 101) {
		t.Error("Union accepted stale artifact matching neither grant")
	}
	if !union.ContainsAt(webRepo, time.Time{}, 0) {
		t.Error("Union rejected repo covered by OnlyRepos")
	}
	if !tools.Union(apiGrant, tools.AllRepos()).ContainsAt("github.com/other/repo", time.Time{}, 0) {
		t.Error("Union with AllRepos rejected arbitrary repo")
	}

	orgScope := tools.OnlyRepoGrants(
		tools.RepoGrant{Name: apiRepo, CreatedAt: t0, RepoID: 101},
		tools.RepoGrant{Name: webRepo, CreatedAt: t0.Add(time.Hour), RepoID: 202},
	)
	sub := orgScope.Subset(apiRepo, "github.com/org/missing")
	if !sub.Contains(apiRepo) || sub.Contains(webRepo) || sub.Contains("github.com/org/missing") {
		t.Fatalf("Subset membership mismatch")
	}
	if !sub.ContainsAt(apiRepo, t0, 101) || sub.ContainsAt(apiRepo, t0.Add(-time.Second), 101) || sub.ContainsAt(webRepo, t0.Add(time.Hour), 202) {
		t.Error("Subset did not enforce shared grant bounds")
	}
}

func TestOnlyRepoGrantsRestrictsZoektCalls(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	zoekt := &fakezoekt.Server{OnSearch: oneFile}
	h := newHarness(t, zoekt, func(host *tools.Host) {
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{
				Scope: tools.OnlyRepoGrants(tools.RepoGrant{
					Name:      "github.com/org/api",
					CreatedAt: t0,
					RepoID:    101,
				}),
			}, nil
		}
	})

	text := h.call(t, tools.KeywordSearch, map[string]any{"query": "x OR repo:secret"}, false)
	if !strings.Contains(text, needle) {
		t.Fatalf("got %q, want match %q", text, needle)
	}
	searches := zoekt.Searches()
	if len(searches) != 1 {
		t.Fatalf("got %d searches, want 1", len(searches))
	}
	and, ok := searches[0].Query.(*query.And)
	if !ok {
		t.Fatalf("Zoekt received %s, want scope ANDed at root", searches[0].Query)
	}
	if set, ok := and.Children[0].(*query.RepoSet); !ok || !maps.Equal(set.Set, map[string]bool{"github.com/org/api": true}) {
		t.Fatalf("Zoekt received %s, want (reposet github.com/org/api) first", searches[0].Query)
	}
}
