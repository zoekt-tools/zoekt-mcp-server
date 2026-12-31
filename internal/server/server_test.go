package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/server"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	clientID  = "1234567890-zoekt.apps.googleusercontent.com"
	publicURL = "https://zoekt-mcp.example.com"
	repo      = "github.com/example/backend"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lockedBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(l.b.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		out = append(out, m)
	}
	return out
}

type fixture struct {
	srv   *server.Server
	audit *lockedBuffer
	zoekt *fakezoekt.Server
}

func newServer(t *testing.T, yaml string) fixture {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{audit: &lockedBuffer{}, zoekt: &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: repo}}}}, nil
		},
	}}
	// SDK session goroutines may log while the test is shutting down.
	logs := &lockedBuffer{}
	t.Cleanup(func() {
		if output := logs.String(); output != "" {
			t.Logf("server logs:\n%s", output)
		}
	})
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	f.srv, err = server.New(t.Context(), cfg, fakezoekt.Dial(t, f.zoekt), logger, slog.New(slog.NewJSONHandler(f.audit, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.srv.Close() })
	return f
}

func serveHTTP(t *testing.T, h http.Handler) string {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL
}

func googleConfig(tokeninfoURL string) string {
	return fmt.Sprintf(`
version: 1
zoekt: {address: "zoekt-webserver:6070"}
listen:
  http: {address: ":8080", publicURL: %q}
authentication:
  google:
    clientID: %q
    allowedDomains: [%s]
    tokeninfoURL: %q
authorization:
  repositories: {none: {}}
`, publicURL, clientID, authtest.AllowedDomain, tokeninfoURL)
}

func TestGoogleContract(t *testing.T) {
	t.Parallel()
	ti := authtest.ServeTokeninfo(t, clientID)
	f := newServer(t, googleConfig(ti.URL))
	authtest.CheckGoogle(t, serveHTTP(t, f.srv.Handler()), publicURL, ti)

	audit := f.audit.lines(t)
	if len(audit) != 3 {
		t.Fatalf("got %d audit lines for 3 tool calls: %v", len(audit), audit)
	}
	for _, line := range audit {
		if line["caller_email"] != authtest.ValidEmail || line["caller_subject"] != authtest.ValidSubject || line["outcome"] != "ok" {
			t.Errorf("audit line %v, want an ok call by the verified caller", line)
		}
	}
}

func TestOIDC(t *testing.T) {
	t.Parallel()
	iss := authtest.ServeIssuer(t)
	f := newServer(t, fmt.Sprintf(`
version: 1
zoekt: {address: "zoekt-webserver:6070"}
listen:
  http: {address: ":8080", publicURL: %q}
authentication:
  oidc: {issuer: %q, audience: zoekt-mcp, allowedDomains: [%s]}
authorization:
  repositories: {none: {}}
`, publicURL, iss.URL, authtest.AllowedDomain))
	base := serveHTTP(t, f.srv.Handler())

	for alg, token := range iss.Forge(t, iss.Claims("zoekt-mcp")) {
		if resp := authtest.Post(t, base+"/mcp", token); resp.Status != http.StatusUnauthorized {
			t.Errorf("forged %s token: %d %q, want 401", alg, resp.Status, resp.Body)
		}
	}
	other := iss.Claims("zoekt-mcp")
	other["email"] = "mallory@other.example"
	if resp := authtest.Post(t, base+"/mcp", iss.Sign(t, jwt.SigningMethodES256, other)); resp.Status != http.StatusForbidden {
		t.Errorf("another domain: %d %q, want 403", resp.Status, resp.Body)
	}

	cs := authtest.Connect(t, base+"/mcp", iss.Sign(t, jwt.SigningMethodRS256, iss.Claims("zoekt-mcp")))
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}})
	if err != nil || res.IsError {
		t.Fatalf("list_repos: %v, %v", res, err)
	}
	if audit := f.audit.lines(t); len(audit) != 1 || audit[0]["caller_email"] != authtest.ValidEmail {
		t.Errorf("audit = %v, want one call by %s", audit, authtest.ValidEmail)
	}

	resp, err := http.Get(base + "/.well-known/oauth-protected-resource") //nolint:noctx // A test request that the test's timeout bounds.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var meta struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil || len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != iss.URL {
		t.Errorf("metadata authorization_servers = %v, %v, want [%s]", meta.AuthorizationServers, err, iss.URL)
	}
}

