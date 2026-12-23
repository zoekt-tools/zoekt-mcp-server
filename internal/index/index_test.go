package index_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const (
	allowed   = "github.com/example/allowed"
	forbidden = "github.com/example/forbidden"
)

// widening are queries a model could write to escape a repository filter
// that was added as text instead of as a node at the root.
var widening = []string{
	"needle",
	"needle repo:forbidden",
	"repo:forbidden",
	"needle OR forbidden",
	"(needle) OR repo:forbidden",
	"-repo:allowed needle",
	"NOT repo:allowed",
	"case:yes needle",
	"lang:go needle",
	"file:forbidden.go",
	"repo:forbidden OR (needle AND -repo:allowed)",
	`"needle OR secret"`,
	"needle (repo:forbidden OR secret)",
	"/./ OR repo:.",
	"count:all needle",
	"repo:forbidden rev:HEAD needle",
	"type:repo needle",
	"branch:main needle",
	"type:symbol needle OR repo:forbidden",
	"type:symbol NOT repo:allowed",
	"type:symbol -needle",
	"type:symbol repo:forbidden rev:HEAD /./",
}

// keyword parses text, which the test expects to be valid.
func keyword(t *testing.T, text string) index.Keyword {
	t.Helper()

	k, err := index.ParseKeyword(text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}

	return k
}

func newView(t *testing.T, s index.Scope) (index.View, *fakezoekt.Server) {
	t.Helper()

	fake := &fakezoekt.Server{}

	return index.New(fakezoekt.Dial(t, fake)).View(s), fake
}

func requireRestricted(t *testing.T, q query.Q) query.Q {
	t.Helper()

	and, ok := q.(*query.And)
	if !ok || len(and.Children) != 2 {
		t.Fatalf("Zoekt received %s, want (and (reposet ...) ...)", q)
	}

	set, ok := and.Children[0].(*query.RepoSet)
	if !ok || !maps.Equal(set.Set, map[string]bool{allowed: true}) {
		t.Fatalf("Zoekt received %s, want the scope's reposet first", q)
	}

	return and.Children[1]
}

func TestSearchRestrictsEveryQueryAtTheRoot(t *testing.T) {
	t.Parallel()
	view, fake := newView(t, index.Only(allowed))

	for _, text := range widening {
		k, err := index.ParseKeyword(text)
		if isQueryError(err) {
			continue
		}

		if err != nil {
			t.Fatalf("parse %q: %v", text, err)
		}

		before := len(fake.Searches())

		_, err = view.Search(t.Context(), k, index.Want{Files: 5})
		if err != nil {
			t.Fatalf("search %q: %v", text, err)
		}

		requireOnlyKeywordNodes(t, requireRestricted(t, fake.Searches()[before].Query))
	}

	for _, l := range fake.Lists() {
		requireRestricted(t, l)
	}
}

// requireOnlyKeywordNodes fails on any node that ParseKeyword must not
// build, such as type:repo or a branch, under the default branch.
func requireOnlyKeywordNodes(t *testing.T, q query.Q) {
	t.Helper()

	and, ok := q.(*query.And)
	if !ok || len(and.Children) != 2 {
		t.Fatalf("Zoekt received %s, want (and branch=\"HEAD\" ...)", q)
	}

	if b, ok := and.Children[0].(*query.Branch); !ok || b.Pattern != "HEAD" || !b.Exact {
		t.Fatalf("Zoekt received %s, want the default branch first", q)
	}

	var walk func(query.Q)

	walk = func(q query.Q) {
		switch q := q.(type) {
		case *query.And:
			for _, c := range q.Children {
				walk(c)
			}
		case *query.Or:
			for _, c := range q.Children {
				walk(c)
			}
		case *query.Not:
			walk(q.Child)
		case *query.Symbol:
			switch q.Expr.(type) {
			case *query.Substring, *query.Regexp:
			default:
				t.Fatalf("Zoekt received %s, whose symbol holds %T", and, q.Expr)
			}
		case *query.Substring, *query.Regexp, *query.Repo, *query.Language:
		default:
			t.Fatalf("Zoekt received %s, which holds %T", and, q)
		}
	}
	walk(and.Children[1])
}

