package tools_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

var errSidecarCrash = errors.New("internal sidecar crash with secret")

const (
	pluginRepo   = "github.com/org/api"
	pluginCommit = "0123456789abcdef0123456789abcdef01234567"
)

type stubPlugin struct {
	onPreSearch func(context.Context, tools.PreSearchRequest) (tools.PreSearchResult, error)
	onAnnotate  func(context.Context, tools.AnnotateRequest) (map[string][]tools.Annotation, error)
	preSearches atomic.Int32
	annotates   atomic.Int32
}

func (s *stubPlugin) PreSearch(ctx context.Context, req tools.PreSearchRequest) (tools.PreSearchResult, error) {
	s.preSearches.Add(1)

	if s.onPreSearch == nil {
		return tools.PreSearchResult{}, nil
	}

	return s.onPreSearch(ctx, req)
}

func (s *stubPlugin) Annotate(ctx context.Context, req tools.AnnotateRequest) (map[string][]tools.Annotation, error) {
	s.annotates.Add(1)

	if s.onAnnotate == nil {
		return map[string][]tools.Annotation{}, nil
	}

	return s.onAnnotate(ctx, req)
}

func pluginSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"repo":     {Type: "string"},
			"symbol":   {Type: "string"},
			"revision": {Type: "string"},
		},
		Required: []string{"repo", "symbol"},
	}
}

func validPluginTool(name tools.Tool, pre tools.PreSearcher, ann tools.Annotator) tools.PluginTool {
	return tools.PluginTool{
		Name:        name,
		Title:       "Semantic search",
		Description: "Find semantically related files.",
		InputSchema: pluginSchema(),
		RepoArg:     "repo",
		RevisionArg: "revision",
		PreSearch:   pre,
		Annotate:    ann,
	}
}

func TestReservedTools(t *testing.T) {
	t.Parallel()

	want := []tools.Tool{
		tools.KeywordSearch,
		tools.ReadFile,
		tools.ListFiles,
		tools.ListRepos,
		"go_to_definition",
		"find_references",
		"search_code",
		"find_symbol",
	}
	got := tools.ReservedTools()

	for _, w := range want {
		if !tools.IsReserved(w) {
			t.Errorf("IsReserved(%q) = false, want true", w)
		}

		if !slices.Contains(got, w) {
			t.Errorf("ReservedTools() missing %q", w)
		}
	}

	if tools.IsReserved("semantic_search") {
		t.Error("IsReserved(semantic_search) = true, want false")
	}
	// Mutating the returned slice must not affect IsReserved.
	got[0] = "mutated"

	if !tools.IsReserved(tools.KeywordSearch) {
		t.Error("mutating ReservedTools() affected IsReserved")
	}
}

func TestRegisterValidatesPluginTools(t *testing.T) {
	t.Parallel()

	stub := &stubPlugin{}
	baseHost := func(plugins ...tools.PluginTool) tools.Host {
		return tools.Host{
			Identify: local,
			Policy:   tools.AllowAll,
			Audit:    func(context.Context, tools.Record) {},
			Plugins:  plugins,
		}
	}

	t.Run("pre_search only plugin registers without annotate", func(t *testing.T) {
		t.Parallel()

		pt := validPluginTool("semantic_search", stub, nil)

		err := pt.Validate()
		if err != nil {
			t.Fatalf("Validate failed for PreSearch-only plugin: %v", err)
		}

		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)

		err = tools.Register(srv, fakezoekt.Dial(t, &fakezoekt.Server{}), baseHost(pt))
		if err != nil {
			t.Fatalf("Register failed for PreSearch-only plugin: %v", err)
		}
	})

	cases := map[string][]tools.PluginTool{
		"empty name":        {validPluginTool("", stub, nil)},
		"uppercase name":    {validPluginTool("SemanticSearch", stub, nil)},
		"dash in name":      {validPluginTool("semantic-search", stub, nil)},
		"too long name":     {validPluginTool(tools.Tool(strings.Repeat("a", 65)), stub, nil)},
		"reserved core":     {validPluginTool(tools.KeywordSearch, stub, nil)},
		"reserved scip def": {validPluginTool("go_to_definition", stub, nil)},
		"reserved scip ref": {validPluginTool("find_references", stub, nil)},
		"reserved old":      {validPluginTool("search_code", stub, nil)},
		"duplicate name":    {validPluginTool("semantic_search", stub, nil), validPluginTool("semantic_search", stub, nil)},
		"nil pre_search":    {validPluginTool("semantic_search", nil, stub)},
		"nil schema": {{
			Name: "semantic_search", RepoArg: "repo", PreSearch: stub,
		}},
		"non-object schema": {{
			Name: "semantic_search", InputSchema: &jsonschema.Schema{Type: "string"}, RepoArg: "repo", PreSearch: stub,
		}},
		"missing repo arg": {{
			Name: "semantic_search", InputSchema: pluginSchema(), PreSearch: stub,
		}},
		"repo arg not required": {{
			Name: "semantic_search",
			InputSchema: &jsonschema.Schema{
				Type:       "object",
				Properties: map[string]*jsonschema.Schema{"repo": {Type: "string"}},
			},
			RepoArg:   "repo",
			PreSearch: stub,
		}},
		"repo arg wrong type": {{
			Name: "semantic_search",
			InputSchema: &jsonschema.Schema{
				Type:       "object",
				Properties: map[string]*jsonschema.Schema{"repo": {Type: "integer"}},
				Required:   []string{"repo"},
			},
			RepoArg:   "repo",
			PreSearch: stub,
		}},
		"revision arg wrong type": {{
			Name: "semantic_search",
			InputSchema: &jsonschema.Schema{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"repo":     {Type: "string"},
					"revision": {Type: "boolean"},
				},
				Required: []string{"repo"},
			},
			RepoArg:     "repo",
			RevisionArg: "revision",
			PreSearch:   stub,
		}},
		"revision arg equals repo arg": {{
			Name:        "semantic_search",
			InputSchema: pluginSchema(),
			RepoArg:     "repo",
			RevisionArg: "repo",
			PreSearch:   stub,
		}},
	}
	for name, plugins := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if len(plugins) == 1 {
				err := plugins[0].Validate()
				if err == nil {
					t.Errorf("%s: Validate succeeded, want error", name)
				}
			}

			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)

			err := tools.Register(srv, fakezoekt.Dial(t, &fakezoekt.Server{}), baseHost(plugins...))
			if err == nil {
				t.Errorf("%s: Register succeeded, want error", name)
			}
		})
	}
}

