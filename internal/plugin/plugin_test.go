package plugin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/plugin"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

const validToolsJSON = `{
  "tools": [
    {
      "name": "undeclared_tool",
      "title": "Ignored",
      "description": "Not in config allowlist.",
      "inputSchema": {
        "type": "object",
        "properties": {"repo": {"type": "string"}},
        "required": ["repo"]
      },
      "repoArg": "repo",
      "extensionPoints": ["pre_search"]
    },
    {
      "name": "semantic_search",
      "title": "Semantic search",
      "description": "Find semantically relevant files.",
      "inputSchema": {
        "type": "object",
        "properties": {
          "repo": {"type": "string"},
          "query": {"type": "string"},
          "revision": {"type": "string"}
        },
        "required": ["repo", "query"]
      },
      "repoArg": "repo",
      "revisionArg": "revision",
      "extensionPoints": ["pre_search", "annotate"]
    },
    {
      "name": "code_owners",
      "title": "Code owners",
      "description": "Find files owned by a team.",
      "inputSchema": {
        "type": "object",
        "properties": {"repo": {"type": "string"}},
        "required": ["repo"]
      },
      "repoArg": "repo",
      "extensionPoints": ["pre_search"]
    }
  ]
}`

func TestLoadAllowlistAndRoundTrip(t *testing.T) {
	t.Parallel()
	var gotPreSearchBody, gotAnnotateBody map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("GET /prefix/v1alpha1/tools", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(validToolsJSON))
	})
	mux.HandleFunc("POST /prefix/v1alpha1/pre-search", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPreSearchBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"paths": ["cmd/main.go"],
			"query": "Serve",
			"maxFiles": 5,
			"partial": true,
			"notes": ["embedding index warming"]
		}`))
	})
	mux.HandleFunc("POST /prefix/v1alpha1/annotate", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotAnnotateBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"annotations": {
				"cmd/main.go": [{"start": 10, "end": 15, "kind": "def"}]
			}
		}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	loaded, err := plugin.Load(t.Context(), config.Plugin{
		Name:     "semantic",
		Endpoint: ts.URL + "/prefix/",
		Tools:    []string{"code_owners", "semantic_search"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded %d tools, want 2", len(loaded))
	}
	// Declared order is preserved and undeclared_tool is omitted.
	if loaded[0].Name != "code_owners" || loaded[1].Name != "semantic_search" {
		t.Fatalf("loaded names = [%s, %s], want [code_owners, semantic_search]", loaded[0].Name, loaded[1].Name)
	}
	// code_owners declares only pre_search, while semantic_search declares both.
	if loaded[0].PreSearch == nil || loaded[0].Annotate != nil {
		t.Fatalf("code_owners extension wiring: PreSearch=%v Annotate=%v, want non-nil PreSearch and nil Annotate", loaded[0].PreSearch != nil, loaded[0].Annotate != nil)
	}
	if loaded[1].PreSearch == nil || loaded[1].Annotate == nil {
		t.Fatalf("semantic_search extension wiring: PreSearch=%v Annotate=%v, want both non-nil", loaded[1].PreSearch != nil, loaded[1].Annotate != nil)
	}

	head := tools.IndexedHEAD{Repo: "github.com/org/api", Commit: testCommit}
	res, err := loaded[1].PreSearch.PreSearch(t.Context(), tools.PreSearchRequest{
		Tool:      "semantic_search",
		HEAD:      head,
		Arguments: json.RawMessage(`{"repo":"github.com/org/api","query":"auth"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Paths) != 1 || res.Paths[0] != "cmd/main.go" || res.Query != "Serve" || res.MaxFiles != 5 || !res.Partial || len(res.Notes) != 1 {
		t.Fatalf("unexpected PreSearch result: %+v", res)
	}
	if gotPreSearchBody["tool"] != "semantic_search" {
		t.Errorf("pre-search payload = %v", gotPreSearchBody)
	}

	annotations, err := loaded[1].Annotate.Annotate(t.Context(), tools.AnnotateRequest{
		Tool:      "semantic_search",
		HEAD:      head,
		Arguments: json.RawMessage(`{"repo":"github.com/org/api","query":"auth"}`),
		Files:     []tools.FileDigest{{Path: "cmd/main.go", SHA256: strings.Repeat("a", 64), Size: 42}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := annotations["cmd/main.go"]; len(got) != 1 || got[0] != (tools.Annotation{Start: 10, End: 15, Kind: "def"}) {
		t.Fatalf("annotations = %+v", annotations)
	}
	if gotAnnotateBody["tool"] != "semantic_search" {
		t.Errorf("annotate payload = %v", gotAnnotateBody)
	}
}

func TestLoadFailures(t *testing.T) {
	t.Parallel()

	t.Run("missing configured tool", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(validToolsJSON))
		}))
		t.Cleanup(ts.Close)
		_, err := plugin.Load(t.Context(), config.Plugin{
			Name: "sem", Endpoint: ts.URL, Tools: []string{"not_advertised"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "not advertised") {
			t.Errorf("got %v, want missing tool error", err)
		}
	})

	t.Run("duplicate tool in sidecar response", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"tools":[
				{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["pre_search"]},
				{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["pre_search"]}
			]}`))
		}))
		t.Cleanup(ts.Close)
		_, err := plugin.Load(t.Context(), config.Plugin{
			Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "duplicate tool") {
			t.Errorf("got %v, want duplicate tool error", err)
		}
	})

	t.Run("invalid extension points", func(t *testing.T) {
		t.Parallel()
		cases := map[string]struct {
			body string
			want string
		}{
			"omitted": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo"}]}`,
				want: "must not be empty",
			},
			"empty": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":[]}]}`,
				want: "must not be empty",
			},
			"duplicate pre_search": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["pre_search","pre_search"]}]}`,
				want: "duplicate extension point",
			},
			"duplicate annotate": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["pre_search","annotate","annotate"]}]}`,
				want: "duplicate extension point",
			},
			"unknown extension point": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["pre_search","post_search"]}]}`,
				want: "unknown extension point",
			},
			"annotate without pre_search": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","extensionPoints":["annotate"]}]}`,
				want: `must include "pre_search"`,
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(ts.Close)
				_, err := plugin.Load(t.Context(), config.Plugin{
					Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
				}, nil)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("got %v, want error containing %q", err, tc.want)
				}
			})
		}
	})

	t.Run("invalid descriptor schema", func(t *testing.T) {
		t.Parallel()
		cases := map[string]struct {
			body string
			want string
		}{
			"null schema": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":null,"repoArg":"repo","extensionPoints":["pre_search"]}]}`,
				want: "input schema is required",
			},
			"non-object schema": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"string"},"repoArg":"repo","extensionPoints":["pre_search"]}]}`,
				want: `input schema must have type "object"`,
			},
			"repo arg not required": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}}},"repoArg":"repo","extensionPoints":["pre_search"]}]}`,
				want: "must name a required string property",
			},
			"revision arg equals repo arg": {
				body: `{"tools":[{"name":"semantic_search","inputSchema":{"type":"object","properties":{"repo":{"type":"string"}},"required":["repo"]},"repoArg":"repo","revisionArg":"repo","extensionPoints":["pre_search"]}]}`,
				want: "revision arg must differ from repo arg",
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(ts.Close)
				_, err := plugin.Load(t.Context(), config.Plugin{
					Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
				}, nil)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("got %v, want error containing %q", err, tc.want)
				}
			})
		}
	})

	t.Run("refuses redirects", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusFound)
		}))
		t.Cleanup(ts.Close)
		_, err := plugin.Load(t.Context(), config.Plugin{
			Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
		}, &http.Client{})
		if err == nil || !strings.Contains(err.Error(), "redirects are not allowed") {
			t.Errorf("got %v, want redirect refusal", err)
		}
	})

	t.Run("rejects unknown json fields", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"tools":[],"extra":true}`))
		}))
		t.Cleanup(ts.Close)
		_, err := plugin.Load(t.Context(), config.Plugin{
			Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("got %v, want unknown field error", err)
		}
	})

	t.Run("enforces 1 mib response cap on /v1alpha1/tools", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"tools":[{"name":"semantic_search","description":"` + strings.Repeat("a", (1<<20)+100) + `"}]}`))
		}))
		t.Cleanup(ts.Close)
		_, err := plugin.Load(t.Context(), config.Plugin{
			Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("got %v, want size cap error", err)
		}
	})

	t.Run("rejects non-loopback http or query in endpoint", func(t *testing.T) {
		t.Parallel()
		for _, ep := range []string{"http://plugins.example.com", "https://plugins.example.com?a=1", "https://plugins.example.com#x"} {
			if _, err := plugin.Load(t.Context(), config.Plugin{Name: "sem", Endpoint: ep, Tools: []string{"a"}}, nil); err == nil {
				t.Errorf("endpoint %q succeeded, want error", ep)
			}
		}
	})
}

