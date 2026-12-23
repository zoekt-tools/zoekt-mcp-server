package index_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const (
	headSHA1   = "0123456789abcdef0123456789abcdef01234567"
	headSHA1V2 = "fedcba9876543210fedcba9876543210fedcba98"
	headSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func repoListWithHEAD(repo, commit string) *zoekt.RepoList {
	return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
		Name:      repo,
		Branches:  []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
		RawConfig: map[string]string{"default-branch": "main"},
	}}}}
}

func TestHEADResolution(t *testing.T) {
	t.Parallel()

	t.Run("out of scope does not contact zoekt", func(t *testing.T) {
		t.Parallel()
		view, fake := newView(t, index.Only(allowed))
		_, err := view.HEAD(t.Context(), forbidden, "")
		if !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
		if fake.Requests() != 0 {
			t.Errorf("sent %d requests to Zoekt, want 0", fake.Requests())
		}
	})

	t.Run("accepts sha-1 and sha-256 commits and validates revision", func(t *testing.T) {
		t.Parallel()
		for _, commit := range []string{headSHA1, headSHA256} {
			fake := &fakezoekt.Server{
				OnList: func(query.Q) (*zoekt.RepoList, error) {
					return repoListWithHEAD(allowed, commit), nil
				},
			}
			view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))

			got, err := view.HEAD(t.Context(), allowed, "main")
			if err != nil {
				t.Fatalf("commit %s: %v", commit, err)
			}
			want := index.IndexedHEAD{Repo: allowed, Commit: commit}
			if got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}

			got, err = view.HEAD(t.Context(), allowed, commit[:7])
			if err != nil || got != want {
				t.Errorf("prefix rev: got %+v, %v", got, err)
			}

			_, err = view.HEAD(t.Context(), allowed, "deadbeef")
			if _, ok := errors.AsType[*index.RevError](err); !ok {
				t.Errorf("wrong rev: got %v, want *RevError", err)
			}
		}
	})

	t.Run("rejects missing, duplicate, or malformed head", func(t *testing.T) {
		t.Parallel()
		cases := map[string]*zoekt.RepoList{
			"no repos": {},
			"two repos": {Repos: []*zoekt.RepoListEntry{
				{Repository: zoekt.Repository{Name: allowed, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: headSHA1}}}},
				{Repository: zoekt.Repository{Name: allowed + "2", Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: headSHA1}}}},
			}},
			"wrong repo name": repoListWithHEAD(allowed+"2", headSHA1),
			"no head branch": {Repos: []*zoekt.RepoListEntry{
				{Repository: zoekt.Repository{Name: allowed, Branches: []zoekt.RepositoryBranch{{Name: "main", Version: headSHA1}}}},
			}},
			"two head branches": {Repos: []*zoekt.RepoListEntry{
				{Repository: zoekt.Repository{Name: allowed, Branches: []zoekt.RepositoryBranch{
					{Name: "HEAD", Version: headSHA1},
					{Name: "HEAD", Version: headSHA1V2},
				}}},
			}},
			"uppercase hex": repoListWithHEAD(allowed, strings.ToUpper(headSHA1)),
			"short hex":     repoListWithHEAD(allowed, headSHA1[:12]),
		}
		for name, list := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				fake := &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) { return list, nil }}
				view := index.New(fakezoekt.Dial(t, fake)).View(index.All())
				if _, err := view.HEAD(t.Context(), allowed, ""); !errors.Is(err, index.ErrNotFound) {
					t.Errorf("got %v, want ErrNotFound", err)
				}
			})
		}
	})
}

