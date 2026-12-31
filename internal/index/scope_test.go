package index_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

func TestScopeContainsAt(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	const (
		other   = "github.com/example/other"
		repoID  = int64(4201)
		otherID = int64(4202)
		wrongID = int64(9999)
	)

	grant := index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: repoID}
	onlyGrant := index.OnlyGrants(grant)
	noCreated := index.OnlyGrants(index.RepoGrant{Name: allowed, RepoID: repoID})
	noID := index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0})
	unionMixed := index.Union(
		index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0.Add(time.Hour), RepoID: wrongID}),
		index.OnlyGrants(grant),
	)
	unionWithOnly := index.Union(
		index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0.Add(time.Hour), RepoID: wrongID}),
		index.Only(allowed),
	)

	tests := []struct {
		name      string
		scope     index.Scope
		repo      string
		indexedAt time.Time
		repoID    int64
		want      bool
	}{
		{name: "zero scope denies", scope: index.Scope{}, repo: allowed, indexedAt: t0, repoID: repoID, want: false},
		{name: "all permits any repo and zero time", scope: index.All(), repo: forbidden, indexedAt: time.Time{}, repoID: 0, want: true},
		{name: "union with all permits any repo", scope: index.Union(onlyGrant, index.All()), repo: forbidden, indexedAt: time.Time{}, repoID: wrongID, want: true},
		{name: "only permits named repo with zero time", scope: index.Only(allowed), repo: allowed, indexedAt: time.Time{}, repoID: wrongID, want: true},
		{name: "only denies unnamed repo", scope: index.Only(allowed), repo: forbidden, indexedAt: t0, repoID: repoID, want: false},
		{name: "exact CreatedAt equality passes", scope: onlyGrant, repo: allowed, indexedAt: t0, repoID: repoID, want: true},
		{name: "indexedAt after CreatedAt passes", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(time.Second), repoID: repoID, want: true},
		{name: "indexedAt before CreatedAt fails", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(-time.Nanosecond), repoID: repoID, want: false},
		{name: "zero indexedAt fails closed when CreatedAt set", scope: onlyGrant, repo: allowed, indexedAt: time.Time{}, repoID: repoID, want: false},
		{name: "mismatched non-zero RepoID fails", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(time.Hour), repoID: wrongID, want: false},
		{name: "zero artifact RepoID passes with valid timestamp", scope: onlyGrant, repo: allowed, indexedAt: t0, repoID: 0, want: true},
		{name: "zero artifact RepoID still fails stale timestamp", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(-time.Second), repoID: 0, want: false},
		{name: "zero grant CreatedAt accepts zero indexedAt with matching ID", scope: noCreated, repo: allowed, indexedAt: time.Time{}, repoID: repoID, want: true},
		{name: "zero grant CreatedAt still rejects mismatched ID", scope: noCreated, repo: allowed, indexedAt: t0, repoID: wrongID, want: false},
		{name: "zero grant RepoID accepts any artifact ID with valid timestamp", scope: noID, repo: allowed, indexedAt: t0, repoID: wrongID, want: true},
		{name: "unknown repo fails grant scope", scope: onlyGrant, repo: other, indexedAt: t0, repoID: otherID, want: false},
		{name: "union passes when second grant matches", scope: unionMixed, repo: allowed, indexedAt: t0, repoID: repoID, want: true},
		{name: "union fails when no grant matches", scope: unionMixed, repo: allowed, indexedAt: t0.Add(-time.Second), repoID: repoID, want: false},
		{name: "union fails when ID matches neither grant", scope: unionMixed, repo: allowed, indexedAt: t0.Add(2 * time.Hour), repoID: otherID, want: false},
		{name: "union passes via unconstrained Only set", scope: unionWithOnly, repo: allowed, indexedAt: time.Time{}, repoID: otherID, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.scope.ContainsAt(tt.repo, tt.indexedAt, tt.repoID); got != tt.want {
				t.Errorf("ContainsAt(%q, %v, %d) = %v, want %v", tt.repo, tt.indexedAt, tt.repoID, got, tt.want)
			}
		})
	}
}

func TestOnlyGrantsEmptyAndSkipsEmptyNames(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	for name, sc := range map[string]index.Scope{
		"no args":         index.OnlyGrants(),
		"only empty name": index.OnlyGrants(index.RepoGrant{CreatedAt: t0, RepoID: 7}),
	} {
		if !sc.Empty() {
			t.Errorf("%s: Empty() = false, want true", name)
		}
		if sc.Contains("") {
			t.Errorf("%s: Contains(\"\") = true, want false", name)
		}
		if sc.ContainsAt("", t0, 7) {
			t.Errorf("%s: ContainsAt(\"\", t0, 7) = true, want false", name)
		}
	}

	sc := index.OnlyGrants(
		index.RepoGrant{Name: "", CreatedAt: t0, RepoID: 1},
		index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 2},
	)
	if sc.Empty() {
		t.Fatal("OnlyGrants with one valid grant: Empty() = true, want false")
	}
	if sc.Contains("") || !sc.Contains(allowed) || sc.Contains(forbidden) {
		t.Errorf("Contains mismatch on scope with skipped empty name")
	}
	if !sc.ContainsAt(allowed, t0, 2) || sc.ContainsAt("", t0, 1) {
		t.Errorf("ContainsAt mismatch on scope with skipped empty name")
	}
}

