package index_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

type testKeywordProvider struct {
	onPrepare func(index.IndexedHEAD, []string) (index.KeywordSelection, error)
}

func (p testKeywordProvider) RecognizesKeywordTerm(s string) bool {
	return strings.HasPrefix(s, "custom:")
}
func (p testKeywordProvider) KeywordHelp() string { return "a custom term" }
func (p testKeywordProvider) PrepareKeyword(_ context.Context, head index.IndexedHEAD, terms []string) (index.KeywordSelection, error) {
	return p.onPrepare(head, terms)
}

const keywordExactRepo = `repo:^github\.com/example/allowed$`

func TestProviderKeywordSyntax(t *testing.T) {
	p := testKeywordProvider{}
	for _, s := range []string{
		`type:symbol "custom:Term" OR /custom:Thing/`,
		`type:file repo:foo x OR -file:bar`,
		`"custom:Term"`,
	} {
		plain, e := index.ParseKeyword(s)
		got, req, err := index.ParseKeywordWithProvider(s, p)
		if e != nil || err != nil || req != nil || plain.Count() != got.Count() || plain.Symbols() != got.Symbols() {
			t.Fatalf("%q changed for an ordinary query: %v / %v, req=%v", s, e, err, req)
		}
	}
	for _, s := range []string{
		`custom:Term`,
		`repo:allowed custom:Term`,
		`repo:^github.com/example/allowed$ custom:Term`,
		keywordExactRepo + ` repo:^other$ custom:Term`,
		keywordExactRepo + ` -custom:Term`,
		keywordExactRepo + ` NOT custom:Term`,
		keywordExactRepo + ` (custom:Term)`,
		keywordExactRepo + ` type:symbol Needle custom:Term`,
		keywordExactRepo + ` hello OR world custom:Term`,
		keywordExactRepo + ` custom:Term /foo/`,
		keywordExactRepo + strings.Repeat(" custom:X", 65),
		keywordExactRepo + ` custom:` + strings.Repeat("x", 8192),
	} {
		if _, _, err := index.ParseKeywordWithProvider(s, p); err == nil {
			t.Errorf("accepted invalid provider query: %.100q", s)
		}
	}
	expr := keywordExactRepo + ` type:file count:2 /word[0-9]+/ "custom:Quoted" custom:One custom:Two`
	k, req, err := index.ParseKeywordWithProvider(expr, p)
	if err != nil || req == nil || req.Repo != allowed || !slices.Equal(req.Terms, []string{"custom:One", "custom:Two"}) || k.Count() != 2 || k.Symbols() {
		t.Fatalf("extended query: %+v %+v %v", k, req, err)
	}
	if _, _, err := index.ParseKeywordWithProvider(expr, nil); err == nil {
		t.Fatal("nil provider changed base filter handling")
	}
}