func TestSearchReadsOnlyTheDefaultBranch(t *testing.T) {
	t.Parallel()

	view, fake := newView(t, index.All())
	for _, text := range []string{"needle", "type:symbol Needle"} {
		_, err := view.Search(t.Context(), keyword(t, text), index.Want{Files: 5})
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, s := range fake.Searches() {
		and, ok := s.Query.(*query.And)
		if !ok || len(and.Children) != 2 {
			t.Fatalf("Zoekt received %s, want (and branch=\"HEAD\" ...)", s.Query)
		}

		if b, ok := and.Children[0].(*query.Branch); !ok || b.Pattern != "HEAD" || !b.Exact {
			t.Errorf("Zoekt received %s, want the default branch first", s.Query)
		}
	}
}

func FuzzSearchStaysInScope(f *testing.F) {
	for _, text := range widening {
		f.Add(text)
	}

	fake := &fakezoekt.Server{}
	view := index.New(fakezoekt.Dial(f, fake)).View(index.Only(allowed))
	f.Fuzz(func(t *testing.T, text string) {
		for _, text := range []string{text, "type:symbol " + text} {
			k, err := index.ParseKeyword(text)
			if isQueryError(err) {
				continue
			}

			if err != nil {
				t.Fatalf("parse %q: %v", text, err)
			}

			before, lists := len(fake.Searches()), len(fake.Lists())

			_, err = view.Search(context.Background(), k, index.Want{Files: 1})
			if isQueryError(err) || isRevError(err) {
				continue
			}

			if err != nil {
				t.Fatalf("search %q: %v", text, err)
			}

			searches := fake.Searches()
			if len(searches) != before+1 {
				t.Fatalf("search %q sent %d requests, want 1", text, len(searches)-before)
			}

			requireOnlyKeywordNodes(t, requireRestricted(t, searches[before].Query))

			for _, l := range fake.Lists()[lists:] {
				requireRestricted(t, l)
			}
		}
	})
}

func isQueryError(err error) bool {
	_, ok := errors.AsType[*index.QueryError](err)

	return ok
}

func TestEveryMethodIsRestricted(t *testing.T) {
	t.Parallel()
	view, fake := newView(t, index.Only(allowed))
	ctx := t.Context()

	_, err := view.Search(ctx, keyword(t, "type:symbol repo:forbidden rev:HEAD Needle"), index.Want{Files: 5})
	if err != nil {
		t.Fatal(err)
	}

	_, err = view.Read(ctx, forbidden, "main.go")
	if !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("read in a repository outside the scope: got %v, want ErrNotFound", err)
	}

	_, err = view.Paths(ctx, forbidden, "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = view.Repos(ctx, "forbidden")
	if err != nil {
		t.Fatal(err)
	}

	_, err = view.Named(ctx, keyword(t, "repo:forbidden Needle"))
	if err != nil {
		t.Fatal(err)
	}

	searches := fake.Searches()
	if len(searches) != 3 {
		t.Fatalf("got %d searches, want 3", len(searches))
	}

	for _, s := range searches {
		requireRestricted(t, s.Query)
	}

	lists := fake.Lists()
	if len(lists) != 3 {
		t.Fatalf("got %d lists, want 3", len(lists))
	}

	for _, l := range lists {
		requireRestricted(t, l)
	}
}

func TestEmptyScopeSendsNothing(t *testing.T) {
	t.Parallel()

	for name, scope := range map[string]index.Scope{
		"zero":             {},
		"only none":        index.Only(),
		"empty union":      index.Union(),
		"union of empties": index.Union(index.Scope{}, index.Only()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			view, fake := newView(t, scope)
			ctx := t.Context()

			hits, err := view.Search(ctx, keyword(t, "needle"), index.Want{Files: 5})
			if err != nil || len(hits.Files) != 0 || hits.FileCount != 0 {
				t.Errorf("search: got %+v, %v, want no hits", hits, err)
			}

			r, err := view.Named(ctx, keyword(t, "repo:allowed x"))
			if err != nil || len(r) != 0 {
				t.Errorf("named: got %v, %v", r, err)
			}

			_, err = view.Read(ctx, allowed, "main.go")
			if !errors.Is(err, index.ErrNotFound) {
				t.Errorf("read: got %v, want ErrNotFound", err)
			}

			p, err := view.Paths(ctx, allowed, "")
			if err != nil || len(p.Paths) != 0 {
				t.Errorf("paths: got %+v, %v", p, err)
			}

			r, err = view.Repos(ctx, "")
			if err != nil || len(r) != 0 {
				t.Errorf("repos: got %v, %v", r, err)
			}

			if n := fake.Requests(); n != 0 {
				t.Errorf("empty scope sent %d requests to Zoekt, want 0", n)
			}
		})
	}
}

