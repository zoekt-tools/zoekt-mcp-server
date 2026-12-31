package tools_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/protobuf/proto"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

type fakeFile struct {
	repo    string
	path    string
	version string
	content string
}

func makeZoektCorpus(files []fakeFile, repos []*zoekt.RepoListEntry, onKeyword func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error)) *fakezoekt.Server {
	byKey := make(map[string]fakeFile, len(files))
	for _, f := range files {
		byKey[f.repo+"\x00"+f.path] = f
	}
	return &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: repos}, nil
		},
		OnSearch: func(q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			if opts != nil && opts.Whole {
				var targetRepo, targetPath string
				query.VisitAtoms(q, func(a query.Q) {
					switch x := a.(type) {
					case *query.RepoSet:
						if len(x.Set) == 1 {
							for r := range x.Set {
								targetRepo = r
							}
						}
					case *query.FileNameSet:
						for p := range x.Set {
							targetPath = p
						}
					}
				})
				if f, ok := byKey[targetRepo+"\x00"+targetPath]; ok {
					return &zoekt.SearchResult{
						FileCount: 1,
						Files: []zoekt.FileMatch{{
							Repository: f.repo,
							FileName:   f.path,
							Version:    f.version,
							Content:    []byte(f.content),
						}},
					}, nil
				}
				return &zoekt.SearchResult{}, nil
			}
			if onKeyword != nil {
				return onKeyword(q, opts)
			}
			return &zoekt.SearchResult{}, nil
		},
	}
}

func makeOcc(line, startCol, endCol int32, sym string, roles scippb.SymbolRole) *scippb.Occurrence {
	occ := &scippb.Occurrence{
		Symbol:      sym,
		SymbolRoles: int32(roles),
	}
	occ.SetSourceRange(scippb.Range{
		Start: scippb.Position{Line: line, Character: startCol},
		End:   scippb.Position{Line: line, Character: endCol},
	})
	return occ
}

func makeOccWithEnclosing(line, startCol, endCol, encStartLine, encEndLine int32, sym string, roles scippb.SymbolRole) *scippb.Occurrence {
	occ := makeOcc(line, startCol, endCol, sym, roles)
	occ.SetEnclosingSourceRange(scippb.Range{
		Start: scippb.Position{Line: encStartLine, Character: 0},
		End:   scippb.Position{Line: encEndLine, Character: 1},
	})
	return occ
}

func writeSCIPIndexFile(t *testing.T, dir, name string, idx *scippb.Index) string {
	t.Helper()
	raw, err := proto.Marshal(idx)
	if err != nil {
		t.Fatalf("marshal scip: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write scip: %v", err)
	}
	return p
}

func buildTestSCIP(t *testing.T, inputs []scip.RepoInput) *tools.SCIP {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "scip.sqlite")
	if _, err := scip.CompactFiles(t.Context(), dbPath, inputs); err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}
	st, err := tools.OpenSCIPFile(t.Context(), dbPath, tools.SCIPOptions{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenSCIPFile: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSCIPConditionalRegistrationAndLimits(t *testing.T) {
	t.Parallel()

	wantToolsOrder := []tools.Tool{
		tools.KeywordSearch,
		tools.ReadFile,
		tools.ListFiles,
		tools.ListRepos,
		tools.GoToDefinition,
		tools.FindReferences,
	}
	if !slices.Equal(tools.Tools(), wantToolsOrder) {
		t.Fatalf("Tools() = %v, want %v", tools.Tools(), wantToolsOrder)
	}

	hNoSCIP := newHarness(t, &fakezoekt.Server{}, nil)
	res, err := hNoSCIP.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	wantBase := []string{"keyword_search", "list_files", "list_repos", "read_file"}
	if !slices.Equal(names, wantBase) {
		t.Fatalf("without SCIP: tools = %v, want %v", names, wantBase)
	}

	scipStore, err := tools.OpenSCIPDir(t.Context(), t.TempDir(), tools.SCIPOptions{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scipStore.Close() })

	hWithSCIP := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
		host.SCIP = scipStore
	})
	res, err = hWithSCIP.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names = names[:0]
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	wantAll := []string{"find_references", "go_to_definition", "keyword_search", "list_files", "list_repos", "read_file"}
	if !slices.Equal(names, wantAll) {
		t.Fatalf("with SCIP: tools = %v, want %v", names, wantAll)
	}

	conn := fakezoekt.Dial(t, &fakezoekt.Server{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	err = tools.Register(srv, conn, tools.Host{
		Identify: local,
		Policy:   tools.AllowAll,
		Audit:    func(context.Context, tools.Record) {},
		SCIP:     &tools.SCIP{},
		Limits:   tools.Limits{Definitions: -1, References: -1, SnippetFiles: -1},
	})
	for _, want := range []string{"Host.SCIP", "Definitions", "References", "SnippetFiles"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Register error = %v, want it to name %s", err, want)
		}
	}
}

func TestSCIPSchemaRejectsExtraFields(t *testing.T) {
	t.Parallel()
	scipStore, err := tools.OpenSCIPDir(t.Context(), t.TempDir(), tools.SCIPOptions{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scipStore.Close() })

	h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
		host.SCIP = scipStore
	})

	for _, extra := range []string{"line", "column", "offset"} {
		for _, tool := range []tools.Tool{tools.GoToDefinition, tools.FindReferences} {
			t.Run(string(tool)+"_extra_"+extra, func(t *testing.T) {
				t.Parallel()
				args := map[string]any{
					"repo":   "github.com/org/app",
					"path":   "main.go",
					"symbol": "Run",
					extra:    1,
				}
				text := h.call(t, tool, args, true)
				if !strings.Contains(text, "invalid arguments") {
					t.Errorf("%s with extra field %q: got %q, want invalid arguments", tool, extra, text)
				}
			})
		}
	}

	t.Run("go_to_definition_extra_limit", func(t *testing.T) {
		t.Parallel()
		args := map[string]any{"repo": "r", "path": "p", "symbol": "s", "limit": 5}
		if text := h.call(t, tools.GoToDefinition, args, true); !strings.Contains(text, "invalid arguments") {
			t.Errorf("go_to_definition with limit: got %q, want invalid arguments", text)
		}
	})
	t.Run("find_references_negative_limit", func(t *testing.T) {
		t.Parallel()
		args := map[string]any{"repo": "r", "path": "p", "symbol": "s", "limit": -1}
		if text := h.call(t, tools.FindReferences, args, true); !strings.Contains(text, "limit must not be negative") {
			t.Errorf("find_references with negative limit: got %q", text)
		}
	})
}

