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
		{name: "exact created at equality passes", scope: onlyGrant, repo: allowed, indexedAt: t0, repoID: repoID, want: true},
		{name: "indexed at after created at passes", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(time.Second), repoID: repoID, want: true},
		{name: "indexed at before created at fails", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(-time.Nanosecond), repoID: repoID, want: false},
		{name: "zero indexed at fails closed when created at set", scope: onlyGrant, repo: allowed, indexedAt: time.Time{}, repoID: repoID, want: false},
		{name: "mismatched non-zero repo id fails", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(time.Hour), repoID: wrongID, want: false},
		{name: "zero artifact repo id passes with valid timestamp", scope: onlyGrant, repo: allowed, indexedAt: t0, repoID: 0, want: true},
		{name: "zero artifact repo id still fails stale timestamp", scope: onlyGrant, repo: allowed, indexedAt: t0.Add(-time.Second), repoID: 0, want: false},
		{name: "zero grant created at accepts zero indexed at with matching id", scope: noCreated, repo: allowed, indexedAt: time.Time{}, repoID: repoID, want: true},
		{name: "zero grant created at still rejects mismatched id", scope: noCreated, repo: allowed, indexedAt: t0, repoID: wrongID, want: false},
		{name: "zero grant repo id accepts any artifact id with valid timestamp", scope: noID, repo: allowed, indexedAt: t0, repoID: wrongID, want: true},
		{name: "unknown repo fails grant scope", scope: onlyGrant, repo: other, indexedAt: t0, repoID: otherID, want: false},
		{name: "union passes when second grant matches", scope: unionMixed, repo: allowed, indexedAt: t0, repoID: repoID, want: true},
		{name: "union fails when no grant matches", scope: unionMixed, repo: allowed, indexedAt: t0.Add(-time.Second), repoID: repoID, want: false},
		{name: "union fails when id matches neither grant", scope: unionMixed, repo: allowed, indexedAt: t0.Add(2 * time.Hour), repoID: otherID, want: false},
		{name: "union passes via unconstrained only set", scope: unionWithOnly, repo: allowed, indexedAt: time.Time{}, repoID: otherID, want: true},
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

	emptyCases := []struct {
		name  string
		scope index.Scope
	}{
		{name: "only empty name", scope: index.Only("")},
		{name: "all subset empty name", scope: index.All().Subset("")},
		{name: "only grants no args", scope: index.OnlyGrants()},
		{name: "only grants empty name", scope: index.OnlyGrants(index.RepoGrant{CreatedAt: t0, RepoID: 7})},
	}
	for _, tc := range emptyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !tc.scope.Empty() {
				t.Errorf("Empty() = false, want true")
			}
			if tc.scope.Contains("") {
				t.Errorf("Contains(\"\") = true, want false")
			}
			if tc.scope.ContainsAt("", t0, 7) {
				t.Errorf("ContainsAt(\"\", t0, 7) = true, want false")
			}
		})
	}

	t.Run("skips empty name among valid grants", func(t *testing.T) {
		t.Parallel()
		sc := index.OnlyGrants(
			index.RepoGrant{Name: "", CreatedAt: t0, RepoID: 1},
			index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 2},
		)
		if sc.Empty() {
			t.Fatal("Empty() = true, want false")
		}
		if sc.Contains("") || !sc.Contains(allowed) || sc.Contains(forbidden) {
			t.Errorf("Contains mismatch on scope with skipped empty name")
		}
		if !sc.ContainsAt(allowed, t0, 2) || sc.ContainsAt("", t0, 1) {
			t.Errorf("ContainsAt mismatch on scope with skipped empty name")
		}
	})

	t.Run("preserves duplicate names with union semantics", func(t *testing.T) {
		t.Parallel()
		sc := index.OnlyGrants(
			index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10},
			index.RepoGrant{Name: allowed, CreatedAt: t0.Add(time.Hour), RepoID: 20},
		)
		if !sc.ContainsAt(allowed, t0, 10) {
			t.Error("first grant rejected when duplicate name present")
		}
		if !sc.ContainsAt(allowed, t0.Add(time.Hour), 20) {
			t.Error("second grant rejected when duplicate name present")
		}
		if sc.ContainsAt(allowed, t0.Add(time.Hour), 99) {
			t.Error("mismatched repo id accepted across duplicate grants")
		}
	})
}

func TestScopeSubset(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	const other = "github.com/example/other"

	parent := index.OnlyGrants(
		index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10},
		index.RepoGrant{Name: other, CreatedAt: t0.Add(time.Hour), RepoID: 20},
	)

	t.Run("narrows grant scope without leaking siblings", func(t *testing.T) {
		t.Parallel()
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
			t.Error("Subset accepted mismatched repo id")
		}
		if sub.ContainsAt(other, t0.Add(time.Hour), 20) {
			t.Error("Subset leaked unrequested repo from shared grant map")
		}
	})

	t.Run("empty subset cases", func(t *testing.T) {
		t.Parallel()
		if !parent.Subset().Empty() {
			t.Error("Subset() with no names should be empty")
		}
		if !parent.Subset(forbidden).Empty() {
			t.Error("Subset of unpermitted repo should be empty")
		}
		if !(index.Scope{}).Subset(allowed).Empty() {
			t.Error("Subset of empty scope should be empty")
		}
	})

	t.Run("narrows all and unconstrained scopes", func(t *testing.T) {
		t.Parallel()
		allSub := index.All().Subset(allowed)
		if !allSub.Contains(allowed) || allSub.Contains(other) || !allSub.ContainsAt(allowed, time.Time{}, 0) {
			t.Error("All().Subset(allowed) did not narrow cleanly")
		}
		onlySub := index.Only(allowed, other).Subset(allowed)
		if !onlySub.Contains(allowed) || onlySub.Contains(other) || !onlySub.ContainsAt(allowed, time.Time{}, 0) {
			t.Error("Only().Subset(allowed) did not narrow cleanly")
		}
	})

	t.Run("preserves union grant bounds", func(t *testing.T) {
		t.Parallel()
		union := index.Union(
			index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0.Add(time.Hour), RepoID: 99}),
			index.OnlyGrants(index.RepoGrant{Name: allowed, CreatedAt: t0, RepoID: 10}, index.RepoGrant{Name: other, CreatedAt: t0, RepoID: 20}),
		)
		uSub := union.Subset(allowed)
		if !uSub.ContainsAt(allowed, t0, 10) || uSub.ContainsAt(other, t0, 20) || uSub.ContainsAt(allowed, t0.Add(-time.Second), 10) {
			t.Error("Union.Subset did not preserve per-set grant bounds")
		}
	})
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
		searches := fake.Searches()
		if len(searches) != 1 {
			t.Fatalf("got %d searches, want 1", len(searches))
		}
		requireRestricted(t, searches[0].Query)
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