// admits evaluates the repository restriction that Zoekt received for one
// repository name.
func admits(t *testing.T, q query.Q, repo string) bool {
	t.Helper()

	switch q := q.(type) {
	case *query.RepoSet:
		return q.Set[repo]
	case *query.Or:
		return slices.ContainsFunc(q.Children, func(c query.Q) bool { return admits(t, c, repo) })
	default:
		t.Fatalf("restriction %s is not made of reposets", q)

		return false
	}
}

func TestUnionRestrictsToEveryMemberAndNothingElse(t *testing.T) {
	t.Parallel()

	const other = "github.com/example/other"

	var answer string

	fake := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return &zoekt.SearchResult{Files: []zoekt.FileMatch{{Repository: answer, FileName: "a.go"}}}, nil
		},
	}
	scope := index.Union(index.Only(allowed), index.Scope{}, index.Only(other))
	view := index.New(fakezoekt.Dial(t, fake)).View(scope)

	for _, repo := range []string{allowed, other, forbidden} {
		answer = repo

		_, err := view.Search(t.Context(), keyword(t, "needle OR repo:forbidden"), index.Want{Files: 5})
		if repo == forbidden && !errors.Is(err, index.ErrOutOfScope) {
			t.Errorf("a hit in %s: got %v, want ErrOutOfScope", repo, err)
		}

		if repo != forbidden && err != nil {
			t.Errorf("a hit in %s: %v", repo, err)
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

	if !scope.Contains(allowed) || !scope.Contains(other) || scope.Contains(forbidden) {
		t.Errorf("Contains disagrees with the union of %s and %s", allowed, other)
	}

	if u := index.Union(index.Only(allowed), index.All()); !u.Contains(forbidden) {
		t.Error("a union with All must hold every repository")
	}
}

func TestAllScopeAddsNoRepositoryFilter(t *testing.T) {
	t.Parallel()

	got, err := sent(t, "needle OR secret")
	if err != nil {
		t.Fatal(err)
	}

	if want := `(or substr:"needle" substr:"secret")`; got != want {
		t.Errorf("Zoekt received %s under the default branch, want %s alone", got, want)
	}
}

func TestResponseOutsideTheScopeFailsTheCall(t *testing.T) {
	t.Parallel()

	leak := &zoekt.SearchResult{Files: []zoekt.FileMatch{
		{Repository: allowed, FileName: "a.go", Content: []byte("a")},
		{Repository: forbidden, FileName: "b.go", Content: []byte("b")},
	}}
	fake := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) { return leak, nil },
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: forbidden}}}}, nil
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
	ctx := t.Context()

	calls := map[string]func() error{
		"search": func() error {
			_, err := view.Search(ctx, keyword(t, "x"), index.Want{Files: 5})

			return err
		},
		"symbols": func() error {
			_, err := view.Search(ctx, keyword(t, "type:symbol X"), index.Want{Files: 5})

			return err
		},
		"named": func() error {
			_, err := view.Named(ctx, keyword(t, "X"))

			return err
		},
		"rev": func() error {
			_, err := view.Search(ctx, keyword(t, "repo:. rev:HEAD X"), index.Want{Files: 5})

			return err
		},
		"read": func() error {
			_, err := view.Read(ctx, allowed, "a.go")

			return err
		},
		"paths": func() error {
			_, err := view.Paths(ctx, allowed, "")

			return err
		},
		"repos": func() error {
			_, err := view.Repos(ctx, "")

			return err
		},
	}
	for name, call := range calls {
		err := call()
		if !errors.Is(err, index.ErrOutOfScope) {
			t.Errorf("%s: got %v, want ErrOutOfScope", name, err)
		}
	}
}