func TestSearchFilesValidationAndQueryRejection(t *testing.T) {
	t.Parallel()
	view, fake := newView(t, index.Only(allowed))
	head := index.IndexedHEAD{Repo: allowed, Commit: headSHA1}
	t.Cleanup(func() {
		if fake.Requests() != 0 {
			t.Errorf("validation failures sent %d requests to Zoekt, want 0", fake.Requests())
		}
	})

	t.Run("out of scope head returns errnotfound without calling zoekt", func(t *testing.T) {
		t.Parallel()
		_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  index.IndexedHEAD{Repo: forbidden, Commit: headSHA1},
			Paths: []string{"main.go"},
		}, index.Want{Files: 5})
		if !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	t.Run("invalid commit returns errnotfound without calling zoekt", func(t *testing.T) {
		t.Parallel()
		_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  index.IndexedHEAD{Repo: allowed, Commit: "not-a-commit"},
			Paths: []string{"main.go"},
		}, index.Want{Files: 5})
		if !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	t.Run("empty paths returns empty hits without calling zoekt", func(t *testing.T) {
		t.Parallel()
		hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{HEAD: head}, index.Want{Files: 5})
		if err != nil || len(hits.Files) != 0 || hits.FileCount != 0 {
			t.Fatalf("got %+v, %v, want empty hits", hits, err)
		}
	})

	badPaths := []string{
		"",
		".",
		"..",
		"../secret.go",
		"a/../b.go",
		"/abs.go",
		`win\path.go`,
		"a//b.go",
		"a/b/",
		"bad\x00.go",
		"bad\n.go",
		string([]byte{0xff, 0xfe}),
	}
	for _, p := range badPaths {
		t.Run(fmt.Sprintf("bad path %q", p), func(t *testing.T) {
			t.Parallel()
			_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{HEAD: head, Paths: []string{p}}, index.Want{Files: 5})
			if err == nil {
				t.Errorf("accepted invalid path %q", p)
			}
		})
	}

	t.Run("too many paths", func(t *testing.T) {
		t.Parallel()
		many := make([]string, 2049)
		for i := range many {
			many[i] = fmt.Sprintf("f%d.go", i)
		}
		if _, err := view.SearchFiles(t.Context(), index.FileSearchRequest{HEAD: head, Paths: many}, index.Want{Files: 5}); err == nil {
			t.Error("accepted >2048 paths")
		}
	})

	t.Run("total path bytes cap", func(t *testing.T) {
		t.Parallel()
		big := make([]string, 1025)
		seg := strings.Repeat("a", 1024)
		for i := range big {
			big[i] = fmt.Sprintf("%s/%d", seg, i)
		}
		if _, err := view.SearchFiles(t.Context(), index.FileSearchRequest{HEAD: head, Paths: big}, index.Want{Files: 5}); err == nil {
			t.Error("accepted >1 MiB of paths")
		}
	})

	badQueries := []struct {
		name  string
		query string
	}{
		{name: "repo filter", query: "repo:other needle"},
		{name: "negated dash repo filter", query: "-repo:other needle"},
		{name: "negated not repo filter", query: "NOT repo:other needle"},
		{name: "rev filter", query: "repo:allowed rev:HEAD needle"},
		{name: "symbol search", query: "type:symbol NewServer"},
		{name: "numeric count filter", query: "count:10 needle"},
		{name: "all count filter", query: "count:all needle"},
	}
	for _, tt := range badQueries {
		t.Run("rejected query "+tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
				HEAD:  head,
				Paths: []string{"main.go"},
				Query: tt.query,
			}, index.Want{Files: 5})
			if !isQueryError(err) {
				t.Errorf("query %q: got %v, want *QueryError", tt.query, err)
			}
		})
	}
}

func TestSearchFilesQueryShapeAndLimits(t *testing.T) {
	t.Parallel()
	fake := &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return repoListWithHEAD(allowed, headSHA1), nil
		},
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return &zoekt.SearchResult{
				FileCount: 1, MatchCount: 1,
				Files: []zoekt.FileMatch{{
					Repository: allowed,
					FileName:   "cmd/main.go",
					Version:    headSHA1,
					Branches:   []string{"HEAD"},
					LineMatches: []zoekt.LineMatch{
						{LineNumber: 5, Line: []byte("func main() {}\n")},
					},
				}},
			}, nil
		},
	}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
	head := index.IndexedHEAD{Repo: allowed, Commit: headSHA1}

	hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
		HEAD:     head,
		Paths:    []string{"cmd/main.go", "pkg/lib.go"},
		Query:    "main",
		MaxFiles: 5,
	}, index.Want{Files: 15, ContextLines: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits.Files) != 1 || hits.Files[0].Path != "cmd/main.go" {
		t.Fatalf("unexpected hits: %+v", hits)
	}

	searches := fake.Searches()
	if len(searches) != 1 {
		t.Fatalf("got %d searches, want 1", len(searches))
	}
	if searches[0].Opts.MaxDocDisplayCount != 5 || searches[0].Opts.Whole {
		t.Errorf("opts = %+v, want MaxDocDisplayCount=5 Whole=false", searches[0].Opts)
	}
	inner := requireRestricted(t, searches[0].Query)
	and, ok := inner.(*query.And)
	if !ok || len(and.Children) != 4 {
		t.Fatalf("inner query = %s, want 4-way AND (reposet, branch, filenameset, keyword)", inner)
	}
	fns, ok := and.Children[2].(*query.FileNameSet)
	if !ok || !maps.Equal(fns.Set, map[string]struct{}{"cmd/main.go": {}, "pkg/lib.go": {}}) {
		t.Errorf("FileNameSet = %v", and.Children[2])
	}

	// Verify 100-file cap even when Want.Files and MaxFiles exceed 100.
	if _, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
		HEAD:     head,
		Paths:    []string{"cmd/main.go"},
		MaxFiles: 500,
	}, index.Want{Files: 500}); err != nil {
		t.Fatal(err)
	}
	if got := fake.Searches()[1].Opts.MaxDocDisplayCount; got != 100 {
		t.Errorf("capped MaxDocDisplayCount = %d, want 100", got)
	}
}

