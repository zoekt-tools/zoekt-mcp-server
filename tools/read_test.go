package tools_test

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

func numberedFile(lines int) []byte {
	var b strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}

	return []byte(b.String())
}

func fileServer(content []byte) *fakezoekt.Server {
	return &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
			Name: "github.com/org/api", Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: "5d7595b526e3fe79"}},
		}}}}, nil
	}, OnSearch: func(q query.Q, _ *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		var names []string

		query.VisitAtoms(q, func(a query.Q) {
			if s, ok := a.(*query.FileNameSet); ok {
				for n := range s.Set {
					names = append(names, n)
				}
			}
		})

		if !slices.Equal(names, []string{"cmd/main.go"}) {
			return &zoekt.SearchResult{}, nil
		}

		return &zoekt.SearchResult{Files: []zoekt.FileMatch{{
			Repository: "github.com/org/api", FileName: "cmd/main.go", Version: "5d7595b526e3fe79", Content: content,
		}}}, nil
	}}
}

func TestReadFileReturnsLineRangesWithAResumeHint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, fileServer(numberedFile(1000)), nil)

	tests := []struct {
		args        map[string]any
		first, last int
		footer      string
	}{
		{args: map[string]any{}, first: 1, last: 500, footer: "Showing lines 1-500 of 1000. Continue with startLine=501."},
		{
			args:   map[string]any{"startLine": 401, "endLine": 410},
			first:  401,
			last:   410,
			footer: "Showing lines 401-410 of 1000. Continue with startLine=411.",
		},
		{args: map[string]any{"startLine": 995}, first: 995, last: 1000, footer: "Showing lines 995-1000 of 1000."},
		{
			args:   map[string]any{"startLine": 10, "endLine": 5000},
			first:  10,
			last:   509,
			footer: "Showing lines 10-509 of 1000. Continue with startLine=510.",
		},
	}
	for i, tt := range tests {
		args := map[string]any{"repo": "github.com/org/api", "path": "/cmd/main.go"}
		maps.Copy(args, tt.args)
		got := h.call(t, tools.ReadFile, args, false)

		parts := strings.Split(got, "\n\n")
		if len(parts) != 3 {
			t.Fatalf("%v: want header, lines and footer, got:\n%s", tt.args, got)
		}

		if parts[0] != "github.com/org/api cmd/main.go at HEAD 5d7595b, 1000 lines." {
			t.Errorf("%v: header %q", tt.args, parts[0])
		}

		lines := strings.Split(parts[1], "\n")
		if lines[0] != fmt.Sprintf("%d: line %d", tt.first, tt.first) ||
			lines[len(lines)-1] != fmt.Sprintf("%d: line %d", tt.last, tt.last) ||
			len(lines) != tt.last-tt.first+1 {
			t.Errorf("%v: got lines %q to %q, want %d to %d", tt.args, lines[0], lines[len(lines)-1], tt.first, tt.last)
		}

		if parts[2] != tt.footer {
			t.Errorf("%v: footer %q, want %q", tt.args, parts[2], tt.footer)
		}

		if rec := h.last(t, i); rec.Facts.Results != tt.last-tt.first+1 || !rec.Facts.Truncated {
			t.Errorf("%v: facts %+v", tt.args, rec.Facts)
		}
	}
}

func TestReadFileWholeSmallFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, fileServer([]byte("package main\n\nfunc main() {}\n")), nil)
	got := h.call(t, tools.ReadFile, map[string]any{"repo": "github.com/org/api", "path": "cmd/main.go"}, false)

	want := "github.com/org/api cmd/main.go at HEAD 5d7595b, 3 lines.\n\n1: package main\n2: \n3: func main() {}"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}

	if rec := h.last(t, 0); rec.Facts.Truncated || rec.Facts.Results != 3 {
		t.Errorf("facts %+v, want 3 lines, not truncated", rec.Facts)
	}
}

func TestReadFileAtTheIndexedRevision(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fileServer([]byte("package main\n")), nil)
	for _, rev := range []string{"HEAD", "5d7595b", "5D7595B526E3FE79"} {
		got := h.call(
			t,
			tools.ReadFile,
			map[string]any{"repo": "github.com/org/api", "path": "cmd/main.go", "revision": rev},
			false,
		)
		if !strings.HasSuffix(got, "\n1: package main") {
			t.Errorf("revision %s: got %q", rev, got)
		}
	}
}

func TestReadFileOutputLimitMovesTheResumePoint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, fileServer(numberedFile(1000)), func(host *tools.Host) { host.Limits.OutputBytes = 1024 })
	got := h.call(t, tools.ReadFile, map[string]any{"repo": "github.com/org/api", "path": "cmd/main.go"}, false)

	shown := h.last(t, 0).Facts.Results
	if shown == 0 || shown >= 500 || !strings.HasSuffix(got, fmt.Sprintf("Continue with startLine=%d.", shown+1)) {
		t.Errorf("want fewer than 500 lines and a resume hint after the last one, got %d lines:\n%s", shown, got)
	}
}

