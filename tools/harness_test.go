package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

type harness struct {
	session *mcp.ClientSession
	zoekt   *fakezoekt.Server

	mu      sync.Mutex
	records []tools.Record
}

func local(context.Context, *mcp.CallToolRequest) (tools.Caller, error) {
	return tools.Caller{Subject: "local"}, nil
}

func newHarness(t *testing.T, zoekt *fakezoekt.Server, edit func(*tools.Host)) *harness {
	t.Helper()

	h := &harness{zoekt: zoekt}

	host := tools.Host{
		Identify: local,
		Policy:   tools.AllowAll,
		Audit: func(_ context.Context, r tools.Record) {
			h.mu.Lock()
			defer h.mu.Unlock()

			h.records = append(h.records, r)
		},
	}
	if edit != nil {
		edit(&host)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)

	err := tools.Register(srv, fakezoekt.Dial(t, zoekt), host)
	if err != nil {
		t.Fatal(err)
	}

	ct, st := mcp.NewInMemoryTransports()

	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ss.Close() })

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	h.session = cs

	return h
}

func (h *harness) call(t *testing.T, name tools.Tool, args any, wantError bool) string {
	t.Helper()

	res, err := h.session.CallTool(t.Context(), &mcp.CallToolParams{Name: string(name), Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}

	var b strings.Builder

	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}

	if res.IsError != wantError {
		t.Fatalf("%s: IsError = %v, want %v; text:\n%s", name, res.IsError, wantError, b.String())
	}

	return b.String()
}

func (h *harness) audit() []tools.Record {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]tools.Record(nil), h.records...)
}

func (h *harness) last(t *testing.T, n int) tools.Record {
	t.Helper()

	recs := h.audit()
	if len(recs) != n+1 {
		t.Fatalf("got %d audit records for one call, want 1", len(recs)-n)
	}

	return recs[n]
}

func jsonArgs(s string) json.RawMessage { return json.RawMessage(s) }