func TestSCIPGoToDefinitionAndFindReferences(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		libRepo     = "github.com/org/lib"
		appRepo     = "github.com/org/app"
		privateRepo = "github.com/org/private"
		noSCIPRepo  = "github.com/org/legacy"
		libCommit   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		appCommit   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		privateSHA  = "cccccccccccccccccccccccccccccccccccccccc"
		legacySHA   = "dddddddddddddddddddddddddddddddddddddddd"
		symLibV2    = "scip-go gomod github.com/org/lib v2.0.0 pkg/NewClient()."
		symLibV1    = "scip-go gomod github.com/org/lib v1.0.0 pkg/NewClient()."
		symCloseA   = "scip-go gomod github.com/org/lib v2.0.0 pkg/Conn#Close()."
		symCloseB   = "scip-go gomod github.com/org/lib v2.0.0 pkg/Pool#Close()."
		symExtFmt   = "scip-go gomod stdlib go1.27 fmt/Println()."
		symUnidxExt = "scip-go gomod example.com/ext v1.0.0 ext/Missing()."
		symPrivate  = "scip-go gomod github.com/org/private v1.0.0 vault/Open()."
		symLocal    = "local 0"
	)

	libContent := strings.Join([]string{
		"package pkg",
		"",
		"func NewClient(addr string) *Client {",
		"\tlocalVal := addr",
		"\treturn &Client{addr: localVal}",
		"}",
		"",
		"func (c *Conn) Close() error { return nil }",
		"func (p *Pool) Close() error { return nil }",
		"",
	}, "\n")

	appContent := strings.Join([]string{
		"package main",
		"",
		"func main() {",
		"\tc := pkg.NewClient(\"127.0.0.1\")",
		"\t_ = c.Close()",
		"\t_ = p.Close()",
		"\tfmt.Println(c)",
		"\text.Missing()",
		"\tvault.Open()",
		"\t// 🦀 UTF-16 test: emoji before local",
		"\tvar _ = \"😀\" + localName",
		"}",
		"",
	}, "\n")

	legacyContent := "package legacy\n\nfunc LegacyFunc() {}\n"

	srcRoot := filepath.Join(tmp, "src")
	for _, f := range []struct{ repo, path, body string }{
		{libRepo, "pkg/client.go", libContent},
		{appRepo, "cmd/main.go", appContent},
	} {
		p := filepath.Join(srcRoot, filepath.FromSlash(f.repo), filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	libIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "pkg/client.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{
				{
					Symbol:                 symLibV2,
					DisplayName:            "NewClient",
					Kind:                   scippb.SymbolInformation_Function,
					SignatureDocumentation: &scippb.Signature{Text: "func NewClient(addr string) *Client"},
				},
				{
					Symbol:                 symCloseA,
					DisplayName:            "Close",
					SignatureDocumentation: &scippb.Signature{Text: "func (c *Conn) Close() error"},
				},
				{
					Symbol:                 symCloseB,
					DisplayName:            "Close",
					SignatureDocumentation: &scippb.Signature{Text: "func (p *Pool) Close() error"},
				},
			},
			Occurrences: []*scippb.Occurrence{
				makeOccWithEnclosing(2, 5, 14, 2, 5, symLibV2, scippb.SymbolRole_Definition),
				makeOcc(3, 1, 9, symLocal, scippb.SymbolRole_Definition),
				makeOcc(4, 22, 30, symLocal, scippb.SymbolRole_ReadAccess),
				makeOcc(7, 15, 20, symCloseA, scippb.SymbolRole_Definition),
				makeOcc(8, 15, 20, symCloseB, scippb.SymbolRole_Definition),
			},
		}},
	}

	appIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath:     "cmd/main.go",
			Language:         "Go",
			PositionEncoding: scippb.PositionEncoding_UTF16CodeUnitOffsetFromLineStart,
			Occurrences: []*scippb.Occurrence{
				makeOcc(3, 10, 19, symLibV1, scippb.SymbolRole_ReadAccess),
				makeOcc(4, 7, 12, symCloseA, scippb.SymbolRole_ReadAccess),
				makeOcc(5, 7, 12, symCloseB, scippb.SymbolRole_ReadAccess),
				makeOcc(6, 5, 12, symExtFmt, scippb.SymbolRole_ReadAccess),
				makeOcc(7, 5, 12, symUnidxExt, scippb.SymbolRole_ReadAccess),
				makeOcc(8, 7, 11, symPrivate, scippb.SymbolRole_ReadAccess),
				makeOcc(10, 16, 25, symLocal, scippb.SymbolRole_Definition),
			},
		}},
		ExternalSymbols: []*scippb.SymbolInformation{{
			Symbol:                 symExtFmt,
			DisplayName:            "Println",
			SignatureDocumentation: &scippb.Signature{Text: "func Println(a ...any) (n int, err error)"},
			Documentation:          []string{"Println formats using default formats."},
		}},
	}

	privateIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "vault/open.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symPrivate,
				DisplayName:            "Open",
				SignatureDocumentation: &scippb.Signature{Text: "func Open(vaultKey string)"},
				Documentation:          []string{"PRIVATE REPO DOC"},
			}},
			Occurrences: []*scippb.Occurrence{
				makeOcc(2, 5, 9, symPrivate, scippb.SymbolRole_Definition),
				makeOcc(4, 2, 11, symLibV2, scippb.SymbolRole_ReadAccess),
			},
		}},
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	scipStore := buildTestSCIP(t, []scip.RepoInput{
		{
			Name:          libRepo,
			CommitSHA:     libCommit,
			DefaultBranch: "main",
			IndexedAt:     now,
			GitHubRepoID:  101,
			SCIPPaths:     []string{writeSCIPIndexFile(t, tmp, "lib.scip", libIdx)},
			SourceDir:     filepath.Join(srcRoot, filepath.FromSlash(libRepo)),
		},
		{
			Name:          appRepo,
			CommitSHA:     appCommit,
			DefaultBranch: "main",
			IndexedAt:     now,
			GitHubRepoID:  102,
			SCIPPaths:     []string{writeSCIPIndexFile(t, tmp, "app.scip", appIdx)},
			SourceDir:     filepath.Join(srcRoot, filepath.FromSlash(appRepo)),
		},
		{
			Name:          privateRepo,
			CommitSHA:     privateSHA,
			DefaultBranch: "main",
			IndexedAt:     now,
			GitHubRepoID:  999,
			SCIPPaths:     []string{writeSCIPIndexFile(t, tmp, "private.scip", privateIdx)},
		},
	})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{
			{repo: libRepo, path: "pkg/client.go", version: libCommit, content: libContent},
			{repo: appRepo, path: "cmd/main.go", version: appCommit, content: appContent},
			{repo: noSCIPRepo, path: "legacy.go", version: legacySHA, content: legacyContent},
		},
		[]*zoekt.RepoListEntry{
			{Repository: zoekt.Repository{Name: libRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: libCommit}}, HasSymbols: true}, IndexMetadata: zoekt.IndexMetadata{IndexTime: now}},
			{Repository: zoekt.Repository{Name: appRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: "ffffffffffffffffffffffffffffffffffffffff"}}, HasSymbols: true}, IndexMetadata: zoekt.IndexMetadata{IndexTime: now}},
			{Repository: zoekt.Repository{Name: noSCIPRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: legacySHA}}, HasSymbols: true}, IndexMetadata: zoekt.IndexMetadata{IndexTime: now}},
		},
		func(_ query.Q, _ *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return &zoekt.SearchResult{
				FileCount:  1,
				MatchCount: 1,
				Files: []zoekt.FileMatch{{
					Repository: noSCIPRepo,
					FileName:   "legacy.go",
					LineMatches: []zoekt.LineMatch{{
						LineNumber:    3,
						Line:          []byte("func LegacyFunc() {}\n"),
						LineFragments: []zoekt.LineFragmentMatch{{SymbolInfo: &zoekt.Symbol{Kind: "func"}}},
					}},
				}},
			}, nil
		},
	)

	pubScope := tools.OnlyRepoGrants(
		tools.RepoGrant{Name: libRepo, CreatedAt: now.Add(-time.Hour), RepoID: 101},
		tools.RepoGrant{Name: appRepo, CreatedAt: now.Add(-time.Hour), RepoID: 102},
		tools.RepoGrant{Name: noSCIPRepo, CreatedAt: now.Add(-time.Hour), RepoID: 103},
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) {
		host.SCIP = scipStore
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: pubScope}, nil
		}
	})

	t.Run("cross-repo go_to_definition with version fallback", func(t *testing.T) {
		t.Parallel()
		got := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "/cmd/main.go",
			"symbol": "NewClient",
		}, false)
		for _, want := range []string{
			"1 definition for NewClient.",
			libRepo + " pkg/client.go:3:6",
			"version fallback",
			"3: func NewClient(addr string) *Client {",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("go_to_definition = %q, want %q", got, want)
			}
		}
	})

	t.Run("local symbol isolated per file including utf-16 positions", func(t *testing.T) {
		t.Parallel()
		gotLib := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   libRepo,
			"path":   "pkg/client.go",
			"symbol": "localVal",
		}, false)
		if !strings.Contains(gotLib, libRepo+" pkg/client.go:4:2") || !strings.Contains(gotLib, "4: \tlocalVal := addr") {
			t.Errorf("local def in lib = %q", gotLib)
		}

		gotApp := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "cmd/main.go",
			"symbol": "localName",
		}, false)
		if !strings.Contains(gotApp, appRepo+" cmd/main.go:11:17") {
			t.Errorf("UTF-16 local def in app = %q", gotApp)
		}

		gotLocalRefs := h.call(t, tools.FindReferences, map[string]any{
			"repo":   libRepo,
			"path":   "pkg/client.go",
			"symbol": "localVal",
		}, false)
		if !strings.Contains(gotLocalRefs, "1 reference for localVal.") || !strings.Contains(gotLocalRefs, "5: \treturn &Client{addr: localVal}") {
			t.Errorf("local refs = %q", gotLocalRefs)
		}
	})

	t.Run("multiple distinct symbols matching same name grouped without error", func(t *testing.T) {
		t.Parallel()
		got := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "cmd/main.go",
			"symbol": "Close",
		}, false)
		for _, want := range []string{
			"2 definitions for Close.",
			"Symbol: " + symCloseA,
			"Symbol: " + symCloseB,
			"8: func (c *Conn) Close() error { return nil }",
			"9: func (p *Pool) Close() error { return nil }",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("multi-symbol def = %q, missing %q", got, want)
			}
		}
	})

	t.Run("external vs out-of-scope private repo indistinguishable", func(t *testing.T) {
		t.Parallel()
		gotExt := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "cmd/main.go",
			"symbol": "Missing",
		}, false)
		gotSecret := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "cmd/main.go",
			"symbol": "Open",
		}, false)
		wantExt := "No definition found in accessible indexed repositories for Missing (external or unindexed dependency)."
		wantSecret := "No definition found in accessible indexed repositories for Open (external or unindexed dependency)."
		if gotExt != wantExt {
			t.Errorf("external = %q, want %q", gotExt, wantExt)
		}
		if gotSecret != wantSecret {
			t.Errorf("secret = %q, want %q (must match external template and leak no private doc)", gotSecret, wantSecret)
		}
		if strings.Contains(gotSecret, "PRIVATE REPO DOC") || strings.Contains(gotSecret, privateRepo) {
			t.Errorf("private repo leaked: %q", gotSecret)
		}

		gotFmt := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   appRepo,
			"path":   "cmd/main.go",
			"symbol": "Println",
		}, false)
		for _, want := range []string{
			"No definition found in accessible indexed repositories for Println (external or unindexed dependency).",
			"func Println(a ...any) (n int, err error)",
			"Println formats using default formats.",
		} {
			if !strings.Contains(gotFmt, want) {
				t.Errorf("external with doc = %q, missing %q", gotFmt, want)
			}
		}
	})

	t.Run("cross-repo find_references annotates version mismatch and hides secret repo", func(t *testing.T) {
		t.Parallel()
		got := h.call(t, tools.FindReferences, map[string]any{
			"repo":   libRepo,
			"path":   "pkg/client.go",
			"symbol": "NewClient",
		}, false)
		if !strings.Contains(got, "1 reference for NewClient.") {
			t.Errorf("refs header = %q", got)
		}
		if !strings.Contains(got, appRepo+" cmd/main.go") || !strings.Contains(got, "[v1.0.0]") {
			t.Errorf("refs missing appRepo or [v1.0.0]: %q", got)
		}
		if strings.Contains(got, privateRepo) {
			t.Errorf("private repo leaked in references: %q", got)
		}
	})

	t.Run("ctags fallback when repo has no scip index", func(t *testing.T) {
		t.Parallel()
		gotDef := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   noSCIPRepo,
			"path":   "legacy.go",
			"symbol": "LegacyFunc",
		}, false)
		if !strings.Contains(gotDef, "Note: approximate result from Zoekt ctags (no SCIP index for "+noSCIPRepo+").") || !strings.Contains(gotDef, "func LegacyFunc() {}") {
			t.Errorf("def fallback = %q", gotDef)
		}

		gotRef := h.call(t, tools.FindReferences, map[string]any{
			"repo":   noSCIPRepo,
			"path":   "legacy.go",
			"symbol": "LegacyFunc",
		}, false)
		if !strings.Contains(gotRef, "Note: approximate result from Zoekt ctags (no SCIP index for "+noSCIPRepo+").") || !strings.Contains(gotRef, "func LegacyFunc() {}") {
			t.Errorf("ref fallback = %q", gotRef)
		}
	})

	t.Run("missing file and missing symbol messages", func(t *testing.T) {
		t.Parallel()
		gotMissingFile := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   libRepo,
			"path":   "does/not/exist.go",
			"symbol": "NewClient",
		}, true)
		wantFileErr := "no file does/not/exist.go in " + libRepo + " at HEAD; list_files shows the paths and list_repos the repository names"
		if gotMissingFile != wantFileErr {
			t.Errorf("missing file = %q, want %q", gotMissingFile, wantFileErr)
		}

		gotMissingSym := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   libRepo,
			"path":   "pkg/client.go",
			"symbol": "NoSuchSymbol",
		}, false)
		if gotMissingSym != fmt.Sprintf("No symbol %q found in %s:%s.", "NoSuchSymbol", libRepo, "pkg/client.go") {
			t.Errorf("missing symbol = %q", gotMissingSym)
		}
	})

	t.Run("list_repos appends scip status tags", func(t *testing.T) {
		t.Parallel()
		got := h.call(t, tools.ListRepos, map[string]any{"query": ""}, false)
		for _, want := range []string{
			libRepo + "  HEAD@aaaaaaa",
			"scip@aaaaaaa",
			"scip@bbbbbbb (behind HEAD)",
			"no scip",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("list_repos = %q, missing %q", got, want)
			}
		}
		if strings.Contains(got, "scip@aaaaaaa (behind HEAD)") {
			t.Errorf("libRepo should not be marked behind HEAD: %q", got)
		}
	})
}