func TestProviderKeywordSearchBoundary(t *testing.T) {
	head := strings.Repeat("a", 40)
	content := []byte("first\r\nactual proof\n")
	path := "synthetic.txt"
	p := testKeywordProvider{onPrepare: func(got index.IndexedHEAD, terms []string) (index.KeywordSelection, error) {
		if got != (index.IndexedHEAD{Repo: allowed, Revision: head}) || !slices.Equal(terms, []string{"custom:Term"}) {
			return index.KeywordSelection{}, fmt.Errorf("unexpected provider input: %+v %q", got, terms)
		}
		return index.KeywordSelection{Paths: []string{path}, Partial: true, Anchors: func(p string, b []byte) ([]index.KeywordAnchor, error) {
			if p != path || !bytes.Equal(content, b) {
				return nil, errors.New("incorrect source")
			}
			return []index.KeywordAnchor{{Start: 7, End: 13, Kind: "test.custom"}}, nil
		}}, nil
	}}
	k, req, e := index.ParseKeywordWithProvider(keywordExactRepo+` proof custom:Term`, p)
	if e != nil {
		t.Fatal(e)
	}
	denied, deniedRPC := newView(t, index.Only(forbidden))
	if h, err := denied.SearchWithProvider(t.Context(), k, req, testKeywordProvider{}, index.Want{Files: 1}); err != nil || len(h.Files) != 0 || h.ProviderPartial || deniedRPC.Requests() != 0 {
		t.Fatalf("denied search contacted backend/provider: %v (%d requests)", err, deniedRPC.Requests())
	}
	view, rpc := newView(t, index.Only(allowed))
	listBranches := []zoekt.RepositoryBranch{{Name: "HEAD", Version: head}}
	rpc.OnList = func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: allowed, Branches: listBranches}}}}, nil
	}
	file := zoekt.FileMatch{Repository: allowed, FileName: path, Version: head, Branches: []string{"HEAD"}, Content: content, LineMatches: []zoekt.LineMatch{{LineNumber: 1, Line: []byte("first")}, {LineNumber: 2, Line: []byte("actual proof")}}}
	rpc.OnSearch = func(q query.Q, o *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		foundPaths, foundHead, foundText := false, false, false
		var walk func(query.Q)
		walk = func(q query.Q) {
			switch q := q.(type) {
			case *query.And:
				for _, c := range q.Children {
					walk(c)
				}
			case *query.Branch:
				foundHead = q.Pattern == "HEAD" && q.Exact
			case *query.FileNameSet:
				_, foundPaths = q.Set[path]
				foundPaths = foundPaths && len(q.Set) == 1
			case *query.Substring:
				foundText = q.Pattern == "proof"
			}
		}
		walk(q)
		if !foundPaths || !foundHead || !foundText || o.MaxDocDisplayCount != 1 || !o.Whole {
			return nil, fmt.Errorf("missing scoped search intersection/limit: %s %+v", q, o)
		}
		return &zoekt.SearchResult{Files: []zoekt.FileMatch{file}}, nil
	}
	want := index.Want{Files: 1}
	hits, err := view.SearchWithProvider(t.Context(), k, req, p, want)
	if err != nil || !hits.ProviderPartial || len(hits.Files) != 1 || len(hits.Files[0].Matches) != 2 ||
		hits.Files[0].Matches[0].Text != "actual proof" || hits.Files[0].Matches[0].Line != 2 || hits.Files[0].Matches[0].Kind != "test.custom" || hits.Files[0].Matches[1].Line != 1 {
		t.Fatalf("unexpected scoped hits: %+v %v", hits, err)
	}
	if _, err := view.Search(t.Context(), k, want); err == nil {
		t.Fatal("base search widened extended query")
	}
	bogus := *req
	bogus.Terms = []string{"custom:Other"}
	if _, err := view.SearchWithProvider(t.Context(), k, &bogus, p, want); err == nil {
		t.Fatal("accepted mutated request")
	}
	file.Version = strings.Repeat("b", 40)
	if _, err := view.SearchWithProvider(t.Context(), k, req, p, want); err == nil {
		t.Fatal("returned stale revision")
	}
	file.Version = head
	file.FileName = "not-a-candidate.txt"
	if _, err := view.SearchWithProvider(t.Context(), k, req, p, want); err == nil {
		t.Fatal("returned a non-candidate")
	}
	file.FileName = path
	file.Branches = []string{"OTHER", "HEAD"}
	if _, err := view.SearchWithProvider(t.Context(), k, req, p, want); err == nil {
		t.Fatal("accepted version from another branch")
	}
	listBranches = append(listBranches, listBranches[0])
	if _, err := view.SearchWithProvider(t.Context(), k, req, testKeywordProvider{}, want); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("ambiguous HEAD: %v", err)
	}
	listBranches = []zoekt.RepositoryBranch{{Name: "HEAD", Version: "short"}}
	if _, err := view.SearchWithProvider(t.Context(), k, req, testKeywordProvider{}, want); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("short HEAD: %v", err)
	}
	listBranches = []zoekt.RepositoryBranch{{Name: "main", Version: head}}
	if _, err := view.SearchWithProvider(t.Context(), k, req, testKeywordProvider{}, want); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("missing HEAD: %v", err)
	}
	listBranches = []zoekt.RepositoryBranch{{Name: "HEAD", Version: head}}
	for _, paths := range [][]string{{"../deceptive"}, make([]string, 2049), {strings.Repeat("x", (1<<20)+1)}} {
		bad := testKeywordProvider{onPrepare: func(index.IndexedHEAD, []string) (index.KeywordSelection, error) {
			return index.KeywordSelection{Paths: paths}, nil
		}}
		before := len(rpc.Searches())
		if _, err := view.SearchWithProvider(t.Context(), k, req, bad, want); err == nil || len(rpc.Searches()) != before {
			t.Fatalf("invalid paths reached Zoekt: %v", err)
		}
	}
}
