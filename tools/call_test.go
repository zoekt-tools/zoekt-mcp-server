package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const needle = "needle-7f3a"

func oneFile(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	return &zoekt.SearchResult{
		FileCount: 1, MatchCount: 1,
		Files: []zoekt.FileMatch{{
			Repository: "github.com/org/api", FileName: "main.go",
			LineMatches: []zoekt.LineMatch{{LineNumber: 3, Line: []byte(needle + "\n")}},
		}},
	}, nil
}

func TestEveryCallIsAuditedOnce(t *testing.T) {
	t.Parallel()
	denyReadFile := func(_ context.Context, _ tools.Caller, tool tools.Tool) (tools.Access, error) {
		if tool == tools.ReadFile {
			return tools.Access{}, tools.ErrDenied
		}
		return tools.Access{Scope: tools.AllRepos()}, nil
	}
	tests := []struct {
		name    string
		host    func(*tools.Host)
		zoekt   *fakezoekt.Server
		tool    tools.Tool
		args    any
		outcome tools.Outcome
		isError bool
		results int
	}{
		{name: "ok", tool: tools.KeywordSearch, args: map[string]any{"query": needle}, outcome: tools.OK, results: 1},
		{name: "wrong type", tool: tools.KeywordSearch, args: map[string]any{"query": 10}, outcome: tools.ToolError, isError: true},
		{name: "unknown field", tool: tools.KeywordSearch, args: map[string]any{"query": needle, "regex": true}, outcome: tools.ToolError, isError: true},
		{name: "missing required", tool: tools.ReadFile, args: map[string]any{"repo": "github.com/org/api"}, outcome: tools.ToolError, isError: true},
		{name: "no arguments", tool: tools.KeywordSearch, args: nil, outcome: tools.ToolError, isError: true},
		{name: "query does not parse", tool: tools.KeywordSearch, args: map[string]any{"query": `"` + needle}, outcome: tools.ToolError, isError: true},
		{
			name: "identify fails",
			host: func(h *tools.Host) {
				h.Identify = func(context.Context, *mcp.CallToolRequest) (tools.Caller, error) {
					return tools.Caller{}, errors.New("no token")
				}
			},
			tool: tools.KeywordSearch, args: map[string]any{"query": needle}, outcome: tools.Denied, isError: true,
		},
		{
			name: "policy denies",
			host: func(h *tools.Host) { h.Policy = denyReadFile },
			tool: tools.ReadFile, args: map[string]any{"repo": needle, "path": needle}, outcome: tools.Denied, isError: true,
		},
		{
			name: "policy fails",
			host: func(h *tools.Host) {
				h.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
					return tools.Access{}, errors.New("directory down")
				}
			},
			tool: tools.ListRepos, args: map[string]any{"query": ""}, outcome: tools.Error, isError: true,
		},
		{
			name: "zoekt fails",
			zoekt: &fakezoekt.Server{OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
				return nil, status.Error(codes.Unavailable, "loading "+needle)
			}},
			tool: tools.KeywordSearch, args: map[string]any{"query": needle}, outcome: tools.Error, isError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			zoekt := tt.zoekt
			if zoekt == nil {
				zoekt = &fakezoekt.Server{OnSearch: oneFile}
			}
			var auditLine, opsLog bytes.Buffer
			auditLog := slog.New(slog.NewJSONHandler(&auditLine, nil))
			h := newHarness(t, zoekt, func(host *tools.Host) {
				if tt.host != nil {
					tt.host(host)
				}
				record := host.Audit
				host.Audit = func(ctx context.Context, r tools.Record) {
					record(ctx, r)
					auditLog.LogAttrs(ctx, slog.LevelInfo, "tool call", r.LogAttrs()...)
				}
				host.Logger = slog.New(slog.NewJSONHandler(&opsLog, nil))
			})
			h.call(t, tt.tool, tt.args, tt.isError)
			rec := h.last(t, 0)
			if rec.Tool != tt.tool || rec.Outcome != tt.outcome || rec.Facts.Results != tt.results || rec.CallID == "" {
				t.Errorf("record = %+v, want tool %s, outcome %s, %d results", rec, tt.tool, tt.outcome, tt.results)
			}
			if strings.Contains(auditLine.String(), needle) {
				t.Errorf("the audit line carries argument, result or error text: %s", auditLine.String())
			}
			if tt.outcome == tools.Error && !strings.Contains(opsLog.String(), rec.CallID) {
				t.Errorf("Host.Logger did not get the cause keyed by call_id %s: %q", rec.CallID, opsLog.String())
			}
		})
	}
}

