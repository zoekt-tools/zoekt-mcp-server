package e2e_test

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func stdioConfig(t *testing.T, addr string) string {
	t.Helper()

	const example = "../../examples/local.yaml"

	b, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(b, []byte("address: "+addr+"\n")) {
		return example
	}

	re := regexp.MustCompile(`(?m)^  address: .*$`)

	return writeFile(t, "local.yaml", re.ReplaceAll(b, []byte("  address: "+addr)))
}

func TestServeOverStdio(t *testing.T) {
	t.Parallel()
	addr, binary := env(t)
	direct := dialZoekt(t, addr)

	var stderr lockedBuffer

	//nolint:gosec // The test runs the local binary specified by the fixture runner.
	cmd := exec.CommandContext(t.Context(), binary, "serve", "-config", stdioConfig(t, addr))
	cmd.Stderr = &stderr

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "v0"}, nil).
		Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}

	term, path := checkTools(t, cs, direct)
	checkRevisions(t, cs, direct, path)

	err = cs.Close()
	if err != nil {
		t.Logf("close: %v", err)
	}

	audit := auditLines(t, stderr.String(), term, path)

	tools := []string{"list_repos", "keyword_search", "read_file", "list_files", "list_files", "keyword_search"}
	if len(audit) < len(tools) {
		t.Fatalf("got %d audit lines for %d calls and the revisions", len(audit), len(tools))
	}

	for i, tool := range tools {
		if audit[i]["tool"] != tool || audit[i]["outcome"] != "ok" || audit[i]["caller_subject"] != "local" {
			t.Errorf("audit line %d = %v, want %s ok by local", i, audit[i], tool)
		}
	}
}