func TestNoneOnLoopbackHTTP(t *testing.T) {
	t.Parallel()
	f := newServer(t, `
version: 1
zoekt: {address: "127.0.0.1:6070"}
listen:
  http: {address: "127.0.0.1:8080"}
authentication: {none: {}}
`)
	base := serveHTTP(t, f.srv.Handler())
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}}); err != nil || res.IsError {
		t.Fatalf("list_repos: %v, %v", res, err)
	}
	if audit := f.audit.lines(t); len(audit) != 1 || audit[0]["caller_subject"] != "local" {
		t.Errorf("audit = %v, want one call by local", audit)
	}
	if resp := get(t, base+"/.well-known/oauth-protected-resource"); resp != http.StatusNotFound {
		t.Errorf("metadata without authentication: %d, want 404", resp)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", 2<<20) + `"}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/mcp", strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a 2 MiB request: %d, want 413", resp.StatusCode)
	}
}

func get(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestHealthAndReadiness(t *testing.T) {
	t.Parallel()
	ti := authtest.ServeTokeninfo(t, clientID)
	up := serveHTTP(t, newServer(t, googleConfig(ti.URL)).srv.Handler())
	if got := get(t, up+"/healthz"); got != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", got)
	}
	if got := get(t, up+"/readyz"); got != http.StatusOK {
		t.Errorf("/readyz with Zoekt up = %d, want 200", got)
	}

	cfg, err := config.Parse([]byte(googleConfig(ti.URL)))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := closed.Addr().String()
	_ = closed.Close()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	discard := slog.New(slog.DiscardHandler)
	srv, err := server.New(t.Context(), cfg, conn, discard, discard)
	if err != nil {
		t.Fatal(err)
	}
	down := serveHTTP(t, srv.Handler())
	if got := get(t, down+"/healthz"); got != http.StatusOK {
		t.Errorf("/healthz with Zoekt down = %d, want 200", got)
	}
	if got := get(t, down+"/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz with Zoekt down = %d, want 503", got)
	}
	if ti.Calls(authtest.Valid) != 0 {
		t.Error("probes must not reach tokeninfo")
	}
}

func TestRunShutsDownWithCallsInFlight(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		wantErr error
	}{
		{name: "drain calls before the deadline", timeout: 10 * time.Second},
		{name: "close connections after the deadline", timeout: 50 * time.Millisecond, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testShutdown(t, tc.timeout, tc.wantErr)
		})
	}
}