func TestScopeSubset(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	const other = "github.com/example/other"

	parent := index.OnlyGrants(
		index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10},
		index.RepoGrant{Name: other, CreatedAt: t0.Add(time.Hour), RepoID: 20},
	)

	sub := parent.Subset(allowed, forbidden)
	if sub.Empty() || !sub.Contains(allowed) || sub.Contains(other) || sub.Contains(forbidden) {
		t.Fatalf("Subset(%q, %q) membership mismatch", allowed, forbidden)
	}
	if !sub.ContainsAt(allowed, t0, 10) {
		t.Error("Subset rejected valid artifact for permitted repo")
	}
	if sub.ContainsAt(allowed, t0.Add(-time.Second), 10) {
		t.Error("Subset accepted stale artifact")
	}
	if sub.ContainsAt(allowed, t0, 99) {
		t.Error("Subset accepted mismatched repo ID")
	}
	if sub.ContainsAt(other, t0.Add(time.Hour), 20) {
		t.Error("Subset leaked unrequested repo from shared grant map")
	}

	if !parent.Subset().Empty() {
		t.Error("Subset() with no names should be empty")
	}
	if !parent.Subset(forbidden).Empty() {
		t.Error("Subset of unpermitted repo should be empty")
	}
	if !(index.Scope{}).Subset(allowed).Empty() {
		t.Error("Subset of empty scope should be empty")
	}
	allSub := index.All().Subset(allowed)
	if !allSub.Contains(allowed) || allSub.Contains(other) || !allSub.ContainsAt(allowed, time.Time{}, 0) {
		t.Error("All().Subset(allowed) did not narrow cleanly")
	}

	union := index.Union(
		index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0.Add(time.Hour), RepoID: 99}),
		index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10}, index.RepoGrant{Name: other, CreatedAt: t0, RepoID: 20}),
	)
	uSub := union.Subset(allowed)
	if !uSub.ContainsAt(allowed, t0, 10) || uSub.ContainsAt(other, t0, 20) || uSub.ContainsAt(allowed, t0.Add(-time.Second), 10) {
		t.Error("Union.Subset did not preserve per-set grant bounds")
	}
}

func TestOnlyGrantsRestrictsZoektQueries(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	const other = "github.com/example/other"

	t.Run("single grant set", func(t *testing.T) {
		t.Parallel()
		view, fake := newView(t, index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10}))
		if _, err := view.Search(t.Context(), keyword(t, "needle OR repo:forbidden"), index.Want{Files: 5}); err != nil {
			t.Fatal(err)
		}
		requireRestricted(t, fake.Searches()[0].Query)
	})

	t.Run("union of grant sets", func(t *testing.T) {
		t.Parallel()
		var answer string
		fake := &fakezoekt.Server{
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{Files: []zoekt.FileMatch{{Repository: answer, FileName: "a.go"}}}, nil
			},
		}
		scope := index.Union(
			index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10}),
			index.OnlyGrants(index.RepoGrant{Name: other, CreatedAt: t0, RepoID: 20}),
		)
		view := index.New(fakezoekt.Dial(t, fake)).View(scope)
		for _, repo := range []string{allowed, other, forbidden} {
			answer = repo
			_, err := view.Search(t.Context(), keyword(t, "needle"), index.Want{Files: 5})
			if repo == forbidden && !errors.Is(err, index.ErrOutOfScope) {
				t.Errorf("hit in %s: got %v, want ErrOutOfScope", repo, err)
			}
			if repo != forbidden && err != nil {
				t.Errorf("hit in %s: %v", repo, err)
			}
		}
		for _, s := range fake.Searches() {
			and, ok := s.Query.(*query.And)
			if !ok || len(and.Children) != 2 {
				t.Fatalf("Zoekt received %s, want (and <restriction> ...)", s.Query)
			}
			for repo, want := range map[string]bool{allowed: true, other: true, forbidden: false} {
				if got := admits(t, and.Children[0], repo); got != want {
					t.Errorf("Zoekt received %s, which admits %s = %v, want %v", s.Query, repo, got, want)
				}
			}
		}
	})
}