func TestDeniedCallsReadNothingAndSendNothing(t *testing.T) {
	t.Parallel()
	zoekt := &fakezoekt.Server{OnSearch: oneFile}
	h := newHarness(t, zoekt, func(host *tools.Host) {
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{}, tools.ErrDenied
		}
	})
	text := h.call(t, tools.KeywordSearch, map[string]any{"query": 42}, true)
	if rec := h.last(t, 0); rec.Outcome != tools.Denied {
		t.Errorf("a denied call with invalid arguments has outcome %s, want denied: the policy runs before decoding", rec.Outcome)
	}
	if strings.Contains(text, "string") || strings.Contains(text, "query") {
		t.Errorf("a denied caller learned about the schema: %q", text)
	}
	if n := zoekt.Requests(); n != 0 {
		t.Errorf("a denied call sent %d requests to Zoekt", n)
	}
}

func TestPolicyScopeReachesZoekt(t *testing.T) {
	t.Parallel()
	zoekt := &fakezoekt.Server{OnSearch: oneFile}
	var scope tools.Scope
	h := newHarness(t, zoekt, func(host *tools.Host) {
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: scope}, nil
		}
	})

	scope = tools.OnlyRepos("github.com/org/api")
	h.call(t, tools.KeywordSearch, map[string]any{"query": "x OR repo:secret"}, false)
	searches := zoekt.Searches()
	and, ok := searches[0].Query.(*query.And)
	if !ok {
		t.Fatalf("Zoekt received %s, want the scope ANDed at the root", searches[0].Query)
	}
	if set, ok := and.Children[0].(*query.RepoSet); !ok || !maps.Equal(set.Set, map[string]bool{"github.com/org/api": true}) {
		t.Fatalf("Zoekt received %s, want (reposet github.com/org/api) first", searches[0].Query)
	}

	scope = tools.Union(tools.OnlyRepos("github.com/org/api"), tools.OnlyRepos("github.com/other/web"))
	if text := h.call(t, tools.KeywordSearch, map[string]any{"query": "x"}, false); !strings.Contains(text, needle) {
		t.Errorf("a hit in one member of a union: got %q, want it shown", text)
	}
	scope = tools.Union(tools.OnlyRepos("github.com/other/web"), tools.OnlyRepos("github.com/other/db"))
	if text := h.call(t, tools.KeywordSearch, map[string]any{"query": "x"}, true); strings.Contains(text, needle) {
		t.Errorf("a hit outside every member of a union: got %q, want a failed call", text)
	}
}

func TestEmptyScopeShowsTheReasonAndSendsNothing(t *testing.T) {
	t.Parallel()
	zoekt := &fakezoekt.Server{OnSearch: oneFile, OnList: func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: "github.com/org/api"}}}}, nil
	}}
	scipStore, err := tools.OpenSCIPDir(t.Context(), t.TempDir(), tools.SCIPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scipStore.Close() })
	history, err := tools.OpenGitHistoryDir(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	var access tools.Access
	h := newHarness(t, zoekt, func(host *tools.Host) {
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) { return access, nil }
		host.SCIP = scipStore
		host.GitHistory = history
	})
	args := map[tools.Tool]map[string]any{
		tools.KeywordSearch:    {"query": needle},
		tools.ReadFile:         {"repo": "github.com/org/api", "path": "main.go"},
		tools.ListFiles:        {"repo": "github.com/org/api"},
		tools.ListRepos:        {"query": ""},
		tools.GoToDefinition:   {"repo": "github.com/org/api", "path": "main.go", "symbol": needle},
		tools.FindReferences:   {"repo": "github.com/org/api", "path": "main.go", "symbol": needle},
		tools.ListRefs:         {"repo": "github.com/org/api"},
		tools.CompareRevisions: {"repo": "github.com/org/api", "base": "main", "head": "topic"},
		tools.CommitSearch:     {"repos": []string{"github.com/org/api"}},
	}
	const reason = "No GitHub account is linked to your email."
	long := strings.Repeat("permissions are unavailable ", 100)
	for _, tt := range []struct {
		access tools.Access
		want   string
	}{
		{access: tools.Access{Reason: reason}, want: reason},
		{access: tools.Access{Scope: tools.Union(), Reason: reason}, want: reason},
		{access: tools.Access{}, want: "You can read no repositories."},
		{access: tools.Access{Reason: long}, want: long[:300] + " [cut "},
	} {
		access = tt.access
		for _, tool := range tools.Tools() {
			text := h.call(t, tool, args[tool], false)
			if !strings.HasPrefix(text, tt.want) || len(text) > 400 || strings.Contains(text, "github.com/org/api") {
				t.Errorf("%s with an empty Scope: got %q, want the Reason %.40q, bounded, and no result", tool, text, tt.want)
			}
		}
	}
	if n := zoekt.Requests(); n != 0 {
		t.Errorf("calls with an empty Scope sent %d requests to Zoekt, want 0", n)
	}
	for _, rec := range h.audit() {
		if rec.Outcome != tools.OK || rec.Facts.Results != 0 {
			t.Errorf("record = %+v, want ok with no results", rec)
		}
	}
}