func TestSCIPCommitDriftOmitsMisleadingSnippet(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		repo     = "github.com/org/drift"
		oldSHA   = "1111111111111111111111111111111111111111"
		newSHA   = "2222222222222222222222222222222222222222"
		symHello = "scip-go gomod github.com/org/drift v1.0.0 pkg/Hello()."
	)

	oldContent := "package pkg\n\nfunc Hello() {}\n"
	driftedContent := "package pkg\n\n// line 3 is now completely different\n// shifted\nfunc Hello() {}\n"

	srcRoot := filepath.Join(tmp, "src")
	p := filepath.Join(srcRoot, filepath.FromSlash(repo), "pkg", "hello.go")
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(oldContent), 0o600); err != nil {
		t.Fatal(err)
	}

	idx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "pkg/hello.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symHello,
				DisplayName:            "Hello",
				SignatureDocumentation: &scippb.Signature{Text: "func Hello()"},
			}},
			Occurrences: []*scippb.Occurrence{
				makeOcc(2, 5, 10, symHello, scippb.SymbolRole_Definition),
			},
		}},
	}
	scipStore := buildTestSCIP(t, []scip.RepoInput{{
		Name:      repo,
		CommitSHA: oldSHA,
		IndexedAt: time.Now().UTC(),
		SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "drift.scip", idx)},
		SourceDir: filepath.Join(srcRoot, filepath.FromSlash(repo)),
	}})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{{repo: repo, path: "pkg/hello.go", version: newSHA, content: driftedContent}},
		[]*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: repo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: newSHA}}}}},
		nil,
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) { host.SCIP = scipStore })
	got := h.call(t, tools.GoToDefinition, map[string]any{
		"repo":   repo,
		"path":   "pkg/hello.go",
		"symbol": "Hello",
	}, false)
	if strings.Contains(got, "completely different") {
		t.Errorf("drifted snippet was shown despite token absence: %q", got)
	}
	for _, want := range []string{
		repo + " pkg/hello.go:3:6",
		"file changed since SCIP index at 1111111; source snippet omitted",
		"signature: func Hello()",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("drifted def = %q, missing %q", got, want)
		}
	}
}