func testShutdown(t *testing.T, timeout time.Duration, wantErr error) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	f := newServer(t, fmt.Sprintf(`
version: 1
zoekt: {address: "127.0.0.1:6070"}
listen:
  http: {address: %q, shutdownTimeout: %s}
authentication: {none: {}}
`, addr, timeout))
	inList, hold := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	f.zoekt.OnList = func(q query.Q) (*zoekt.RepoList, error) {
		if c, ok := q.(*query.Const); ok && !c.Value {
			return &zoekt.RepoList{}, nil
		}
		close(inList)
		<-hold
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{Name: repo}}}}, nil
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ran := make(chan error, 1)
	go func() { ran <- f.srv.Run(ctx) }()
	base := "http://" + addr
	deadline := time.Now().Add(10 * time.Second)
	for {
		if resp, err := http.Get(base + "/readyz"); err == nil { //nolint:noctx // Polled until the listener is up.
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	called := make(chan error, 1)
	go func() {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}})
		if err == nil && res.IsError {
			err = fmt.Errorf("tool error: %v", res.Content)
		}
		called <- err
	}()
	<-inList
	stop()
	if wantErr == nil {
		select {
		case err := <-ran:
			t.Fatalf("Run returned %v with a call in flight", err)
		case <-time.After(200 * time.Millisecond):
		}
		release()
	}
	select {
	case err := <-ran:
		if !errors.Is(err, wantErr) {
			t.Errorf("Run returned %v, want %v", err, wantErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	select {
	case err := <-called:
		if (err == nil) != (wantErr == nil) {
			t.Errorf("call in flight returned %v for shutdown with %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Error("the call's connection stayed open after shutdown")
	}
	if resp, err := http.Get(base + "/healthz"); err == nil { //nolint:noctx // Expected to fail at once.
		_ = resp.Body.Close()
		t.Error("the listener still accepts connections after Run returned")
	}
}

func githubConfig(t *testing.T, tokeninfoURL, githubURL, listen string, identities string) string {
	t.Helper()
	dir := t.TempDir()
	users, token := filepath.Join(dir, "github-users.yaml"), filepath.Join(dir, "github-token")
	if err := os.WriteFile(users, []byte(identities), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte(githubtest.Token), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`
version: 1
zoekt: {address: "zoekt-webserver:6070"}
listen:
  http: {address: %q, publicURL: "http://%s"}
authentication:
  google:
    clientID: %q
    allowedDomains: [%s]
    tokeninfoURL: %q
authorization:
  repositories:
    github:
      orgs: [example]
      token: {file: %q}
      apiURL: %q
      identity:
        file: {path: %q}
`, listen, listen, clientID, authtest.AllowedDomain, tokeninfoURL, token, githubURL, users)
}

func TestGitHubRepositories(t *testing.T) {
	t.Parallel()
	ti := authtest.ServeTokeninfo(t, clientID)
	created := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	gh := githubtest.Serve(t, 100, githubtest.Org{
		Login: "example",
		Repos: []githubtest.Repo{
			{Name: "backend", Created: created, Collaborators: []githubtest.Collaborator{{ID: 101, Login: "alice", Pull: true}}},
			{Name: "secret", Created: created},
		},
	})
	listen := freeAddr(t)
	f := newServer(t, githubConfig(t, ti.URL, gh.URL, listen, authtest.ValidEmail+": 101\n"))
	indexedNow := zoekt.IndexMetadata{IndexTime: time.Now()}
	f.zoekt.OnList = func(q query.Q) (*zoekt.RepoList, error) {
		names := []string{repo}
		if _, restricted := q.(*query.And); !restricted {
			names = append(names, "github.com/example/secret")
		}
		var list zoekt.RepoList
		for _, n := range names {
			list.Repos = append(list.Repos, &zoekt.RepoListEntry{Repository: zoekt.Repository{Name: n}, IndexMetadata: indexedNow})
		}
		return &list, nil
	}
	cs := authtest.Connect(t, serveHTTP(t, f.srv.Handler())+"/mcp", authtest.Valid)
	listRepos := func() string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}})
		if err != nil || res.IsError {
			t.Fatalf("list_repos: %v, %v", res, err)
		}
		text, _ := res.Content[0].(*mcp.TextContent)
		return text.Text
	}

	if got := listRepos(); !strings.Contains(got, "unavailable") || len(gh.Requests()) != 0 {
		t.Errorf("before Run: %q after %d GitHub requests, want the unavailable Reason and no request", got, len(gh.Requests()))
	}

	ctx, stop := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- f.srv.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	got := listRepos()
	for !strings.Contains(got, repo) {
		if time.Now().After(deadline) {
			t.Fatalf("list_repos after Run started: %q, want %s", got, repo)
		}
		time.Sleep(20 * time.Millisecond)
		got = listRepos()
	}
	requests := len(gh.Requests())
	for range 3 {
		if got := listRepos(); strings.Contains(got, "secret") {
			t.Errorf("list_repos = %q, names the repository alice may not read", got)
		}
	}
	if n := len(gh.Requests()); n != requests {
		t.Errorf("three tool calls made %d GitHub requests, want none", n-requests)
	}
	stop()
	select {
	case err := <-ran:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}

	lines := f.audit.lines(t)
	if last := lines[len(lines)-1]; last["github_user"] != "101" || last["grants_age_s"] == nil {
		t.Errorf("audit line %v, want github_user 101 and grants_age_s", last)
	}
	if first := lines[0]; first["github_user"] != "101" || first["results"] != 0.0 {
		t.Errorf("audit line before Run %v, want github_user 101 and no results", first)
	}
}

