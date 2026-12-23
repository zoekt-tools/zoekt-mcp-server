package tools_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

func answer(res *zoekt.SearchResult) *fakezoekt.Server {
	return &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) { return res, nil },
	}
}

func line(n int, text, before, after string) zoekt.LineMatch {
	return zoekt.LineMatch{LineNumber: n, Line: []byte(text + "\n"), Before: []byte(before), After: []byte(after)}
}

func TestKeywordSearchCompactsAndAnnouncesWhatItLeftOut(t *testing.T) {
	t.Parallel()

	server := line(42, "func NewServer() *Server {", "// NewServer returns a server.\n", "\ts := &Server{}\n")
	server.LineFragments = []zoekt.LineFragmentMatch{{SymbolInfo: &zoekt.Symbol{Sym: "NewServer", Kind: "func"}}}
	zoekt := answer(&zoekt.SearchResult{
		FileCount: 3, MatchCount: 9,
		Files: []zoekt.FileMatch{
			{Repository: "github.com/org/api", FileName: "internal/server.go", LineMatches: []zoekt.LineMatch{
				server,
				line(10, "func init() {", "\n", "}\n"),
				line(99, "NewServer()", "", ""),
			}},
			{Repository: "github.com/org/docs", FileName: "NewServer.md", LineMatches: []zoekt.LineMatch{
				{FileName: true, Line: []byte("NewServer.md")},
			}},
		},
	})
	h := newHarness(t, zoekt, func(host *tools.Host) { host.Limits.MatchesPerFile = 2 })

	got := h.call(t, tools.KeywordSearch, map[string]any{"query": "NewServer"}, false)

	want := `9 matches in 3 files.

github.com/org/api internal/server.go
9-
10: func init() {
11- }
--
41- // NewServer returns a server.
42: func NewServer() *Server {  [func]
43- 	s := &Server{}
... 1 more matching line in this file

github.com/org/docs NewServer.md
(the path matches)

Showing 2 of 3 files. Narrow the query, for example with repo: or file:, to see the rest.`
	if got != want {
		t.Errorf("got:\n%s\n\nwant:\n%s", got, want)
	}

	rec := h.last(t, 0)
	if rec.Facts.Results != 2 || !rec.Facts.Truncated ||
		strings.Join(rec.Facts.Repos, ",") != "github.com/org/api,github.com/org/docs" {
		t.Errorf("facts = %+v, want 2 shown files from both repositories, truncated", rec.Facts)
	}
}

func TestKeywordSearchCutsLongLinesAndStopsAtTheOutputLimit(t *testing.T) {
	t.Parallel()

	files := make([]zoekt.FileMatch, 0, 50)
	for i := range 50 {
		files = append(files, zoekt.FileMatch{
			Repository: "github.com/org/api", FileName: fmt.Sprintf("gen/%02d.go", i),
			LineMatches: []zoekt.LineMatch{line(1, strings.Repeat("é", 400), "", "")},
		})
	}

	h := newHarness(t, answer(&zoekt.SearchResult{FileCount: 50, MatchCount: 50, Files: files}), func(host *tools.Host) {
		host.Limits.Files = 50
		host.Limits.LineBytes = 101
		host.Limits.OutputBytes = 2048
	})

	got := h.call(t, tools.KeywordSearch, map[string]any{"query": "é"}, false)
	if len(got) > 2048 {
		t.Errorf("result is %d bytes, over the 2048-byte limit", len(got))
	}

	if !strings.Contains(got, "1: "+strings.Repeat("é", 50)+" [cut 700 bytes]") {
		t.Errorf("a 800-byte line was not cut to 100 bytes on a rune boundary:\n%s", got)
	}

	shown := h.last(t, 0).Facts.Results
	if shown == 0 || shown >= 50 || !strings.Contains(got, "The output limit was reached.") ||
		!strings.Contains(got, fmt.Sprintf("Showing %d of 50 files.", shown)) {
		t.Errorf("want a cut announced after some files, got %d files:\n%s", shown, got)
	}
}

