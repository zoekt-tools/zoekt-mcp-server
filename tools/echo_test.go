package tools_test

import (
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

func TestRepliesThatQuoteTheModelStayWithinTheOutputLimit(t *testing.T) {
	t.Parallel()

	const limit = 1024

	long := strings.Repeat("a", 4*limit)
	empty := &fakezoekt.Server{
		OnList:   func(query.Q) (*zoekt.RepoList, error) { return &zoekt.RepoList{}, nil },
		OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) { return &zoekt.SearchResult{}, nil },
	}

	cases := []struct {
		name   string
		server *fakezoekt.Server
		tool   tools.Tool
		args   map[string]any
	}{
		{"list_repos query", empty, tools.ListRepos, map[string]any{"query": long}},
		{"list_files repo and path", empty, tools.ListFiles, map[string]any{"repo": long, "path": long}},
		{"list_files recursive", empty, tools.ListFiles, map[string]any{"repo": long, "path": long, "recursive": true}},
	}
	for _, tc := range cases {
		h := newHarness(t, tc.server, func(host *tools.Host) { host.Limits.OutputBytes = limit })

		got := h.call(t, tc.tool, tc.args, false)
		if len(got) > limit {
			t.Errorf("%s: reply is %d bytes, over the %d-byte limit", tc.name, len(got), limit)
		}

		if !strings.Contains(got, "aaaa") {
			t.Errorf("%s: reply no longer quotes the input at all:\n%s", tc.name, got)
		}

		for _, r := range h.last(t, 0).Facts.Repos {
			if strings.Contains(r, "aaaa") {
				t.Errorf("%s: audit names the model's %d-byte repository, which the index never returned", tc.name, len(r))
			}
		}
	}
}
