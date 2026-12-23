// Package authtest provides identity providers and authentication checks for tests.
package authtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// CheckGoogle checks the google authentication contract of the server at
// base, which runs against ti, admits AllowedDomain, and has publicURL as its
// listen.http.publicURL. The server must not have seen Valid yet, and it must
// be able to answer list_repos.
func CheckGoogle(t *testing.T, base, publicURL string, ti *Tokeninfo) {
	t.Helper()

	endpoint := base + "/mcp"
	challengeParams := `resource_metadata="` + publicURL + `/.well-known/oauth-protected-resource", scope="email"`

	t.Run("no token is 401 with the metadata challenge", func(t *testing.T) {
		challenge := "Bearer " + challengeParams

		resp := Post(t, endpoint, "")
		if resp.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.Status)
		}

		if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{challenge}) {
			t.Errorf("WWW-Authenticate = %q, want exactly %q", got, challenge)
		}
	})

	t.Run("metadata", func(t *testing.T) {
		checkGoogleMetadata(t, base, publicURL)
	})

	t.Run("a valid token reaches tools/call and is verified once", func(t *testing.T) {
		checkGoogleValidToken(t, endpoint, ti)
	})

	t.Run("refused tokens are 401", func(t *testing.T) {
		checkRefusedTokens(t, endpoint, `Bearer error="invalid_token", `+challengeParams)
	})

	t.Run("a valid token of another domain is 403", func(t *testing.T) {
		resp := Post(t, endpoint, OtherDomain)
		if resp.Status != http.StatusForbidden || strings.Contains(resp.Body, OtherDomain) {
			t.Errorf("%d %q, want 403 without the token", resp.Status, resp.Body)
		}
	})

	t.Run("a tokeninfo failure is not an invalid token and quotes nothing", func(t *testing.T) {
		resp := Post(t, endpoint, Unavailable)
		if resp.Status != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", resp.Status)
		}

		for _, leak := range []string{Unavailable, UnavailableBody, "invalid token"} {
			if strings.Contains(resp.Body, leak) {
				t.Errorf("body %q holds %q", resp.Body, leak)
			}
		}

		if ti.Calls(Unavailable) == 0 {
			t.Error("tokeninfo was not asked")
		}
	})
}

func checkGoogleMetadata(t *testing.T, base, publicURL string) {
	t.Helper()

	want := map[string]any{
		"resource":                 publicURL + "/mcp",
		"authorization_servers":    []any{"https://accounts.google.com"},
		"scopes_supported":         []any{"email"},
		"bearer_methods_supported": []any{"header"},
	}

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		resp, err := http.Get(base + path) //nolint:noctx // A test request that the test's timeout bounds.
		if err != nil {
			t.Fatal(err)
		}

		var got map[string]any

		err = json.NewDecoder(resp.Body).Decode(&got)

		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("GET %s: %d %s, %v", path, resp.StatusCode, resp.Header.Get("Content-Type"), err)
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("GET %s = %v, want %v", path, got, want)
		}
	}
}

func checkGoogleValidToken(t *testing.T, endpoint string, ti *Tokeninfo) {
	t.Helper()

	if n := ti.Calls(Valid); n != 0 {
		t.Fatalf("tokeninfo has already seen Valid %d times", n)
	}

	cs := Connect(t, endpoint, Valid)

	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}

	for _, want := range tools.Tools() {
		if !slices.Contains(names, string(want)) {
			t.Errorf("tools/list = %v, want it to hold %s", names, want)
		}
	}

	for range 3 {
		res, err := cs.CallTool(
			t.Context(),
			&mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}},
		)
		if err != nil {
			t.Fatal(err)
		}

		if res.IsError {
			t.Fatalf("list_repos returned a tool error: %v", res.Content)
		}
	}

	if n := ti.Calls(Valid); n != 1 {
		t.Errorf("tokeninfo saw Valid %d times over one session of five requests, want 1", n)
	}
}

func checkRefusedTokens(t *testing.T, endpoint, challenge string) {
	t.Helper()

	for _, token := range []string{OtherClient, Unverified, Expired, NoEmailScope, Revoked} {
		resp := Post(t, endpoint, token)
		if resp.Status != http.StatusUnauthorized || !strings.HasPrefix(resp.Body, "invalid token") {
			t.Errorf("%s: %d %q, want 401 invalid token", token, resp.Status, resp.Body)
		}

		if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{challenge}) {
			t.Errorf("%s: WWW-Authenticate = %q, want %q", token, got, challenge)
		}

		if strings.Contains(resp.Body, token) {
			t.Errorf("%s: the body quotes the token: %q", token, resp.Body)
		}
	}
}

// Response records an HTTP status, headers, and body for authentication assertions.
type Response struct {
	Status int
	Header http.Header
	Body   string
}

// Post sends an MCP initialization request with the supplied bearer token.
func Post(tb testing.TB, endpoint, token string) Response {
	tb.Helper()

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"authtest","version":"v0"}}}`

	req, err := http.NewRequestWithContext(tb.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		tb.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tb.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		tb.Fatal(err)
	}

	return Response{Status: resp.StatusCode, Header: resp.Header, Body: string(b)}
}

// Connect opens an authenticated MCP HTTP session and closes it during test cleanup.
func Connect(tb testing.TB, endpoint, token string) *mcp.ClientSession {
	tb.Helper()

	hc := &http.Client{Transport: bearer{token: token, next: http.DefaultTransport}}

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "authtest", Version: "v0"}, nil).
		Connect(tb.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc}, nil)
	if err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() { _ = cs.Close() })

	return cs
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	resp, err := b.next.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("bearer: %w", err)
	}

	return resp, nil
}