func TestReadFileMistakesAreToolErrors(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fileServer(numberedFile(10)), nil)
	for args, want := range map[string]string{
		`{"repo":"github.com/org/api","path":"cmd/other.go"}`:                          "no file cmd/other.go in github.com/org/api at HEAD; list_files shows the paths and list_repos the repository names",
		`{"repo":"github.com/org/api","path":"cmd/main.go","startLine":11}`:            "startLine 11 is past the end of cmd/main.go, which has 10 lines",
		`{"repo":"github.com/org/api","path":"cmd/main.go","startLine":5,"endLine":4}`: "endLine 4 is before startLine 5",
		`{"repo":"github.com/org/api","path":"cmd/main.go","startLine":-1}`:            "startLine and endLine count from 1",
		`{"repo":"github.com/org/api","path":"cmd/main.go","revision":"main"}`:         "revision main does not name the indexed commit of github.com/org/api: the index holds only HEAD, at commit 5d7595b. Omit revision to use it",
		`{"repo":"","path":"cmd/main.go"}`:                                             "repo and path are required",
	} {
		if got := h.call(t, tools.ReadFile, jsonArgs(args), true); got != want {
			t.Errorf("%s: got %q, want %q", args, got, want)
		}
	}
}

// pathsServer answers a path query as Zoekt does, with the paths that its
// file pattern matches, and counts total of them, of which it returns all
// when total is 0.
func pathsServer(total int, paths ...string) *fakezoekt.Server {
	return &fakezoekt.Server{OnSearch: func(q query.Q, _ *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		var re *regexp.Regexp

		query.VisitAtoms(q, func(a query.Q) {
			if r, ok := a.(*query.Regexp); ok && r.FileName {
				re = regexp.MustCompile(r.Regexp.String())
			}
		})

		res := &zoekt.SearchResult{}

		for _, p := range paths {
			if re == nil || re.MatchString(p) {
				res.Files = append(res.Files, zoekt.FileMatch{Repository: "github.com/org/api", FileName: p})
			}
		}

		res.FileCount = max(total, len(res.Files))

		return res, nil
	}}
}

var tree = []string{"go.mod", "cmd/sub/x.go", "README.md", "internal/config/c.go", "cmd/a.go", "cmd/sub/y.go"}

func TestListFilesShowsOneDirectoryWithDirectoriesFirst(t *testing.T) {
	t.Parallel()

	h := newHarness(t, pathsServer(0, tree...), nil)
	for _, tt := range []struct {
		args map[string]any
		want string
	}{
		{
			args: map[string]any{"repo": "github.com/org/api"},
			want: "2 directories and 2 files in github.com/org/api at HEAD.\n\ncmd/\ninternal/\nREADME.md\ngo.mod",
		},
		{
			args: map[string]any{"repo": "github.com/org/api", "path": "/cmd/"},
			want: "1 directory and 1 file in github.com/org/api under cmd/ at HEAD.\n\ncmd/sub/\ncmd/a.go",
		},
		{
			args: map[string]any{"repo": "github.com/org/api", "path": "internal"},
			want: "1 directory in github.com/org/api under internal/ at HEAD.\n\ninternal/config/",
		},
		{
			args: map[string]any{"repo": "github.com/org/api", "path": "cmd/sub", "revision": "HEAD"},
			want: "2 files in github.com/org/api under cmd/sub/ at HEAD.\n\ncmd/sub/x.go\ncmd/sub/y.go",
		},
		{
			args: map[string]any{"repo": "github.com/org/api", "path": "cmd", "recursive": true},
			want: "3 files in github.com/org/api under cmd/ at HEAD.\n\ncmd/a.go\ncmd/sub/x.go\ncmd/sub/y.go",
		},
		{
			args: map[string]any{"repo": "github.com/org/api", "path": "docs"},
			want: "No indexed files in github.com/org/api under docs/. Check the path with list_files on its parent directory.",
		},
	} {
		if got := h.call(t, tools.ListFiles, tt.args, false); got != tt.want {
			t.Errorf("%v: got %q\nwant %q", tt.args, got, tt.want)
		}
	}

	rec := h.audit()[0]
	if rec.Facts.Results != 4 || rec.Facts.Truncated || len(rec.Facts.Repos) != 1 {
		t.Errorf("facts %+v, want 4 entries of one repository, not truncated", rec.Facts)
	}

	empty := newHarness(t, pathsServer(0), nil)
	if got := empty.call(
		t,
		tools.ListFiles,
		map[string]any{"repo": "org/api"},
		false,
	); got != "No indexed files in org/api. Check the repository name with list_repos." {
		t.Errorf("no paths: got %q", got)
	}
}