func TestSearchFilesFailsClosedOnDriftAndMismatches(t *testing.T) {
	t.Parallel()
	head := index.IndexedHEAD{Repo: allowed, Commit: headSHA1}

	t.Run("head changes during search returns errnotfound", func(t *testing.T) {
		t.Parallel()
		var listCalls atomic.Int32
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) {
				if listCalls.Add(1) == 1 {
					return repoListWithHEAD(allowed, headSHA1), nil
				}
				return repoListWithHEAD(allowed, headSHA1V2), nil
			},
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{
					FileCount: 1,
					Files: []zoekt.FileMatch{{
						Repository: allowed, FileName: "a.go", Version: headSHA1, Branches: []string{"HEAD"},
					}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		resolved, err := view.HEAD(t.Context(), allowed, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = view.SearchFiles(t.Context(), index.FileSearchRequest{HEAD: resolved, Paths: []string{"a.go"}}, index.Want{Files: 5})
		if !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	cases := map[string]*zoekt.SearchResult{
		"exceeds limit": {
			Files: []zoekt.FileMatch{
				{Repository: allowed, FileName: "a.go", Version: headSHA1},
				{Repository: allowed, FileName: "b.go", Version: headSHA1},
			},
		},
		"wrong repo": {
			Files: []zoekt.FileMatch{{Repository: forbidden, FileName: "a.go", Version: headSHA1}},
		},
		"wrong version": {
			Files: []zoekt.FileMatch{{Repository: allowed, FileName: "a.go", Version: headSHA1V2}},
		},
		"unrequested path": {
			Files: []zoekt.FileMatch{{Repository: allowed, FileName: "other.go", Version: headSHA1}},
		},
		"subrepo name": {
			Files: []zoekt.FileMatch{{Repository: allowed, FileName: "a.go", Version: headSHA1, SubRepositoryName: "sub"}},
		},
		"subrepo path": {
			Files: []zoekt.FileMatch{{Repository: allowed, FileName: "a.go", Version: headSHA1, SubRepositoryPath: "sub"}},
		},
		"non-head branch": {
			Files: []zoekt.FileMatch{{Repository: allowed, FileName: "a.go", Version: headSHA1, Branches: []string{"release"}}},
		},
	}
	for name, res := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &fakezoekt.Server{
				OnList:   func(query.Q) (*zoekt.RepoList, error) { return repoListWithHEAD(allowed, headSHA1), nil },
				OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) { return res, nil },
			}
			view := index.New(fakezoekt.Dial(t, fake)).View(index.All())
			_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
				HEAD:     head,
				Paths:    []string{"a.go", "b.go"},
				MaxFiles: 1,
			}, index.Want{Files: 5})
			if err == nil {
				t.Errorf("%s: expected error, got nil", name)
			}
		})
	}
}