func TestPolicyAuditAttrsReachTheRecord(t *testing.T) {
	t.Parallel()
	attrs := []slog.Attr{slog.String("github_user", "1234567"), slog.Int64("grants_age_s", 42)}
	for name, policy := range map[string]tools.Policy{
		"granted": func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: tools.AllRepos(), Audit: attrs}, nil
		},
		"empty": func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Reason: "none", Audit: attrs}, nil
		},
		"denied": func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Audit: attrs}, tools.ErrDenied
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, &fakezoekt.Server{OnSearch: oneFile}, func(host *tools.Host) { host.Policy = policy })
			h.call(t, tools.KeywordSearch, map[string]any{"query": needle}, name == "denied")
			var buf bytes.Buffer
			slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(t.Context(), slog.LevelInfo, "tool call", h.last(t, 0).LogAttrs()...)
			var line map[string]any
			if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
				t.Fatal(err)
			}
			if line["github_user"] != "1234567" || line["grants_age_s"] != 42.0 || line["call_id"] == "" {
				t.Errorf("audit line = %s, want the Policy's attrs after the record's own", buf.String())
			}
		})
	}
}

func TestOutOfScopeResponseFailsTheCall(t *testing.T) {
	t.Parallel()
	inScope := &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: "github.com/org/other"}}}}
	leakyList := &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: "github.com/org/" + needle}}}}
	for _, tt := range []struct {
		query string
		list  *zoekt.RepoList
	}{
		{"x", nil},
		{"type:symbol x", inScope},
		{"repo:other rev:HEAD x", inScope},
		{"type:symbol x", leakyList},
		{"repo:other rev:HEAD x", leakyList},
	} {
		list := tt.list
		zoekt := &fakezoekt.Server{OnSearch: oneFile, OnList: func(query.Q) (*zoekt.RepoList, error) { return list, nil }}
		if list == leakyList {
			zoekt.OnSearch = nil
		}
		h := newHarness(t, zoekt, func(host *tools.Host) {
			host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
				return tools.Access{Scope: tools.OnlyRepos("github.com/org/other")}, nil
			}
		})
		text := h.call(t, tools.KeywordSearch, map[string]any{"query": tt.query}, true)
		if strings.Contains(text, needle) || h.last(t, 0).Outcome != tools.Error {
			t.Errorf("%q: got %q with outcome %s, want a failed call without the leaked repository", tt.query, text, h.last(t, 0).Outcome)
		}
		for _, l := range zoekt.Lists() {
			if and, ok := l.(*query.And); !ok || !strings.Contains(and.Children[0].String(), "github.com/org/other") {
				t.Errorf("%q: Zoekt listed %s, want the scope at the root", tt.query, l)
			}
		}
	}
}

