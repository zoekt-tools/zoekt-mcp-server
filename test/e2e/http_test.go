package e2e_test

import (
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
)

const clientID = "1234567890-e2e.apps.googleusercontent.com"

func freeAddr(t *testing.T) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = ln.Close() }()

	return ln.Addr().String()
}

func waitReady(t *testing.T, base string, exited <-chan error, stderr *lockedBuffer) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			t.Fatalf("the server exited before it was ready: %v\n%s", err, stderr)
		default:
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/readyz", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatalf("the server was not ready after 30s\n%s", stderr)
}

func TestServeOverHTTP(t *testing.T) {
	t.Parallel()
	addr, binary := env(t)
	direct := dialZoekt(t, addr)
	ti := authtest.ServeTokeninfo(t, clientID)
	listen := freeAddr(t)
	base := "http://" + listen
	config := writeFile(t, "http.yaml", fmt.Appendf(nil, `version: 1
zoekt:
  address: %q
listen:
  http:
    address: %q
    publicURL: %q
    shutdownTimeout: 5s
authentication:
  google:
    clientID: %q
    allowedDomains: [%s]
    tokeninfoURL: %q
authorization:
  repositories: {none: {}}
`, addr, listen, base, clientID, authtest.AllowedDomain, ti.URL))

	var stderr lockedBuffer

	//nolint:gosec // The test runs the local binary specified by the fixture runner.
	cmd := exec.CommandContext(t.Context(), binary, "serve", "-config", config)
	cmd.Stderr = &stderr

	err := cmd.Start()
	if err != nil {
		t.Fatal(err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	waitReady(t, base, exited, &stderr)

	authtest.CheckGoogle(t, base, base, ti)

	term, path := checkTools(t, authtest.Connect(t, base+"/mcp", authtest.Valid), direct)
	if n := ti.Calls(authtest.Valid); n != 1 {
		t.Errorf("tokeninfo saw Valid %d times over two sessions, want 1", n)
	}

	err = cmd.Process.Signal(syscall.SIGTERM)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("after SIGTERM: %v, want exit status 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not exit within 10s of SIGTERM")
	}

	log := stderr.String()
	if !strings.Contains(log, `"msg":"stopped"`) {
		t.Errorf("no stopped line after SIGTERM:\n%s", log)
	}

	for _, token := range []string{authtest.Valid, authtest.OtherDomain, authtest.Revoked, authtest.Unavailable, authtest.UnavailableBody} {
		if strings.Contains(log, token) {
			t.Errorf("the server's log holds %q", token)
		}
	}

	audit := auditLines(t, log, term, path)

	wantTools := []string{
		"list_repos",
		"list_repos",
		"list_repos",
		"list_repos",
		"keyword_search",
		"read_file",
		"list_files",
		"list_files",
		"keyword_search",
	}
	if len(audit) != len(wantTools) {
		t.Fatalf("got %d audit lines for %d calls", len(audit), len(wantTools))
	}

	for i, tool := range wantTools {
		if audit[i]["tool"] != tool || audit[i]["outcome"] != "ok" ||
			audit[i]["caller_email"] != authtest.ValidEmail || audit[i]["caller_subject"] != authtest.ValidSubject {
			t.Errorf("audit line %d = %v, want %s ok by %s", i, audit[i], tool, authtest.ValidEmail)
		}
	}
}