func TestListFilesSaysWhatItLeftOut(t *testing.T) {
	t.Parallel()
	capped := newHarness(t, pathsServer(0, tree...), func(host *tools.Host) { host.Limits.Entries = 3 })

	got := capped.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api"}, false)
	if want := "2 directories and 2 files in github.com/org/api at HEAD.\n\ncmd/\ninternal/\nREADME.md\n\nShowing the first 3 of 4 entries. List a subdirectory to see the rest."; got != want {
		t.Errorf("entry cap: got %q\nwant %q", got, want)
	}

	if rec := capped.last(t, 0); rec.Facts.Results != 3 || !rec.Facts.Truncated {
		t.Errorf("facts %+v, want 3 shown and truncated", rec.Facts)
	}

	got = capped.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api", "recursive": true}, false)
	if !strings.HasSuffix(got, "Showing the first 3 of 6 paths. List a subdirectory to see the rest.") {
		t.Errorf("recursive entry cap: got %q", got)
	}

	subset := newHarness(t, pathsServer(20000, tree...), nil)

	got = subset.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api"}, false)
	if !strings.HasSuffix(
		got,
		"20000 files are under this path, more than Zoekt returns at once, so this listing may miss entries. List a subdirectory.",
	) {
		t.Errorf("an arbitrary subset: got %q", got)
	}

	if rec := subset.last(t, 0); !rec.Facts.Truncated {
		t.Errorf("facts %+v, want truncated", rec.Facts)
	}

	got = subset.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api", "recursive": true}, false)
	if !strings.Contains(
		got,
		"Showing 6 of 20000 paths. The repository has too many to sort, so these are not the first ones; list a subdirectory.",
	) {
		t.Errorf("recursive arbitrary subset: got %q", got)
	}
}

func TestListFilesRevisionIsTheIndexedHEAD(t *testing.T) {
	t.Parallel()

	server := pathsServer(0, tree...)
	server.OnList = fileServer(nil).OnList
	h := newHarness(t, server, nil)

	got := h.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api", "revision": "main"}, true)
	if want := "revision main does not name the indexed commit of github.com/org/api: the index holds only HEAD, at commit 5d7595b. Omit revision to use it"; got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}

	h.call(t, tools.ListFiles, map[string]any{"repo": "github.com/org/api", "revision": "5d7595b"}, false)
}

func TestListRepos(t *testing.T) {
	t.Parallel()

	indexed := time.Date(2026, 11, 28, 4, 33, 8, 0, time.UTC)
	list := &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{
		{
			Repository: zoekt.Repository{
				Name:     "github.com/org/legacy",
				Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: "a505dade3bb5"}},
			},
			IndexMetadata: zoekt.IndexMetadata{IndexTime: indexed},
			Stats:         zoekt.RepoStats{Documents: 1},
		},
		{
			Repository: zoekt.Repository{
				Name:       "github.com/org/api",
				HasSymbols: true,
				Branches:   []zoekt.RepositoryBranch{{Name: "HEAD", Version: "5d7595b526e3"}},
				RawConfig:  map[string]string{"default-branch": "main"},
			},
			IndexMetadata: zoekt.IndexMetadata{IndexTime: indexed},
			Stats:         zoekt.RepoStats{Documents: 58},
		},
	}}
	zoekt := &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) { return list, nil }}
	h := newHarness(t, zoekt, nil)
	got := h.call(t, tools.ListRepos, map[string]any{"query": ""}, false)

	want := `2 repositories.

github.com/org/api  HEAD@5d7595b  branch main  58 files  indexed 2026-11-28 04:33 UTC
github.com/org/legacy  HEAD@a505dad  1 file  indexed 2026-11-28 04:33 UTC  no symbols`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	got = h.call(t, tools.ListRepos, map[string]any{"query": "", "limit": 1}, false)
	if !strings.HasSuffix(got, "Showing 1 of 2. Raise limit, up to 1000, or pass a longer query.") {
		t.Errorf("limit 1: got %q", got)
	}

	got = h.call(t, tools.ListRepos, map[string]any{"query": "Org/(API"}, false)
	if !strings.HasPrefix(got, "2 repositories contain Org/(API.") {
		t.Errorf("a query with regular expression characters: got %q", got)
	}

	lists := zoekt.Lists()
	if lists[0].String() != "TRUE" {
		t.Errorf("an empty query listed %s, want every repository", lists[0])
	}

	if re, ok := lists[2].(*query.Repo); !ok || !re.Regexp.MatchString("github.com/org/(api") ||
		re.Regexp.MatchString("github.com/org/api") {
		t.Errorf("query Org/(API listed %s, want a case-insensitive literal substring", lists[2])
	}
}

func TestListReposDefaultsTo50AndCapsAtTheServerLimit(t *testing.T) {
	t.Parallel()

	list := &zoekt.RepoList{}
	for i := range 60 {
		list.Repos = append(
			list.Repos,
			&zoekt.RepoListEntry{Repository: zoekt.Repository{Name: fmt.Sprintf("github.com/org/r%02d", i)}},
		)
	}

	h := newHarness(
		t,
		&fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) { return list, nil }},
		func(host *tools.Host) { host.Limits.Entries = 55 },
	)
	h.call(t, tools.ListRepos, map[string]any{"query": "r"}, false)
	h.call(t, tools.ListRepos, map[string]any{"query": "r", "limit": 5000}, false)

	if got := h.audit(); got[0].Facts.Results != 50 || got[1].Facts.Results != 55 {
		t.Errorf(
			"showed %d and %d repositories, want the default 50 and the cap 55",
			got[0].Facts.Results,
			got[1].Facts.Results,
		)
	}
}