func TestKeywordSearchCountRaisesTheLimitsAndDropsContext(t *testing.T) {
	t.Parallel()

	zoekt := &fakezoekt.Server{}

	h := newHarness(t, zoekt, nil)
	for _, q := range []string{"x", "x count:500", "x count:5000", "count:all x"} {
		h.call(t, tools.KeywordSearch, map[string]any{"query": q}, false)
	}

	for i, want := range []struct{ files, matches, context int }{{15, 0, 1}, {500, 500, 0}, {1000, 1000, 0}, {1000, 1000, 0}} {
		o := zoekt.Searches()[i].Opts
		if o.MaxDocDisplayCount != want.files || o.MaxMatchDisplayCount != want.matches || o.NumContextLines != want.context {
			t.Errorf(
				"search %d: Zoekt was asked for %d files, %d matches and %d context lines, want %+v",
				i,
				o.MaxDocDisplayCount,
				o.MaxMatchDisplayCount,
				o.NumContextLines,
				want,
			)
		}
	}
}

func TestKeywordSearchCountShowsEveryMatchingLineOfAFile(t *testing.T) {
	t.Parallel()

	var matches []zoekt.LineMatch
	for i := 1; i <= 8; i++ {
		matches = append(matches, line(i, "TODO", "", ""))
	}

	h := newHarness(t, answer(&zoekt.SearchResult{FileCount: 1, MatchCount: 8, Files: []zoekt.FileMatch{
		{Repository: "github.com/org/api", FileName: "a.go", LineMatches: matches},
	}}), nil)

	got := h.call(t, tools.KeywordSearch, map[string]any{"query": "TODO count:8"}, false)
	if !strings.Contains(got, "\n8: TODO") || strings.Contains(got, "more matching") {
		t.Errorf("want all 8 lines of the file, got:\n%s", got)
	}
}

func TestKeywordSearchQueryErrorsSayHowToWriteTheQuery(t *testing.T) {
	t.Parallel()

	zoekt := &fakezoekt.Server{}

	h := newHarness(t, zoekt, nil)
	for i, q := range []string{`"panic(`, "/a(/", "(foo", "localhost:8080", "type:commit x", "rev:main x"} {
		got := h.call(t, tools.KeywordSearch, map[string]any{"query": q}, true)
		if !strings.HasPrefix(got, "invalid query: ") || !strings.Contains(got, `Words are literal text.`) {
			t.Errorf("query %q: got %q, want the error and how to write a query", q, got)
		}

		if rec := h.last(t, i); rec.Outcome != tools.ToolError {
			t.Errorf("query %q: outcome %s, want tool_error", q, rec.Outcome)
		}
	}

	if n := zoekt.Requests(); n != 0 {
		t.Errorf("queries that do not parse sent %d requests to Zoekt", n)
	}

	if got := h.call(t, tools.KeywordSearch, map[string]any{"query": "  "}, true); got != "query is empty" {
		t.Errorf("blank query: got %q", got)
	}
}

func TestKeywordSearchSendsMetacharactersAsText(t *testing.T) {
	t.Parallel()

	zoekt := &fakezoekt.Server{}

	h := newHarness(t, zoekt, nil)
	for i, tt := range []struct{ q, want string }{
		{`panic(`, "panic("},
		{`[]byte`, "[]byte"},
		{`"func ("`, "func ("},
		{`a.b*c`, "a.b*c"},
	} {
		h.call(t, tools.KeywordSearch, map[string]any{"query": tt.q}, false)

		var got []string

		query.VisitAtoms(zoekt.Searches()[i].Query, func(a query.Q) {
			switch a := a.(type) {
			case *query.Substring:
				got = append(got, a.Pattern)
			case *query.Regexp:
				got = append(got, "regex "+a.Regexp.String())
			}
		})

		if len(got) != 1 || got[0] != tt.want {
			t.Errorf("query %q: Zoekt received patterns %q, want only the substring %q", tt.q, got, tt.want)
		}
	}
}

func symbolsAnswer(res *zoekt.SearchResult, repos ...zoekt.Repository) *fakezoekt.Server {
	list := &zoekt.RepoList{}
	for _, r := range repos {
		list.Repos = append(list.Repos, &zoekt.RepoListEntry{Repository: r})
	}

	return &fakezoekt.Server{
		OnList:   func(query.Q) (*zoekt.RepoList, error) { return list, nil },
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) { return res, nil },
	}
}