func TestSearchFilesAnnotations(t *testing.T) {
	t.Parallel()
	head := index.IndexedHEAD{Repo: allowed, Commit: headSHA1}
	content := []byte("package main\r\n\r\nfunc alpha() {}\r\nfunc beta() {}\r\n")
	wantSum := sha256.Sum256(content)
	wantHex := hex.EncodeToString(wantSum[:])
	alphaIdx := bytes.Index(content, []byte("alpha"))
	betaIdx := bytes.Index(content, []byte("beta"))

	t.Run("sends digests only, deduplicates, merges without duplicating lexical lines", func(t *testing.T) {
		t.Parallel()
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) {
				return repoListWithHEAD(allowed, headSHA1), nil
			},
			OnSearch: func(_ query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				if !opts.Whole {
					t.Error("expected Whole=true when Annotate callback is set")
				}
				return &zoekt.SearchResult{
					FileCount: 1, MatchCount: 1,
					Files: []zoekt.FileMatch{{
						Repository: allowed,
						FileName:   "main.go",
						Version:    headSHA1,
						Content:    content,
						LineMatches: []zoekt.LineMatch{
							{LineNumber: 3, Line: []byte("func alpha() {}\r\n")},
						},
					}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		var gotDigests []index.FileDigest
		hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  head,
			Paths: []string{"main.go"},
			Query: "alpha",
			Annotate: func(_ context.Context, digests []index.FileDigest) (map[string][]index.Annotation, error) {
				gotDigests = digests
				return map[string][]index.Annotation{
					"main.go": {
						{Start: alphaIdx, End: alphaIdx + 5, Kind: "def"},
						{Start: betaIdx, End: betaIdx + 4, Kind: "call.site"},
						{Start: betaIdx, End: betaIdx + 4, Kind: "call.site"}, // duplicate
						{Start: betaIdx + 1, End: betaIdx + 3, Kind: "ref"},   // same line
					},
				}, nil
			},
		}, index.Want{Files: 5, ContextLines: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotDigests) != 1 || gotDigests[0] != (index.FileDigest{Path: "main.go", SHA256: wantHex, Size: len(content)}) {
			t.Fatalf("digests = %+v, want sha256=%s size=%d", gotDigests, wantHex, len(content))
		}
		if hits.MatchCount != 2 {
			t.Errorf("MatchCount = %d, want 2", hits.MatchCount)
		}
		matches := hits.Files[0].Matches
		if len(matches) != 2 {
			t.Fatalf("got %d matches (%+v), want 2", len(matches), matches)
		}
		if matches[0].Line != 3 || matches[0].Kind != "def" {
			t.Errorf("match[0] = %+v, want line 3 with kind def", matches[0])
		}
		if matches[1].Line != 4 || matches[1].Text != "func beta() {}" || matches[1].Kind != "call.site" || !slices.Equal(matches[1].Before, []string{"func alpha() {}"}) {
			t.Errorf("match[1] = %+v", matches[1])
		}
	})

	t.Run("places annotated lines before lexical matches", func(t *testing.T) {
		t.Parallel()
		src := []byte("retry 1\nretry 2\nretry 3\nretry 4\nos.Open(name)\n")
		retry4Idx := bytes.Index(src, []byte("retry 4"))
		openIdx := bytes.Index(src, []byte("os.Open"))
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) {
				return repoListWithHEAD(allowed, headSHA1), nil
			},
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{
					FileCount: 1, MatchCount: 4,
					Files: []zoekt.FileMatch{{
						Repository: allowed,
						FileName:   "open.go",
						Version:    headSHA1,
						Content:    src,
						LineMatches: []zoekt.LineMatch{
							{LineNumber: 1, Line: []byte("retry 1\n")},
							{LineNumber: 2, Line: []byte("retry 2\n")},
							{LineNumber: 3, Line: []byte("retry 3\n")},
							{LineNumber: 4, Line: []byte("retry 4\n")},
						},
					}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  head,
			Paths: []string{"open.go"},
			Query: "retry",
			Annotate: func(context.Context, []index.FileDigest) (map[string][]index.Annotation, error) {
				return map[string][]index.Annotation{
					"open.go": {
						{Start: openIdx, End: openIdx + 7, Kind: "call"},
						{Start: retry4Idx, End: retry4Idx + 7, Kind: "ref"},
					},
				}, nil
			},
		}, index.Want{Files: 5})
		if err != nil {
			t.Fatal(err)
		}
		if hits.MatchCount != 5 {
			t.Errorf("MatchCount = %d, want 5", hits.MatchCount)
		}
		gotLines := make([]int, len(hits.Files[0].Matches))
		for i, m := range hits.Files[0].Matches {
			gotLines[i] = m.Line
		}
		wantLines := []int{5, 4, 1, 2, 3}
		if !slices.Equal(gotLines, wantLines) {
			t.Fatalf("match line order = %v, want %v", gotLines, wantLines)
		}
		if hits.Files[0].Matches[0].Kind != "call" || hits.Files[0].Matches[1].Kind != "ref" {
			t.Errorf("first two kinds = [%q, %q], want [call, ref]", hits.Files[0].Matches[0].Kind, hits.Files[0].Matches[1].Kind)
		}
	})

	t.Run("caps rendered line at 2048 bytes and preserves valid utf-8", func(t *testing.T) {
		t.Parallel()
		longLine := append([]byte(strings.Repeat("é", 1500)), '\n')
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) { return repoListWithHEAD(allowed, headSHA1), nil },
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{
					FileCount: 1,
					Files:     []zoekt.FileMatch{{Repository: allowed, FileName: "u.go", Version: headSHA1, Content: longLine}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  head,
			Paths: []string{"u.go"},
			Annotate: func(context.Context, []index.FileDigest) (map[string][]index.Annotation, error) {
				return map[string][]index.Annotation{"u.go": {{Start: 0, End: 2}}}, nil
			},
		}, index.Want{Files: 5})
		if err != nil {
			t.Fatal(err)
		}
		got := hits.Files[0].Matches[0].Text
		if len(got) > 2048 || !utf8.ValidString(got) {
			t.Errorf("line len=%d valid=%v", len(got), utf8.ValidString(got))
		}
	})

	t.Run("extracts before and after context across line boundaries", func(t *testing.T) {
		t.Parallel()
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) { return repoListWithHEAD(allowed, headSHA1), nil },
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{
					FileCount: 1,
					Files:     []zoekt.FileMatch{{Repository: allowed, FileName: "main.go", Version: headSHA1, Content: content}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		hits, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  head,
			Paths: []string{"main.go"},
			Annotate: func(context.Context, []index.FileDigest) (map[string][]index.Annotation, error) {
				return map[string][]index.Annotation{
					"main.go": {
						{Start: 0, End: 7, Kind: "pkg"},
						{Start: alphaIdx, End: alphaIdx + 5, Kind: "def"},
					},
				}, nil
			},
		}, index.Want{Files: 5, ContextLines: 2})
		if err != nil {
			t.Fatal(err)
		}
		matches := hits.Files[0].Matches
		if len(matches) != 2 {
			t.Fatalf("got %d matches, want 2", len(matches))
		}
		if matches[0].Line != 1 || matches[0].Before != nil || !slices.Equal(matches[0].After, []string{"", "func alpha() {}"}) {
			t.Errorf("match[0] = %+v", matches[0])
		}
		if matches[1].Line != 3 || !slices.Equal(matches[1].Before, []string{"package main", ""}) || !slices.Equal(matches[1].After, []string{"func beta() {}"}) {
			t.Errorf("match[1] = %+v", matches[1])
		}
	})

	t.Run("rejects invalid annotations and oversized content", func(t *testing.T) {
		t.Parallel()
		badAnnotations := map[string]map[string][]index.Annotation{
			"unrequested path":     {"other.go": {{Start: 0, End: 1}}},
			"negative start":       {"main.go": {{Start: -1, End: 1}}},
			"empty range":          {"main.go": {{Start: 2, End: 2}}},
			"past eof":             {"main.go": {{Start: 0, End: len(content) + 1}}},
			"multi-line":           {"main.go": {{Start: 0, End: alphaIdx}}},
			"bad kind char":        {"main.go": {{Start: alphaIdx, End: alphaIdx + 5, Kind: "bad kind!"}}},
			"kind too long":        {"main.go": {{Start: alphaIdx, End: alphaIdx + 5, Kind: strings.Repeat("a", 33)}}},
			"too many annotations": {"main.go": make([]index.Annotation, 65)},
		}
		for i := range badAnnotations["too many annotations"]["main.go"] {
			badAnnotations["too many annotations"]["main.go"][i] = index.Annotation{Start: 0, End: 1}
		}
		for name, annotations := range badAnnotations {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				fake := &fakezoekt.Server{
					OnList: func(query.Q) (*zoekt.RepoList, error) { return repoListWithHEAD(allowed, headSHA1), nil },
					OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
						return &zoekt.SearchResult{
							FileCount: 1,
							Files:     []zoekt.FileMatch{{Repository: allowed, FileName: "main.go", Version: headSHA1, Content: content}},
						}, nil
					},
				}
				view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
				_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
					HEAD:  head,
					Paths: []string{"main.go"},
					Annotate: func(context.Context, []index.FileDigest) (map[string][]index.Annotation, error) {
						return annotations, nil
					},
				}, index.Want{Files: 5})
				if err == nil {
					t.Errorf("%s: expected error, got nil", name)
				}
			})
		}

		// File content > 1 MiB when Annotate != nil.
		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) { return repoListWithHEAD(allowed, headSHA1), nil },
			OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return &zoekt.SearchResult{
					FileCount: 1,
					Files:     []zoekt.FileMatch{{Repository: allowed, FileName: "big.go", Version: headSHA1, Content: make([]byte, (1<<20)+1)}},
				}, nil
			},
		}
		view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
		_, err := view.SearchFiles(t.Context(), index.FileSearchRequest{
			HEAD:  head,
			Paths: []string{"big.go"},
			Annotate: func(context.Context, []index.FileDigest) (map[string][]index.Annotation, error) {
				t.Fatal("Annotate should not be called when content exceeds cap")
				return map[string][]index.Annotation{}, nil
			},
		}, index.Want{Files: 5})
		if err == nil {
			t.Error("expected error for >1 MiB content with Annotate")
		}
	})
}