func TestQueryErrors(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return nil, status.Error(codes.InvalidArgument, "regexp too complex")
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())
	ctx := t.Context()

	local := map[string]func() error{
		"repos [": func() error {
			_, err := view.Repos(ctx, "[")

			return err
		},
	}
	for name, call := range local {
		err := call()
		if !isQueryError(err) {
			t.Errorf("%s: got %v, want a QueryError", name, err)
		}
	}

	if n := fake.Requests(); n != 0 {
		t.Errorf("queries that do not parse sent %d requests, want 0", n)
	}

	_, err := view.Search(ctx, keyword(t, "ok"), index.Want{Files: 5})

	qe, ok := errors.AsType[*index.QueryError](err)
	if !ok || qe.Msg != "regexp too complex" {
		t.Errorf("zoekt InvalidArgument: got %v, want QueryError with Zoekt's message", err)
	}
}

func TestOtherRPCErrorsAreNotQueryErrors(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return nil, status.Error(codes.Unavailable, "shards loading")
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())

	_, err := view.Search(t.Context(), keyword(t, "ok"), index.Want{Files: 5})
	if err == nil || isQueryError(err) || errors.Is(err, index.ErrNotFound) {
		t.Errorf("got %v, want a plain error", err)
	}
}

func TestSearchHits(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return &zoekt.SearchResult{
				FileCount: 12, MatchCount: 40, FilesSkipped: 3,
				Files: []zoekt.FileMatch{{
					Repository: allowed, FileName: "server.go", Language: "Go",
					LineMatches: []zoekt.LineMatch{
						{FileName: true, Line: []byte("server.go")},
						{
							LineNumber: 42, Line: []byte("func NewServer() {\r\n"),
							Before: []byte("\n// NewServer returns\n"), After: []byte("\treturn nil\n"),
							LineFragments: []zoekt.LineFragmentMatch{{SymbolInfo: &zoekt.Symbol{Sym: "NewServer", Kind: "func"}}},
						},
					},
				}},
			}, nil
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hits, err := view.Search(ctx, keyword(t, "NewServer"), index.Want{Files: 7, ContextLines: 1, Matches: 9})
	if err != nil {
		t.Fatal(err)
	}

	want := index.Hits{
		FileCount: 12, MatchCount: 40, Partial: true,
		Files: []index.File{{
			Repo: allowed, Path: "server.go", Language: "Go", NameMatch: true,
			Matches: []index.Match{{
				Line: 42, Text: "func NewServer() {", Kind: "func",
				Before: []string{"", "// NewServer returns"}, After: []string{"\treturn nil"},
			}},
		}},
	}
	if !equalHits(hits, want) {
		t.Errorf("got %+v\nwant %+v", hits, want)
	}

	opts := fake.Searches()[0].Opts
	if opts.MaxDocDisplayCount != 7 || opts.NumContextLines != 1 || opts.MaxMatchDisplayCount != 9 {
		t.Errorf(
			"Zoekt received MaxDocDisplayCount=%d NumContextLines=%d MaxMatchDisplayCount=%d, want 7, 1 and 9",
			opts.MaxDocDisplayCount,
			opts.NumContextLines,
			opts.MaxMatchDisplayCount,
		)
	}

	if opts.MaxWallTime <= 0 || opts.MaxWallTime >= 10*time.Second {
		t.Errorf("Zoekt received MaxWallTime=%s, want a bound inside the call's 10s deadline", opts.MaxWallTime)
	}
}