func TestSCIPFindReferencesLimitsAndOutputBudget(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		repo   = "github.com/org/big"
		commit = "3333333333333333333333333333333333333333"
		symHit = "scip-go gomod github.com/org/big v1.0.0 big/Target()."
	)

	var content strings.Builder
	content.WriteString("package big\nfunc Target() {}\n")
	occs := []*scippb.Occurrence{
		makeOcc(1, 5, 11, symHit, scippb.SymbolRole_Definition),
	}
	for i := range 250 {
		lineNum := int32(i + 2)
		fmt.Fprintf(&content, "func caller%03d() { Target() // %s }\n", i, strings.Repeat("x", 150))
		occs = append(occs, makeOcc(lineNum, 19, 25, symHit, scippb.SymbolRole_ReadAccess))
	}

	idx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "big.go",
			Language:     "Go",
			Occurrences:  occs,
		}},
	}
	scipStore := buildTestSCIP(t, []scip.RepoInput{{
		Name:      repo,
		CommitSHA: commit,
		IndexedAt: time.Now().UTC(),
		SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "big.scip", idx)},
	}})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{{repo: repo, path: "big.go", version: commit, content: content.String()}},
		[]*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: repo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}}}}},
		nil,
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) { host.SCIP = scipStore })

	gotDefault := h.call(t, tools.FindReferences, map[string]any{
		"repo":   repo,
		"path":   "big.go",
		"symbol": "Target",
	}, false)
	if !strings.HasPrefix(gotDefault, "10 references for Target.") || !h.last(t, 0).Facts.Truncated {
		t.Errorf("default limit: got %q, facts=%+v", gotDefault[:min(len(gotDefault), 120)], h.last(t, 0).Facts)
	}

	gotCapped := h.call(t, tools.FindReferences, map[string]any{
		"repo":   repo,
		"path":   "big.go",
		"symbol": "Target",
		"limit":  500,
	}, false)
	if len(gotCapped) > 24<<10 {
		t.Errorf("output size = %d bytes, want <= %d", len(gotCapped), 24<<10)
	}
	if !strings.Contains(gotCapped, "The output limit was reached.") || !h.last(t, 1).Facts.Truncated {
		t.Errorf("expected output limit truncation notice, facts=%+v", h.last(t, 1).Facts)
	}
}