func TestGitHubNeedsItsFiles(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100)
	yaml := githubConfig(t, "https://oauth2.googleapis.com/tokeninfo", gh.URL, "127.0.0.1:8080", "alice@example.com: 101\n")
	for name, edit := range map[string]func(string) string{
		"missing identity file": func(y string) string { return strings.Replace(y, "github-users.yaml", "absent.yaml", 1) },
		"missing token file":    func(y string) string { return strings.Replace(y, "github-token", "absent-token", 1) },
	} {
		cfg, err := config.Parse([]byte(edit(yaml)))
		if err != nil {
			t.Fatal(err)
		}
		discard := slog.New(slog.DiscardHandler)
		if _, err := server.New(t.Context(), cfg, fakezoekt.Dial(t, &fakezoekt.Server{}), discard, discard); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func linkConfig(t *testing.T, issuer, githubURL string) string {
	t.Helper()
	dir := t.TempDir()
	token, web, app := filepath.Join(dir, "github-token"), filepath.Join(dir, "web-secret"), filepath.Join(dir, "app-secret")
	for path, value := range map[string]string{token: githubtest.Token, web: "web-secret", app: githubtest.ClientSecret} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf(`
version: 1
zoekt: {address: "zoekt-webserver:6070"}
listen:
  http: {address: ":8080", publicURL: %q}
authentication:
  oidc: {issuer: %q, audience: zoekt-mcp, allowedDomains: [%s]}
authorization:
  repositories:
    github:
      orgs: [example]
      token: {file: %q}
      apiURL: %q
      identity:
        link:
          oidc: {clientID: zoekt-mcp-link, clientSecret: {file: %q}}
          github: {clientID: %q, clientSecret: {file: %q}, webURL: %q}
          store: {file: {path: %q}}
`, publicURL, issuer, authtest.AllowedDomain, token, githubURL, web, githubtest.ClientID, app, githubURL, filepath.Join(dir, "github-links.json"))
}

func TestGitHubLink(t *testing.T) {
	t.Parallel()
	iss := authtest.ServeIssuer(t)
	gh := githubtest.Serve(t, 100)
	f := newServer(t, linkConfig(t, iss.URL, gh.URL))
	base := serveHTTP(t, f.srv.Handler())

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/link", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, iss.URL+"/authorize?") {
		t.Errorf("GET /link: %d to %q, want a redirect to the issuer", resp.StatusCode, loc)
	}

	cs := authtest.Connect(t, base+"/mcp", iss.Sign(t, jwt.SigningMethodRS256, iss.Claims("zoekt-mcp")))
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRepos), Arguments: map[string]any{"query": ""}})
	if err != nil || res.IsError {
		t.Fatalf("list_repos: %v, %v", res, err)
	}
	if text, _ := res.Content[0].(*mcp.TextContent); !strings.Contains(text.Text, "Open "+publicURL+"/link in a browser") {
		t.Errorf("list_repos before linking = %q, want the link page", text.Text)
	}
	if lines := f.audit.lines(t); len(lines) != 1 || lines[0]["github_user"] != "unlinked" {
		t.Errorf("audit = %v, want one unlinked call", lines)
	}
}