func TestKeywordSearchTypeSymbolTellsNoDataFromNoMatch(t *testing.T) {
	t.Parallel()

	withSymbols := zoekt.Repository{Name: "github.com/org/api", HasSymbols: true}
	without := zoekt.Repository{Name: "github.com/org/legacy"}

	tests := []struct {
		name  string
		repos []zoekt.Repository
		want  string
	}{
		{
			name:  "no ctags anywhere",
			repos: []zoekt.Repository{without},
			want:  "No symbol data: the searched repositories were indexed without ctags, so type:symbol finds nothing in them. Search without type:symbol instead.",
		},
		{
			name:  "no ctags in some",
			repos: []zoekt.Repository{withSymbols, without},
			want:  "No matching symbol in the 1 repository with symbol data. 1 repository has no symbol data, so a search without type:symbol may still find it there: github.com/org/legacy.",
		},
		{
			name:  "no match",
			repos: []zoekt.Repository{withSymbols},
			want:  "No matching symbol in 1 repository.",
		},
		{
			name: "no repositories",
			want: "No repositories to search.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, symbolsAnswer(&zoekt.SearchResult{}, tt.repos...), nil)
			if got := h.call(t, tools.KeywordSearch, map[string]any{"query": "type:symbol NewServer"}, false); got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestKeywordSearchTypeSymbolShowsDefinitionsAndWhatItCannotSearch(t *testing.T) {
	t.Parallel()

	def := line(88, "func NewServer(opts ...Option) (*Server, error) {", "// NewServer starts nothing.\n", "")
	def.LineFragments = []zoekt.LineFragmentMatch{{SymbolInfo: &zoekt.Symbol{Sym: "NewServer", Kind: "func"}}}
	fake := symbolsAnswer(&zoekt.SearchResult{
		FileCount:  1,
		MatchCount: 1,
		Files: []zoekt.FileMatch{
			{Repository: "github.com/org/kit", FileName: "grpc/grpc.go", LineMatches: []zoekt.LineMatch{def}},
		},
	}, zoekt.Repository{Name: "github.com/org/kit", HasSymbols: true}, zoekt.Repository{Name: "github.com/org/legacy"})
	h := newHarness(t, fake, nil)
	got := h.call(t, tools.KeywordSearch, map[string]any{"query": "type:symbol repo:org NewServer"}, false)

	want := `1 match in 1 file.

github.com/org/kit grpc/grpc.go
87- // NewServer starts nothing.
88: func NewServer(opts ...Option) (*Server, error) {  [func]

1 repository has no symbol data, so a search without type:symbol may still find it there: github.com/org/legacy.`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	sym := false

	query.VisitAtoms(fake.Searches()[0].Query, func(a query.Q) {
		_, ok := a.(*query.Symbol)
		sym = sym || ok
	})

	if !sym {
		t.Errorf("Zoekt received %s, want a symbol query", fake.Searches()[0].Query)
	}

	if l := fake.Lists(); len(l) != 1 || !strings.Contains(l[0].String(), "repo:(?i)org") {
		t.Errorf("the repositories without symbol data were listed with %v, want the query's repo: filter", l)
	}
}

func TestDefaultLimitsShowThreeLinesPerFileAndCutAt256Bytes(t *testing.T) {
	t.Parallel()

	var matches []zoekt.LineMatch
	for i := 1; i <= 5; i++ {
		matches = append(matches, line(i*10, strings.Repeat("a", 300), "", ""))
	}

	h := newHarness(t, answer(&zoekt.SearchResult{FileCount: 1, MatchCount: 5, Files: []zoekt.FileMatch{
		{Repository: "github.com/org/api", FileName: "a.go", LineMatches: matches},
	}}), nil)

	got := h.call(t, tools.KeywordSearch, map[string]any{"query": "a"}, false)
	if !strings.Contains(got, "30: "+strings.Repeat("a", 256)+" [cut 44 bytes]") || strings.Contains(got, "\n40:") ||
		!strings.Contains(got, "... 2 more matching lines in this file") {
		t.Errorf("want three 256-byte lines and two counted, got:\n%s", got)
	}
}