func TestSCIPAuditDoesNotLeakSensitiveFields(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		repo          = "github.com/org/audit"
		commit        = "4444444444444444444444444444444444444444"
		secretPath    = "secretdir/super_secret_file.go"
		secretSymbol  = "TopSecretIdentifier"
		secretSnippet = "SECRET_BODY_TOKEN_98765"
	)

	sym := "scip-go gomod github.com/org/audit v1.0.0 secretdir/" + secretSymbol + "()."
	content := "package secretdir\nfunc " + secretSymbol + "() { _ = \"" + secretSnippet + "\" }\n"

	idx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: secretPath,
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				makeOcc(1, 5, int32(5+len(secretSymbol)), sym, scippb.SymbolRole_Definition),
				makeOcc(1, 5, int32(5+len(secretSymbol)), sym, scippb.SymbolRole_ReadAccess),
			},
		}},
	}
	scipStore := buildTestSCIP(t, []scip.RepoInput{{
		Name:      repo,
		CommitSHA: commit,
		IndexedAt: time.Now().UTC(),
		SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "audit.scip", idx)},
	}})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{{repo: repo, path: secretPath, version: commit, content: content}},
		[]*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: repo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}}}}},
		nil,
	)

	var auditBuf bytes.Buffer
	auditLog := slog.New(slog.NewJSONHandler(&auditBuf, nil))
	h := newHarness(t, zoektSrv, func(host *tools.Host) {
		host.SCIP = scipStore
		orig := host.Audit
		host.Audit = func(ctx context.Context, r tools.Record) {
			orig(ctx, r)
			auditLog.LogAttrs(ctx, slog.LevelInfo, "tool call", r.LogAttrs()...)
		}
	})

	h.call(t, tools.GoToDefinition, map[string]any{"repo": repo, "path": secretPath, "symbol": secretSymbol}, false)
	h.call(t, tools.FindReferences, map[string]any{"repo": repo, "path": secretPath, "symbol": secretSymbol}, false)

	logged := auditBuf.String()
	for _, forbidden := range []string{secretPath, secretSymbol, secretSnippet} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("audit log leaked %q:\n%s", forbidden, logged)
		}
	}
	recs := h.audit()
	if len(recs) != 2 || recs[0].Facts.Results != 1 || !slices.Equal(recs[0].Facts.Repos, []string{repo}) || recs[1].Facts.Results != 1 {
		t.Errorf("unexpected audit records: %+v", recs)
	}
}