func TestPluginToolPreSearchOnlySkipsWholeFetch(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
				Name:      pluginRepo,
				Branches:  []zoekt.RepositoryBranch{{Name: "HEAD", Version: pluginCommit}},
				RawConfig: map[string]string{"default-branch": "main"},
			}}}}, nil
		},
		OnSearch: func(_ query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			if opts.Whole {
				t.Error("expected Whole=false when Annotate is nil")
			}

			return &zoekt.SearchResult{
				FileCount:  1,
				MatchCount: 1,
				Files: []zoekt.FileMatch{{
					Repository: pluginRepo,
					FileName:   "api.go",
					Version:    pluginCommit,
					Branches:   []string{"HEAD"},
					LineMatches: []zoekt.LineMatch{
						{LineNumber: 3, Line: []byte("func Serve() {}\n")},
					},
				}},
			}, nil
		},
	}

	stub := &stubPlugin{
		onPreSearch: func(_ context.Context, req tools.PreSearchRequest) (tools.PreSearchResult, error) {
			if req.Tool != "semantic_search" || req.HEAD != (tools.IndexedHEAD{Repo: pluginRepo, Commit: pluginCommit}) {
				t.Errorf("unexpected PreSearch req: %+v", req)
			}

			return tools.PreSearchResult{
				Paths: []string{"api.go"},
				Query: "Serve",
			}, nil
		},
	}

	h := newHarness(t, fake, func(host *tools.Host) {
		host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, nil)}
	})

	got := h.call(t, "semantic_search", map[string]any{
		"repo":   pluginRepo,
		"symbol": "Serve",
	}, false)

	for _, want := range []string{
		"1 match in 1 file.",
		"github.com/org/api api.go",
		"3: func Serve() {}",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("result missing %q:\n%s", want, got)
		}
	}

	if stub.annotates.Load() != 0 {
		t.Error("Annotate should not be called when Annotate plugin is nil")
	}
}

func TestPluginToolEndToEndWithAnnotationsAndNotes(t *testing.T) {
	t.Parallel()

	content := []byte("package api\n\nfunc Serve() {}\n")
	serveIdx := bytes.Index(content, []byte("Serve"))

	fake := &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
				Name:      pluginRepo,
				Branches:  []zoekt.RepositoryBranch{{Name: "HEAD", Version: pluginCommit}},
				RawConfig: map[string]string{"default-branch": "main"},
			}}}}, nil
		},
		OnSearch: func(_ query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			if !opts.Whole {
				t.Error("expected Whole=true when Annotate is configured")
			}

			return &zoekt.SearchResult{
				FileCount: 1,
				Files: []zoekt.FileMatch{{
					Repository: pluginRepo,
					FileName:   "api.go",
					Version:    pluginCommit,
					Branches:   []string{"HEAD"},
					Content:    content,
				}},
			}, nil
		},
	}

	stub := &stubPlugin{
		onPreSearch: func(_ context.Context, req tools.PreSearchRequest) (tools.PreSearchResult, error) {
			if req.Tool != "semantic_search" || req.HEAD != (tools.IndexedHEAD{Repo: pluginRepo, Commit: pluginCommit}) {
				t.Errorf("unexpected PreSearch req: %+v", req)
			}

			return tools.PreSearchResult{
				Paths:   []string{"api.go"},
				Partial: true,
				Notes: []string{
					"note 1\nwith newline",
					"note 2",
					"note 3",
					"note 4",
					"note 5 should be dropped",
				},
			}, nil
		},
		onAnnotate: func(_ context.Context, req tools.AnnotateRequest) (map[string][]tools.Annotation, error) {
			if len(req.Files) != 1 || req.Files[0].Path != "api.go" || req.Files[0].Size != len(content) {
				t.Errorf("unexpected Annotate files: %+v", req.Files)
			}

			return map[string][]tools.Annotation{
				"api.go": {{Start: serveIdx, End: serveIdx + 5, Kind: "def"}},
			}, nil
		},
	}

	h := newHarness(t, fake, func(host *tools.Host) {
		host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, stub)}
	})

	got := h.call(t, "semantic_search", map[string]any{
		"repo":     pluginRepo,
		"symbol":   "Serve",
		"revision": "main",
	}, false)

	for _, want := range []string{
		"1 match in 1 file.",
		"github.com/org/api api.go",
		"3: func Serve() {}  [def]",
		"The plugin returned partial results, so matches may be incomplete.",
		"note 1 with newline",
		"note 4",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("result missing %q:\n%s", want, got)
		}
	}

	if strings.Contains(got, "note 5") {
		t.Errorf("expected at most 4 plugin notes:\n%s", got)
	}

	rec := h.last(t, 0)
	if rec.Tool != "semantic_search" || rec.Outcome != tools.OK || rec.Facts.Results != 1 || !rec.Facts.Truncated {
		t.Errorf("audit record = %+v", rec)
	}
}

func TestPluginToolGuardrailsAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("policy deny blocks plugin call and audits denied", func(t *testing.T) {
		t.Parallel()

		stub := &stubPlugin{}
		h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
			host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
				return tools.Access{}, tools.ErrDenied
			}
			host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, nil)}
		})

		got := h.call(t, "semantic_search", map[string]any{"repo": pluginRepo, "symbol": "X"}, true)
		if !strings.Contains(got, "access denied") {
			t.Errorf("got %q, want access denied", got)
		}

		if stub.preSearches.Load() != 0 {
			t.Error("plugin PreSearch was invoked despite policy deny")
		}

		if rec := h.last(t, 0); rec.Outcome != tools.Denied {
			t.Errorf("outcome = %s, want denied", rec.Outcome)
		}
	})

	t.Run("out-of-scope repo returns fixable without calling plugin", func(t *testing.T) {
		t.Parallel()

		stub := &stubPlugin{}
		h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
			host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
				return tools.Access{Scope: tools.OnlyRepos("github.com/org/other")}, nil
			}
			host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, nil)}
		})

		got := h.call(t, "semantic_search", map[string]any{"repo": pluginRepo, "symbol": "X"}, true)
		if !strings.Contains(got, "no indexed repository") {
			t.Errorf("got %q, want no indexed repository", got)
		}

		if stub.preSearches.Load() != 0 {
			t.Error("plugin PreSearch was invoked for out-of-scope repository")
		}

		if rec := h.last(t, 0); rec.Outcome != tools.ToolError {
			t.Errorf("outcome = %s, want tool_error", rec.Outcome)
		}
	})

	t.Run("schema invalid arguments audited as tool error without calling plugin", func(t *testing.T) {
		t.Parallel()

		stub := &stubPlugin{}
		h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
			host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, nil)}
		})
		h.call(t, "semantic_search", map[string]any{"repo": pluginRepo}, true)

		if stub.preSearches.Load() != 0 {
			t.Error("plugin PreSearch was invoked for invalid arguments")
		}

		if rec := h.last(t, 0); rec.Outcome != tools.ToolError {
			t.Errorf("outcome = %s, want tool_error", rec.Outcome)
		}
	})

	t.Run("user error maps to tool error and backend error maps to error", func(t *testing.T) {
		t.Parallel()

		fake := &fakezoekt.Server{
			OnList: func(query.Q) (*zoekt.RepoList, error) {
				return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
					Name:     pluginRepo,
					Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: pluginCommit}},
				}}}}, nil
			},
		}

		var callErr error

		stub := &stubPlugin{
			onPreSearch: func(context.Context, tools.PreSearchRequest) (tools.PreSearchResult, error) {
				return tools.PreSearchResult{}, callErr
			},
		}
		h := newHarness(t, fake, func(host *tools.Host) {
			host.Plugins = []tools.PluginTool{validPluginTool("semantic_search", stub, nil)}
		})

		callErr = tools.UserError("symbol must not be empty")

		got := h.call(t, "semantic_search", map[string]any{"repo": pluginRepo, "symbol": "X"}, true)
		if got != "symbol must not be empty" {
			t.Errorf("UserError text = %q", got)
		}

		if rec := h.last(t, 0); rec.Outcome != tools.ToolError {
			t.Errorf("UserError outcome = %s, want tool_error", rec.Outcome)
		}

		callErr = errSidecarCrash

		got = h.call(t, "semantic_search", map[string]any{"repo": pluginRepo, "symbol": "X"}, true)
		if strings.Contains(got, "secret") || !strings.Contains(got, "call ") {
			t.Errorf("backend error text = %q", got)
		}

		if rec := h.last(t, 1); rec.Outcome != tools.Error {
			t.Errorf("backend error outcome = %s, want error", rec.Outcome)
		}
	})
}
