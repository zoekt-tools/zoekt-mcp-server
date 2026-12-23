package e2e_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/gcstest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
)

const (
	audience  = "zoekt-mcp"
	webClient = "zoekt-mcp-link"
	webSecret = "e2e-web-client-secret" //nolint:gosec // A test value, not a credential.
)

// linkStore is where a server under test keeps its links: the YAML of
// link.store, the environment it needs, and a way to read what it wrote.
type linkStore struct {
	yaml string
	env  []string
	read func(t *testing.T) []byte
}

func fileStore(t *testing.T) linkStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "github-links.json")

	return linkStore{
		yaml: fmt.Sprintf("{file: {path: %q}}", path),
		read: func(t *testing.T) []byte {
			t.Helper()

			stored, err := os.ReadFile(path) //nolint:gosec // A path in t.TempDir.
			if err != nil {
				t.Fatal(err)
			}

			return stored
		},
	}
}

func gcsStore(t *testing.T) linkStore {
	t.Helper()

	const bucket = "zoekt-mcp-links"

	fake := gcstest.Serve(t)

	return linkStore{
		yaml: fmt.Sprintf("{gcs: {bucket: %s, endpoint: %q}}", bucket, fake.URL),
		env:  []string{"GOOGLE_APPLICATION_CREDENTIALS=" + fake.Credentials(t)},
		read: func(t *testing.T) []byte {
			t.Helper()

			stored, _, ok := fake.Object(bucket, "github-links.json")
			if !ok {
				t.Fatal("the server wrote no object")
			}

			return stored
		},
	}
}

func TestLinkOverHTTP(t *testing.T) {
	t.Parallel()

	for name, store := range map[string]func(*testing.T) linkStore{"file": fileStore, "gcs": gcsStore} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testLink(t, store(t))
		})
	}
}

func testLink(t *testing.T, store linkStore) {
	t.Helper()
	addr, binary := env(t)
	direct := dialZoekt(t, addr)
	r := twoRepos(t, direct)
	gh := githubtest.Serve(t, 100, r.orgs...)
	gh.SignIn(githubtest.User{ID: aliceID, Login: "alice"})

	iss := authtest.ServeIssuer(t)
	iss.RegisterClient(webClient, webSecret)

	listen := freeAddr(t)
	base := "http://" + listen
	config := writeFile(t, "link.yaml", fmt.Appendf(nil, `version: 1
zoekt:
  address: %q
listen:
  http:
    address: %q
    publicURL: %q
    shutdownTimeout: 10s
authentication:
  oidc:
    issuer: %q
    audience: %s
    allowedDomains: [%s]
authorization:
  repositories:
    github:
      orgs: [%s]
      token: {file: %q}
      apiURL: %q
      identity:
        link:
          oidc: {clientID: %s, clientSecret: {file: %q}}
          github: {clientID: %s, clientSecret: {file: %q}, webURL: %q}
          store: %s
`, addr, listen, base, iss.URL, audience, authtest.AllowedDomain, strings.Join(r.orgNames, ", "),
		writeFile(t, "github-token", []byte(githubtest.Token)), gh.URL,
		webClient, writeFile(t, "web-secret", []byte(webSecret)),
		githubtest.ClientID, writeFile(t, "app-secret", []byte(githubtest.ClientSecret)), gh.URL, store.yaml))

	var stderr lockedBuffer

	//nolint:gosec // The test runs the local binary specified by the fixture runner.
	cmd := exec.CommandContext(t.Context(), binary, "serve", "-config", config)
	cmd.Stderr = &stderr

	cmd.Env = append(os.Environ(), store.env...)

	err := cmd.Start()
	if err != nil {
		t.Fatal(err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	waitReady(t, base, exited, &stderr)

	alice := authtest.Connect(t, base+"/mcp", iss.Sign(t, jwt.SigningMethodRS256, iss.Claims(audience)))

	before, isError := call(t, alice, "list_repos", map[string]any{"query": ""})
	if want := "Open " + base + "/link in a browser"; isError || !strings.Contains(before, want) ||
		strings.Contains(before, "github.com/") {
		t.Errorf("list_repos before linking = %q (error %v), want only a reason with %q", before, isError, want)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	browser := &http.Client{Jar: jar, Timeout: 30 * time.Second}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/link", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	page, _ := io.ReadAll(resp.Body)

	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), authtest.ValidEmail) ||
		!strings.Contains(string(page), "alice") {
		t.Fatalf("the link ended at %s with %d:\n%s\n%s", resp.Request.URL, resp.StatusCode, page, &stderr)
	}

	if n := gh.UserTokens(); n != 0 {
		t.Errorf("%d GitHub user tokens are live after the link, want none", n)
	}

	deadline := time.Now().Add(30 * time.Second)

	listed, _ := call(t, alice, "list_repos", map[string]any{"query": ""})
	for strings.Contains(listed, "unavailable") {
		if time.Now().After(deadline) {
			t.Fatalf("list_repos still says %q after 30s\n%s", listed, &stderr)
		}

		time.Sleep(100 * time.Millisecond)

		listed, _ = call(t, alice, "list_repos", map[string]any{"query": ""})
	}

	if !strings.HasPrefix(listed, "1 repository.\n") || !strings.Contains(listed, "\n"+r.allowed+"  ") ||
		strings.Contains(listed, r.forbidden) {
		t.Errorf("list_repos after linking = %q, want exactly %s", listed, r.allowed)
	}

	err = cmd.Process.Signal(syscall.SIGTERM)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("after SIGTERM: %v, want exit status 0\n%s", err, &stderr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not exit within 15s of SIGTERM")
	}

	stored := store.read(t)
	if !strings.Contains(string(stored), fmt.Sprintf(`"githubID": %d`, aliceID)) {
		t.Errorf("the store does not bind alice:\n%s", stored)
	}

	secrets := append(append(iss.Issued(), gh.Issued()...), webSecret, githubtest.ClientSecret)
	for _, c := range jar.Cookies(resp.Request.URL) {
		secrets = append(secrets, c.Value)
	}

	for what, text := range map[string]string{"the store": string(stored), "the log": stderr.String(), "the page": string(page)} {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s holds the secret %q", what, s)
			}
		}
	}
}