func TestSCIPSnippetFilesLimitAndMissingFile(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		repo   = "github.com/org/snips"
		commit = "5555555555555555555555555555555555555555"
		symHit = "scip-go gomod github.com/org/snips v1.0.0 pkg/Do()."
	)

	defContent := "package pkg\nfunc Do() {}\n"
	callerAContent := "package pkg\nfunc a() { Do() }\n"

	idx := &scippb.Index{
		Documents: []*scippb.Document{
			{
				RelativePath: "def.go",
				Language:     "Go",
				Occurrences:  []*scippb.Occurrence{makeOcc(1, 5, 7, symHit, scippb.SymbolRole_Definition)},
			},
			{
				RelativePath: "a_missing.go",
				Language:     "Go",
				Occurrences:  []*scippb.Occurrence{makeOcc(1, 11, 13, symHit, scippb.SymbolRole_ReadAccess)},
			},
			{
				RelativePath: "b_present.go",
				Language:     "Go",
				Occurrences:  []*scippb.Occurrence{makeOcc(1, 11, 13, symHit, scippb.SymbolRole_ReadAccess)},
			},
			{
				RelativePath: "c_omitted.go",
				Language:     "Go",
				Occurrences:  []*scippb.Occurrence{makeOcc(1, 11, 13, symHit, scippb.SymbolRole_ReadAccess)},
			},
		},
	}
	scipStore := buildTestSCIP(t, []scip.RepoInput{{
		Name:      repo,
		CommitSHA: commit,
		IndexedAt: time.Now().UTC(),
		SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "snips.scip", idx)},
	}})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{
			{repo: repo, path: "def.go", version: commit, content: defContent},
			{repo: repo, path: "b_present.go", version: commit, content: callerAContent},
			{repo: repo, path: "c_omitted.go", version: commit, content: callerAContent},
		},
		[]*zoekt.RepoListEntry{{
			Repository: zoekt.Repository{
				Name:     repo,
				Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
			},
		}},
		nil,
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) {
		host.SCIP = scipStore
		host.Limits = tools.Limits{SnippetFiles: 2}
	})

	got := h.call(t, tools.FindReferences, map[string]any{
		"repo":   repo,
		"path":   "def.go",
		"symbol": "Do",
	}, false)

	for _, want := range []string{
		"3 references for Do.",
		"file not found in Zoekt HEAD; SCIP index at 5555555; source snippet omitted",
		"2: func a() { Do() }",
		"2:12",
		"Source snippets were omitted after 2 unique files.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("find_references = %q, missing %q", got, want)
		}
	}
}