func TestGitHubLinkNeedsItsSecretsAndStore(t *testing.T) {
	t.Parallel()
	yaml := linkConfig(t, "https://idp.example.com", "https://api.github.example.com")
	for name, edit := range map[string]func(string) string{
		"missing web client secret": func(y string) string { return strings.Replace(y, "web-secret", "absent", 1) },
		"missing App client secret": func(y string) string { return strings.Replace(y, "app-secret", "absent", 1) },
		"missing store directory":   func(y string) string { return strings.Replace(y, "github-links.json", "absent/github-links.json", 1) },
	} {
		cfg, err := config.Parse([]byte(edit(yaml)))
		if err != nil {
			t.Fatal(err)
		}
		discard := slog.New(slog.DiscardHandler)
		if _, err := server.New(t.Context(), cfg, fakezoekt.Dial(t, &fakezoekt.Server{}), discard, discard); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

func TestPluginToolOverHTTP(t *testing.T) {
	t.Parallel()
	const commit = "0123456789abcdef0123456789abcdef01234567"
	fileContent := []byte("package backend\n\nfunc HandleAuth() {}\n")
	authIdx := bytes.Index(fileContent, []byte("HandleAuth"))

	var pluginCalls int
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1alpha1/tools", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tools": [
				{
					"name": "hidden_tool",
					"title": "Hidden",
					"description": "Not allowlisted.",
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
							"query": {"type": "string"}
						},
						"required": ["repo", "query"]
					},
					"repoArg": "repo",
					"extensionPoints": ["pre_search", "annotate"]
				}
			]
		}`))
	})
	mux.HandleFunc("POST /v1alpha1/pre-search", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pluginCalls++
		mu.Unlock()
		var body struct {
			Arguments struct {
				Query string `json:"query"`
			} `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if body.Arguments.Query == "bad" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"userError":"query is too vague"}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"paths": ["auth.go"],
			"notes": ["ranked by embeddings"]
		}`))
	})
	mux.HandleFunc("POST /v1alpha1/annotate", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Files []struct {
				Path   string `json:"path"`
				SHA256 string `json:"sha256"`
				Size   int    `json:"size"`
			} `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "unexpected annotate payload", http.StatusBadRequest)
			return
		}
		isExpectedFile := len(body.Files) == 1 && body.Files[0].Path == "auth.go" && body.Files[0].Size == len(fileContent)
		if !isExpectedFile {
			http.Error(w, "unexpected annotate payload", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"annotations":{"auth.go":[{"start":%d,"end":%d,"kind":"def"}]}}`, authIdx, authIdx+len("HandleAuth"))
	})
	sidecar := httptest.NewServer(mux)
	t.Cleanup(sidecar.Close)

	ti := authtest.ServeTokeninfo(t, clientID)
	yaml := fmt.Sprintf(`
version: 1
zoekt: {address: "zoekt-webserver:6070"}
listen:
  http: {address: ":8080", publicURL: %q}
authentication:
  google:
    clientID: %q
    allowedDomains: [%s]
    tokeninfoURL: %q
authorization:
  repositories: {none: {}}
  tools:
    semantic_search:
      allowedEmails: [%s]
plugins:
  - name: semantic
    endpoint: %q
    tools: [semantic_search]
`, publicURL, clientID, authtest.AllowedDomain, ti.URL, authtest.ValidEmail, sidecar.URL)

	f := newServer(t, yaml)
	f.zoekt.OnList = func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
			Name:     repo,
			Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
		}}}}, nil
	}
	f.zoekt.OnSearch = func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		return &zoekt.SearchResult{
			FileCount: 1,
			Files: []zoekt.FileMatch{{
				Repository: repo,
				FileName:   "auth.go",
				Version:    commit,
				Branches:   []string{"HEAD"},
				Content:    fileContent,
			}},
		}, nil
	}

	base := serveHTTP(t, f.srv.Handler())
	cs := authtest.Connect(t, base+"/mcp", authtest.Valid)

	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range listed.Tools {
		names = append(names, tl.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "semantic_search") || strings.Contains(strings.Join(names, ","), "hidden_tool") {
		t.Fatalf("listed tools = %v, want semantic_search and not hidden_tool", names)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "semantic_search",
		Arguments: map[string]any{"repo": repo, "query": "authentication"},
	})
	if err != nil || res.IsError {
		t.Fatalf("semantic_search: %v, %v", res, err)
	}
	text, _ := res.Content[0].(*mcp.TextContent)
	if !strings.Contains(text.Text, "3: func HandleAuth() {}  [def]") || !strings.Contains(text.Text, "ranked by embeddings") {
		t.Errorf("unexpected result:\n%s", text.Text)
	}

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "semantic_search",
		Arguments: map[string]any{"repo": repo, "query": "bad"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected userError tool error, got %v, %v", res, err)
	}
	if tc, _ := res.Content[0].(*mcp.TextContent); tc.Text != "query is too vague" {
		t.Errorf("userError text = %q, want %q", tc.Text, "query is too vague")
	}

	audit := f.audit.lines(t)
	if len(audit) != 2 || audit[0]["tool"] != "semantic_search" || audit[0]["outcome"] != "ok" || audit[1]["outcome"] != "tool_error" {
		t.Errorf("audit = %v", audit)
	}
	mu.Lock()
	calls := pluginCalls
	mu.Unlock()
	if calls != 2 {
		t.Errorf("plugin /v1alpha1/pre-search count = %d, want 2", calls)
	}

	// Verify authorization.tools denies unlisted callers before calling the plugin.
	deniedYAML := strings.Replace(yaml, authtest.ValidEmail, "someone-else@"+authtest.AllowedDomain, 1)
	denied := newServer(t, deniedYAML)
	deniedCS := authtest.Connect(t, serveHTTP(t, denied.srv.Handler())+"/mcp", authtest.Valid)
	res, err = deniedCS.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "semantic_search",
		Arguments: map[string]any{"repo": repo, "query": "authentication"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("denied call = %v, %v, want tool error", res, err)
	}
	if tc, _ := res.Content[0].(*mcp.TextContent); !strings.Contains(tc.Text, "access denied") {
		t.Errorf("denied text = %q, want access denied", tc.Text)
	}
	mu.Lock()
	afterDenyCalls := pluginCalls
	mu.Unlock()
	if afterDenyCalls != calls {
		t.Errorf("denied call reached plugin sidecar (%d -> %d)", calls, afterDenyCalls)
	}
	if lines := denied.audit.lines(t); len(lines) != 1 || lines[0]["tool"] != "semantic_search" || lines[0]["outcome"] != "denied" {
		t.Errorf("denied audit = %v", lines)
	}
}

func textContent(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("tool result content[0] has type %T, want *mcp.TextContent", res.Content[0])
	}
	return tc.Text
}

func TestGitHistoryToolsOverHTTP(t *testing.T) {
	t.Parallel()
	const yaml = `
version: 1
zoekt: {address: "127.0.0.1:6070"}
listen: {http: {address: "127.0.0.1:0"}}
authentication: {none: {}}
`
	calls := []mcp.CallToolParams{
		{Name: string(tools.ListRefs), Arguments: map[string]any{"repo": repo}},
		{Name: string(tools.CompareRevisions), Arguments: map[string]any{"repo": repo, "base": "v1", "head": "HEAD"}},
		{Name: string(tools.CommitSearch), Arguments: map[string]any{"repos": []string{repo}}},
	}
	for _, tt := range []struct {
		name   string
		enable bool
	}{
		{name: "disabled"},
		{name: "configured before first snapshot", enable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := yaml
			if tt.enable {
				cfg += fmt.Sprintf("gitHistory: {path: %q}\n", t.TempDir())
			}
			f := newServer(t, cfg)
			base := serveHTTP(t, f.srv.Handler())
			client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).
				Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			listed, err := client.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, call := range calls {
				present := slices.ContainsFunc(listed.Tools, func(tool *mcp.Tool) bool { return tool.Name == call.Name })
				if present != tt.enable {
					t.Errorf("tools/list contains %s = %t, want %t", call.Name, present, tt.enable)
				}
				if !present || !tt.enable {
					continue
				}
				res, err := client.CallTool(t.Context(), &call)
				if err != nil {
					t.Fatalf("tools/call %s: %v", call.Name, err)
				}
				if !res.IsError || textContent(t, res) != "Git history is temporarily unavailable" {
					t.Errorf("%s should report the missing catalog: %+v", call.Name, res)
				}
			}
		})
	}
}

func TestSCIPDirReadinessAndHotReload(t *testing.T) {
	t.Parallel()
	const (
		commit   = "1234567890abcdef1234567890abcdef12345678"
		symServe = "scip-go gomod github.com/example/backend v1.0.0 backend/Serve()."
	)
	content := "package backend\n\nfunc Serve() {}\n\nfunc main() { Serve() }\n"

	tmp := t.TempDir()
	scipDir := filepath.Join(tmp, "scip")
	if err := os.MkdirAll(scipDir, 0o750); err != nil {
		t.Fatal(err)
	}
	listen := freeAddr(t)
	yaml := fmt.Sprintf(`
version: 1
zoekt: {address: "127.0.0.1:6070"}
scip:
  source:
    dir:
      path: %q
      pollInterval: 20ms
listen:
  http: {address: %q}
authentication: {none: {}}
`, scipDir, listen)

	f := newServer(t, yaml)
	f.zoekt.OnList = func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
			Name:     repo,
			Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
		}}}}, nil
	}
	f.zoekt.OnSearch = func(_ query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
		if opts != nil && opts.Whole {
			return &zoekt.SearchResult{
				FileCount: 1,
				Files: []zoekt.FileMatch{{
					Repository: repo,
					FileName:   "server.go",
					Version:    commit,
					Content:    []byte(content),
				}},
			}, nil
		}
		return &zoekt.SearchResult{
			FileCount:  1,
			MatchCount: 1,
			Files: []zoekt.FileMatch{{
				Repository: repo,
				FileName:   "server.go",
				LineMatches: []zoekt.LineMatch{{
					LineNumber: 3,
					Line:       []byte("func Serve() {}\n"),
				}},
			}},
		}, nil
	}

	ctx, stop := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- f.srv.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-ran:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	})

	base := "http://" + listen
	deadline := time.Now().Add(10 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/readyz", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("/readyz did not return 200 with empty SCIP dir")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var toolNames []string
	for _, tl := range listed.Tools {
		toolNames = append(toolNames, tl.Name)
	}
	if !slices.Contains(toolNames, "go_to_definition") || !slices.Contains(toolNames, "find_references") {
		t.Fatalf("tools = %v, want go_to_definition and find_references", toolNames)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      string(tools.GoToDefinition),
		Arguments: map[string]any{"repo": repo, "path": "server.go", "symbol": "Serve"},
	})
	if err != nil || res.IsError {
		t.Fatalf("fallback go_to_definition: %v, %v", res, err)
	}
	if text := textContent(t, res); !strings.Contains(text, "Note: approximate result from Zoekt ctags") {
		t.Errorf("before snapshot = %q, want ctags fallback note", text)
	}

	stagingDir := filepath.Join(tmp, "staging")
	srcMetaDir := filepath.Join(stagingDir, "src", "example", "backend")
	rawRepoDir := filepath.Join(stagingDir, "raw", "example", "backend")
	if err := os.MkdirAll(srcMetaDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rawRepoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	metaBytes, err := json.Marshal(scip.SourceMetadata{
		Repo:          repo,
		Commit:        commit,
		DefaultBranch: "main",
		Languages:     []string{"Go"},
		FetchedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMetaDir, "source.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	defOcc := &scippb.Occurrence{Symbol: symServe, SymbolRoles: int32(scippb.SymbolRole_Definition)}
	defOcc.SetSourceRange(scippb.Range{
		Start: scippb.Position{Line: 2, Character: 5},
		End:   scippb.Position{Line: 2, Character: 10},
	})
	refOcc := &scippb.Occurrence{Symbol: symServe, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)}
	refOcc.SetSourceRange(scippb.Range{
		Start: scippb.Position{Line: 4, Character: 14},
		End:   scippb.Position{Line: 4, Character: 19},
	})
	rawSCIP, err := proto.Marshal(&scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "server.go",
			Language:     "Go",
			Occurrences:  []*scippb.Occurrence{defOcc, refOcc},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rawRepoDir, commit+"-1.scip"), rawSCIP, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scip.CompactStagingDir(t.Context(), stagingDir, scipDir); err != nil {
		t.Fatalf("CompactStagingDir: %v", err)
	}

	var defText string
	deadline = time.Now().Add(5 * time.Second)
	for {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      string(tools.GoToDefinition),
			Arguments: map[string]any{"repo": repo, "path": "server.go", "symbol": "Serve"},
		})
		if err != nil || res.IsError {
			t.Fatalf("hot-loaded go_to_definition: %v, %v", res, err)
		}
		defText = textContent(t, res)
		if strings.Contains(defText, repo+" server.go:3:6") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("go_to_definition did not switch to hot-loaded SCIP snapshot; last:\n%s", defText)
		}
		time.Sleep(25 * time.Millisecond)
	}

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      string(tools.FindReferences),
		Arguments: map[string]any{"repo": repo, "path": "server.go", "symbol": "Serve"},
	})
	if err != nil || res.IsError {
		t.Fatalf("hot-loaded find_references: %v, %v", res, err)
	}
	if text := textContent(t, res); !strings.Contains(text, "1 reference for Serve.") || !strings.Contains(text, "5: func main() { Serve() }") {
		t.Errorf("find_references = %q", text)
	}
}