func TestTimeoutIsAnError(t *testing.T) {
	t.Parallel()
	slow := &fakezoekt.Server{OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		time.Sleep(300 * time.Millisecond)
		return &zoekt.SearchResult{}, nil
	}}
	h := newHarness(t, slow, func(host *tools.Host) { host.Limits.Timeout = 50 * time.Millisecond })
	text := h.call(t, tools.KeywordSearch, map[string]any{"query": "x"}, true)
	rec := h.last(t, 0)
	if rec.Outcome != tools.Error || !strings.Contains(text, "timed out") || !strings.Contains(text, rec.CallID) {
		t.Errorf("got %q with outcome %s, want a timeout error naming call %s", text, rec.Outcome, rec.CallID)
	}
}

func TestAuditLineKeys(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	r := tools.Record{
		CallID: "c1", Tool: tools.KeywordSearch, Caller: tools.Caller{Subject: "s", Email: "a@example.com"},
		Outcome: tools.OK, Duration: 1500 * time.Millisecond, Facts: tools.Facts{Results: 2, Repos: []string{"r"}, Truncated: true},
	}
	slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(t.Context(), slog.LevelInfo, "tool call", r.LogAttrs()...)
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"time", "level", "msg"} {
		delete(line, k)
	}
	want := map[string]any{
		"call_id": "c1", "tool": "keyword_search", "caller_subject": "s", "caller_email": "a@example.com",
		"outcome": "ok", "duration_ms": 1500.0, "results": 2.0, "repos": []any{"r"}, "truncated": true,
	}
	got, _ := json.Marshal(line)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(got, wantJSON) {
		t.Errorf("audit line = %s, want %s", got, wantJSON)
	}
}

func TestRegisterRejectsAnIncompleteHost(t *testing.T) {
	t.Parallel()
	conn := fakezoekt.Dial(t, &fakezoekt.Server{})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	err := tools.Register(srv, conn, tools.Host{Limits: tools.Limits{Files: -1}})
	for _, want := range []string{"Identify", "Policy", "Audit", "Files"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Register error %v does not name %s", err, want)
		}
	}
	if err := tools.Register(srv, conn, tools.Host{Identify: local, Policy: tools.AllowAll, Audit: func(context.Context, tools.Record) {}}); err != nil {
		t.Errorf("Register with a complete host: %v", err)
	}
}

func TestEveryToolFailsRatherThanShowAnotherRepository(t *testing.T) {
	t.Parallel()
	const hidden = "hiddendir-7f3a"
	leak := &fakezoekt.Server{
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			return &zoekt.SearchResult{FileCount: 1, Files: []zoekt.FileMatch{{
				Repository: "github.com/org/api", FileName: hidden + "/main.go", Content: []byte(hidden + "\n"),
				LineMatches: []zoekt.LineMatch{{LineNumber: 1, Line: []byte(hidden + "\n")}},
			}}}, nil
		},
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: "github.com/org/api-" + hidden}}}}, nil
		},
	}
	h := newHarness(t, leak, func(host *tools.Host) {
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: tools.OnlyRepos("github.com/org/other")}, nil
		}
	})
	calls := []struct {
		tool tools.Tool
		args map[string]any
	}{
		{tools.KeywordSearch, map[string]any{"query": "x"}},
		{tools.KeywordSearch, map[string]any{"query": "type:symbol x"}},
		{tools.KeywordSearch, map[string]any{"query": "repo:api rev:HEAD x"}},
		{tools.ReadFile, map[string]any{"repo": "github.com/org/api", "path": hidden + "/main.go"}},
		{tools.ReadFile, map[string]any{"repo": "github.com/org/api", "path": hidden + "/main.go", "revision": "HEAD"}},
		{tools.ListFiles, map[string]any{"repo": "github.com/org/api"}},
		{tools.ListFiles, map[string]any{"repo": "github.com/org/api", "recursive": true}},
		{tools.ListFiles, map[string]any{"repo": "github.com/org/api", "revision": "HEAD"}},
		{tools.ListRepos, map[string]any{"query": ""}},
		{tools.ListRepos, map[string]any{"query": "api"}},
	}
	for i, c := range calls {
		text := h.call(t, c.tool, c.args, true)
		if strings.Contains(text, hidden) || h.last(t, i).Outcome != tools.Error {
			t.Errorf("%s %v: got %q with outcome %s, want a failed call that shows nothing", c.tool, c.args, text, h.last(t, i).Outcome)
		}
	}
}