func TestSCIPMultiSymbolTruncation(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		repo   = "github.com/org/multi"
		commit = "6666666666666666666666666666666666666666"
		symA   = "scip-go gomod github.com/org/multi v1.0.0 pkg/A#Run()."
		symB   = "scip-go gomod github.com/org/multi v1.0.0 pkg/B#Run()."
		symC   = "scip-go gomod github.com/org/multi v1.0.0 pkg/C#Run()."
	)

	content := strings.Join([]string{
		"package pkg",
		"func (A) Run() {}",
		"func (B) Run() {}",
		"func (C) Run() {}",
		"func call(a A, b B, c C) {",
		"\ta.Run()",
		"\ta.Run()",
		"\tb.Run()",
		"\tc.Run()",
		"}",
		"",
	}, "\n")

	idx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "multi.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				makeOcc(1, 9, 12, symA, scippb.SymbolRole_Definition),
				makeOcc(2, 9, 12, symB, scippb.SymbolRole_Definition),
				makeOcc(3, 9, 12, symC, scippb.SymbolRole_Definition),
				makeOcc(5, 3, 6, symA, scippb.SymbolRole_ReadAccess),
				makeOcc(6, 3, 6, symA, scippb.SymbolRole_ReadAccess),
				makeOcc(7, 3, 6, symB, scippb.SymbolRole_ReadAccess),
				makeOcc(8, 3, 6, symC, scippb.SymbolRole_ReadAccess),
			},
		}},
	}
	scipStore := buildTestSCIP(t, []scip.RepoInput{{
		Name:      repo,
		CommitSHA: commit,
		IndexedAt: time.Now().UTC(),
		SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "multi.scip", idx)},
	}})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{{repo: repo, path: "multi.go", version: commit, content: content}},
		[]*zoekt.RepoListEntry{{
			Repository: zoekt.Repository{
				Name:     repo,
				Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
			},
		}},
		nil,
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) {
		host.SCIP = scipStore
		host.Limits = tools.Limits{Definitions: 1}
	})

	t.Run("go_to_definition stops after limit across multiple symbols", func(t *testing.T) {
		got := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   repo,
			"path":   "multi.go",
			"symbol": "Run",
		}, false)
		for _, want := range []string{
			"1 definition for Run.",
			"Showing at most 1 definitions; more exist.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("go_to_definition = %q, missing %q", got, want)
			}
		}
		if !h.last(t, 0).Facts.Truncated {
			t.Error("expected Facts.Truncated=true for truncated multi-symbol go_to_definition")
		}
	})

	t.Run("find_references breaks early once already truncated", func(t *testing.T) {
		got := h.call(t, tools.FindReferences, map[string]any{
			"repo":   repo,
			"path":   "multi.go",
			"symbol": "Run",
			"limit":  1,
		}, false)
		for _, want := range []string{
			"1 reference for Run.",
			"Showing at most 1 references; more exist.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("find_references = %q, missing %q", got, want)
			}
		}
		if !h.last(t, 1).Facts.Truncated {
			t.Error("expected Facts.Truncated=true for truncated multi-symbol find_references")
		}
	})
}