func TestPreSearchAndAnnotateErrorHandling(t *testing.T) {
	t.Parallel()
	var preStatus int
	var preBody string
	var annStatus int
	var annBody string

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1alpha1/tools", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(validToolsJSON))
	})
	mux.HandleFunc("POST /v1alpha1/pre-search", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(preStatus)
		_, _ = w.Write([]byte(preBody))
	})
	mux.HandleFunc("POST /v1alpha1/annotate", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(annStatus)
		_, _ = w.Write([]byte(annBody))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	loaded, err := plugin.Load(t.Context(), config.Plugin{
		Name: "sem", Endpoint: ts.URL, Tools: []string{"semantic_search"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pt := loaded[0]
	head := tools.IndexedHEAD{Repo: "github.com/org/api", Commit: testCommit}

	// HTTP 400 with {"userError": "..."} maps to UserError.
	preStatus = http.StatusBadRequest
	preBody = `{"userError":"query must contain at least 3 characters"}`
	_, err = pt.PreSearch.PreSearch(t.Context(), tools.PreSearchRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || err.Error() != "query must contain at least 3 characters" {
		t.Errorf("400 userError: got %v", err)
	}

	// HTTP 400 without valid userError returns internal error (not raw body).
	preBody = `{"error":"secret stack trace"}`
	_, err = pt.PreSearch.PreSearch(t.Context(), tools.PreSearchRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || strings.Contains(err.Error(), "secret stack trace") {
		t.Errorf("400 non-userError: got %v", err)
	}

	// Unknown field in /v1alpha1/pre-search response fails strictly.
	preStatus = http.StatusOK
	preBody = `{"paths":[],"bogus":1}`
	_, err = pt.PreSearch.PreSearch(t.Context(), tools.PreSearchRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("unknown field in pre-search: got %v", err)
	}

	// PreSearch 4 MiB response cap.
	preStatus = http.StatusOK
	preBody = `{"paths":["` + strings.Repeat("a", (4<<20)+100) + `"]}`
	_, err = pt.PreSearch.PreSearch(t.Context(), tools.PreSearchRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("pre-search oversize: got %v", err)
	}

	// Annotate 400 userError maps to UserError.
	annStatus = http.StatusBadRequest
	annBody = `{"userError":"bad annotate request"}`
	_, err = pt.Annotate.Annotate(t.Context(), tools.AnnotateRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || err.Error() != "bad annotate request" {
		t.Errorf("annotate 400 userError: got %v", err)
	}

	// Annotate 4 MiB response cap.
	annStatus = http.StatusOK
	annBody = `{"annotations":{"` + strings.Repeat("a", (4<<20)+100) + `":[]}}`
	_, err = pt.Annotate.Annotate(t.Context(), tools.AnnotateRequest{Tool: "semantic_search", HEAD: head})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("annotate oversize: got %v", err)
	}
}