func equalHits(a, b index.Hits) bool {
	return a.FileCount == b.FileCount && a.MatchCount == b.MatchCount && a.Partial == b.Partial &&
		slices.EqualFunc(a.Files, b.Files, func(x, y index.File) bool {
			return x.Repo == y.Repo && x.Path == y.Path && x.Language == y.Language && x.NameMatch == y.NameMatch &&
				slices.EqualFunc(x.Matches, y.Matches, func(m, n index.Match) bool {
					return m.Line == n.Line && m.Text == n.Text && m.Kind == n.Kind &&
						slices.Equal(m.Before, n.Before) && slices.Equal(m.After, n.After)
				})
		})
}

func TestReadAndPaths(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{
		OnSearch: func(_ query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			if opts.Whole {
				return &zoekt.SearchResult{Files: []zoekt.FileMatch{{
					Repository: allowed, FileName: "cmd/main.go", Language: "Go", Version: "abc123", Content: []byte("package main\n"),
				}}}, nil
			}

			return &zoekt.SearchResult{
				FileCount: 3,
				Files: []zoekt.FileMatch{
					{Repository: allowed, FileName: "cmd/z.go"},
					{Repository: allowed, FileName: "cmd/a.go"},
					{Repository: allowed, FileName: "cmd/main.go"},
				},
			}, nil
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())

	doc, err := view.Read(t.Context(), allowed, "cmd/main.go")
	if err != nil {
		t.Fatal(err)
	}

	if doc.Path != "cmd/main.go" || doc.Version != "abc123" || string(doc.Content) != "package main\n" {
		t.Errorf("read: got %+v", doc)
	}

	paths, err := view.Paths(t.Context(), allowed, "cmd/")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"cmd/a.go", "cmd/main.go", "cmd/z.go"}; !slices.Equal(paths.Paths, want) || paths.Total != 3 {
		t.Errorf("paths: got %+v, want %v sorted", paths, want)
	}
}

func TestReposSortedWithBranches(t *testing.T) {
	t.Parallel()

	indexed := time.Date(2026, 11, 28, 4, 40, 0, 0, time.UTC)
	fake := &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{
				{Repository: zoekt.Repository{Name: "github.com/example/b"}},
				{
					Repository: zoekt.Repository{
						Name:       "github.com/example/a",
						HasSymbols: true,
						Branches:   []zoekt.RepositoryBranch{{Name: "HEAD", Version: "5d7595b"}},
					},
					IndexMetadata: zoekt.IndexMetadata{IndexTime: indexed},
					Stats:         zoekt.RepoStats{Documents: 58},
				},
			}}, nil
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())

	repos, err := view.Repos(t.Context(), "example")
	if err != nil {
		t.Fatal(err)
	}

	if len(repos) != 2 || repos[0].Name != "github.com/example/a" || repos[1].Name != "github.com/example/b" {
		t.Fatalf("got %+v, want a then b", repos)
	}

	a := repos[0]
	if !a.HasSymbols || a.Files != 58 || !a.IndexedAt.Equal(indexed) || len(a.Branches) != 1 ||
		a.Branches[0] != (index.Branch{Name: "HEAD", Version: "5d7595b"}) {
		t.Errorf("got %+v", a)
	}

	repo, ok := fake.Lists()[0].(*query.Repo)
	if !ok || repo.Regexp.String() != "example" {
		t.Errorf("Zoekt received %s, want repo:example", fake.Lists()[0])
	}
}