func TestSCIPRelationshipsGoToDefinitionAndFindReferences(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	const (
		apiRepo    = "github.com/org/api"
		implRepo   = "github.com/org/impl"
		appRepo    = "github.com/org/app"
		apiCommit  = "1111111111111111111111111111111111111111"
		implCommit = "2222222222222222222222222222222222222222"
		appCommit  = "3333333333333333333333333333333333333333"
		symStore   = "scip-go gomod github.com/org/api v1.0.0 api/Store#Get()."
		symMem     = "scip-go gomod github.com/org/impl v1.0.0 impl/MemStore#Get()."
		symDisk    = "scip-go gomod github.com/org/impl v1.0.0 impl/DiskStore#Get()."
	)

	apiContent := strings.Join([]string{
		"package api",
		"",
		"type Store interface {",
		"\tGet(k string) string",
		"}",
		"",
	}, "\n")

	implContent := strings.Join([]string{
		"package impl",
		"",
		"type MemStore struct{}",
		"func (m *MemStore) Get(k string) string {",
		"\treturn k",
		"}",
		"",
		"type DiskStore struct{}",
		"func (d *DiskStore) Get(k string) string {",
		"\treturn k",
		"}",
		"",
	}, "\n")

	appContent := strings.Join([]string{
		"package app",
		"",
		"func run(s api.Store, m *impl.MemStore) {",
		"\t_ = s.Get(\"x\")",
		"\t_ = m.Get(\"y\")",
		"}",
		"",
	}, "\n")

	apiIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "api/store.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symStore,
				DisplayName:            "Get",
				SignatureDocumentation: &scippb.Signature{Text: "Get(k string) string"},
			}},
			Occurrences: []*scippb.Occurrence{
				makeOcc(3, 1, 4, symStore, scippb.SymbolRole_Definition),
			},
		}},
	}

	implIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "impl/store.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{
				{
					Symbol:                 symMem,
					DisplayName:            "Get",
					SignatureDocumentation: &scippb.Signature{Text: "func (m *MemStore) Get(k string) string"},
					Relationships: []*scippb.Relationship{{
						Symbol:           symStore,
						IsImplementation: true,
						IsReference:      true,
					}},
				},
				{
					Symbol:                 symDisk,
					DisplayName:            "Get",
					SignatureDocumentation: &scippb.Signature{Text: "func (d *DiskStore) Get(k string) string"},
					Relationships: []*scippb.Relationship{{
						Symbol:           symStore,
						IsImplementation: true,
					}},
				},
			},
			Occurrences: []*scippb.Occurrence{
				makeOccWithEnclosing(3, 19, 22, 3, 5, symMem, scippb.SymbolRole_Definition),
				makeOccWithEnclosing(8, 20, 23, 8, 10, symDisk, scippb.SymbolRole_Definition),
			},
		}},
	}

	appIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "app/main.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				makeOcc(3, 7, 10, symStore, scippb.SymbolRole_ReadAccess),
				makeOcc(4, 7, 10, symMem, scippb.SymbolRole_ReadAccess),
			},
		}},
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	scipStore := buildTestSCIP(t, []scip.RepoInput{
		{Name: apiRepo, CommitSHA: apiCommit, IndexedAt: now, SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "api.scip", apiIdx)}},
		{Name: implRepo, CommitSHA: implCommit, IndexedAt: now, SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "impl.scip", implIdx)}},
		{Name: appRepo, CommitSHA: appCommit, IndexedAt: now, SCIPPaths: []string{writeSCIPIndexFile(t, tmp, "app.scip", appIdx)}},
	})

	zoektSrv := makeZoektCorpus(
		[]fakeFile{
			{repo: apiRepo, path: "api/store.go", version: apiCommit, content: apiContent},
			{repo: implRepo, path: "impl/store.go", version: implCommit, content: implContent},
			{repo: appRepo, path: "app/main.go", version: appCommit, content: appContent},
		},
		[]*zoekt.RepoListEntry{
			{Repository: zoekt.Repository{Name: apiRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: apiCommit}}}},
			{Repository: zoekt.Repository{Name: implRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: implCommit}}}},
			{Repository: zoekt.Repository{Name: appRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: appCommit}}}},
		},
		nil,
	)

	h := newHarness(t, zoektSrv, func(host *tools.Host) {
		host.SCIP = scipStore
	})

	t.Run("go_to_definition renders implementations section with snippets", func(t *testing.T) {
		got := h.call(t, tools.GoToDefinition, map[string]any{
			"repo":   apiRepo,
			"path":   "api/store.go",
			"symbol": "Get",
		}, false)
		for _, want := range []string{
			"1 definition for Get.",
			apiRepo + " api/store.go:4:2",
			"Implementations:",
			implRepo + " impl/store.go:4:20",
			"func (m *MemStore) Get(k string) string",
			implRepo + " impl/store.go:9:21",
			"func (d *DiskStore) Get(k string) string",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("go_to_definition = %q, missing %q", got, want)
			}
		}
		facts := h.last(t, 0).Facts
		if facts.Results != 3 || facts.Truncated {
			t.Errorf("Facts = %+v, want Results=3 Truncated=false", facts)
		}
		if !slices.Equal(facts.Repos, []string{apiRepo, implRepo}) {
			t.Errorf("Facts.Repos = %v, want [%s %s]", facts.Repos, apiRepo, implRepo)
		}
	})

	t.Run("find_references expands related interface callers without extra marker", func(t *testing.T) {
		got := h.call(t, tools.FindReferences, map[string]any{
			"repo":   implRepo,
			"path":   "impl/store.go",
			"symbol": "Get",
		}, false)
		for _, want := range []string{
			"m.Get(\"y\")",
			"s.Get(\"x\")",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("find_references = %q, missing %q", got, want)
			}
		}
		if strings.Contains(got, "[via relationship]") {
			t.Errorf("find_references = %q, unexpected [via relationship] marker", got)
		}
	})

	t.Run("go_to_definition truncates implementations at Definitions limit", func(t *testing.T) {
		hLim := newHarness(t, zoektSrv, func(host *tools.Host) {
			host.SCIP = scipStore
			host.Limits = tools.Limits{Definitions: 1}
		})
		got := hLim.call(t, tools.GoToDefinition, map[string]any{
			"repo":   apiRepo,
			"path":   "api/store.go",
			"symbol": "Get",
		}, false)
		for _, want := range []string{
			"Implementations:",
			"Showing at most 1 implementations; more exist.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("truncated go_to_definition = %q, missing %q", got, want)
			}
		}
		if !hLim.last(t, 0).Facts.Truncated {
			t.Error("expected Facts.Truncated=true when implementations are truncated")
		}
	})
}
