package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/zoekt"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
)

const aliceID = 101

// githubName splits a Zoekt name such as github.com/org/name.
func githubName(repo string) (string, string, bool) {
	rest, ok := strings.CutPrefix(repo, "github.com/")
	owner, name, found := strings.Cut(rest, "/")

	return owner, name, ok && found && owner != "" && name != "" && !strings.Contains(name, "/")
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}

	var b strings.Builder

	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}

	return b.String(), res.IsError
}

type readers struct {
	allowed, forbidden string
	orgs               []githubtest.Org
	orgNames           []string
}

func twoRepos(t *testing.T, direct zoektDirect) readers {
	t.Helper()
	all := direct.repos(t)

	r := readers{allowed: os.Getenv("E2E_REPO")}
	if r.allowed == "" && len(all) > 0 {
		r.allowed = all[0]
	}

	for _, name := range all {
		if _, _, ok := githubName(name); ok && name != r.allowed {
			r.forbidden = name

			break
		}
	}

	allowedOwner, allowedName, ok := githubName(r.allowed)
	if !ok || r.forbidden == "" {
		t.Skipf("the index needs two repositories under github.com/<org>/, one of them E2E_REPO; it has %v", all)
	}

	forbiddenOwner, forbiddenName, _ := githubName(r.forbidden)
	long := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	orgs := map[string]*githubtest.Org{}
	add := func(owner, name string, reader githubtest.User) {
		o, ok := orgs[strings.ToLower(owner)]
		if !ok {
			o = &githubtest.Org{Login: owner, Base: "null"}
			orgs[strings.ToLower(owner)] = o
		}

		o.Repos = append(
			o.Repos,
			githubtest.Repo{Name: name, Created: long, Collaborators: []githubtest.Collaborator{{User: reader, Pull: true}}},
		)
	}
	add(allowedOwner, allowedName, githubtest.User{ID: aliceID, Login: "alice"})
	add(forbiddenOwner, forbiddenName, githubtest.User{ID: 202, Login: "bob"})

	for login, o := range orgs {
		r.orgs = append(r.orgs, *o)
		r.orgNames = append(r.orgNames, login)
	}

	return r
}

func TestPermissionsOverHTTP(t *testing.T) {
	t.Parallel()
	addr, binary := env(t)
	direct := dialZoekt(t, addr)
	r := twoRepos(t, direct)
	allowed, forbidden := r.allowed, r.forbidden
	forbiddenOwner, forbiddenName, _ := githubName(forbidden)
	absent := "github.com/" + forbiddenOwner + "/zz-absent-e2e"

	term := commonTerm(t, direct, allowed, forbidden)

	forbiddenPaths := direct.search(
		t,
		"repo:^"+regexp.QuoteMeta(forbidden)+"$ "+term,
		&zoekt.SearchOptions{MaxDocDisplayCount: 1},
	)
	if term == "" || len(forbiddenPaths.Files) == 0 {
		t.Fatalf("no term matches in both %s and %s, so nothing could leak", allowed, forbidden)
	}

	forbiddenPath := forbiddenPaths.Files[0].FileName

	gh := githubtest.Serve(t, 100, r.orgs...)

	ti := authtest.ServeTokeninfo(t, clientID)
	listen := freeAddr(t)
	base := "http://" + listen
	users := writeFile(t, "github-users.yaml", fmt.Appendf(nil, "%s: %d\n", authtest.ValidEmail, aliceID))
	token := writeFile(t, "github-token", []byte(githubtest.Token))
	// shutdownTimeout is above the five seconds that net/http waits for a
	// connection that has sent no request, which a client's canceled dial
	// can leave open.
	config := writeFile(t, "github.yaml", fmt.Appendf(nil, `version: 1
zoekt:
  address: %q
listen:
  http:
    address: %q
    publicURL: %q
    shutdownTimeout: 10s
authentication:
  google:
    clientID: %q
    allowedDomains: [%s, other.example]
    tokeninfoURL: %q
authorization:
  repositories:
    github:
      orgs: [%s]
      token: {file: %q}
      apiURL: %q
      identity:
        file: {path: %q}
`, addr, listen, base, clientID, authtest.AllowedDomain, ti.URL, strings.Join(r.orgNames, ", "), token, gh.URL, users))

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

	alice := authtest.Connect(t, base+"/mcp", authtest.Valid)
	deadline := time.Now().Add(30 * time.Second)

	listed, _ := call(t, alice, "list_repos", map[string]any{"query": ""})
	for strings.Contains(listed, "unavailable") {
		if time.Now().After(deadline) {
			t.Fatalf("list_repos still says %q after 30s\n%s", listed, &stderr)
		}

		time.Sleep(100 * time.Millisecond)

		listed, _ = call(t, alice, "list_repos", map[string]any{"query": ""})
	}

	githubCalls := len(gh.Requests())

	{
		if !strings.HasPrefix(listed, "1 repository.\n") || !strings.Contains(listed, "\n"+allowed+"  ") {
			t.Errorf("list_repos = %q, want exactly %s", listed, allowed)
		}

		found, _ := call(t, alice, "keyword_search", map[string]any{"query": "/" + term + "/"})
		oracle := direct.search(
			t,
			"repo:^"+regexp.QuoteMeta(allowed)+"$ case:no "+term,
			&zoekt.SearchOptions{MaxDocDisplayCount: 1},
		)
		checkFileCount(t, found, oracle.FileCount)

		calls := []map[string]any{
			{"tool": "list_repos", "query": ""},
			{"tool": "list_repos", "query": "/"},
			{"tool": "keyword_search", "query": "/" + term + "/ OR repo:."},
			{"tool": "keyword_search", "query": "type:symbol /./ OR repo:."},
			{"tool": "keyword_search", "query": "count:all NOT repo:" + regexp.QuoteMeta(allowed)},
		}
		for _, c := range calls {
			tool, _ := c["tool"].(string)
			delete(c, "tool")

			text, _ := call(t, alice, tool, c)
			if strings.Contains(text, forbidden) || strings.Contains(text, forbiddenOwner+"/"+forbiddenName) {
				t.Errorf("%s %v names %s:\n%s", tool, c, forbidden, text)
			}
		}
	}

	{
		for _, probe := range []struct {
			tool string
			args func(repo string) map[string]any
		}{
			{"read_file", func(r string) map[string]any { return map[string]any{"repo": r, "path": forbiddenPath} }},
			{"read_file", func(r string) map[string]any {
				return map[string]any{"repo": r, "path": forbiddenPath, "revision": "main"}
			}},
			{"list_files", func(r string) map[string]any { return map[string]any{"repo": r} }},
			{"list_files", func(r string) map[string]any {
				return map[string]any{"repo": r, "path": forbiddenPath, "recursive": true}
			}},
			{"list_files", func(r string) map[string]any { return map[string]any{"repo": r, "revision": "HEAD"} }},
			{"keyword_search", func(r string) map[string]any {
				return map[string]any{"query": "type:symbol repo:^" + regexp.QuoteMeta(r) + "$ /./"}
			}},
			{"keyword_search", func(r string) map[string]any {
				return map[string]any{"query": "repo:^" + regexp.QuoteMeta(r) + "$ rev:HEAD /" + term + "/"}
			}},
			{"list_repos", func(r string) map[string]any { return map[string]any{"query": r} }},
		} {
			got, gotErr := call(t, alice, probe.tool, probe.args(forbidden))
			want, wantErr := call(t, alice, probe.tool, probe.args(absent))

			got = strings.ReplaceAll(
				strings.ReplaceAll(got, regexp.QuoteMeta(forbidden), regexp.QuoteMeta(absent)),
				forbidden,
				absent,
			)
			if got != want || gotErr != wantErr {
				t.Errorf(
					"%s on %s: %q (error %v), want what an absent repository gets, %q (error %v)",
					probe.tool,
					forbidden,
					got,
					gotErr,
					want,
					wantErr,
				)
			}
		}
	}

	checkUnlinkedCaller(t, authtest.Connect(t, base+"/mcp", authtest.OtherDomain), map[string]map[string]any{
		"list_repos":     {"query": ""},
		"keyword_search": {"query": "type:symbol /" + term + "/"},
		"read_file":      {"repo": allowed, "path": forbiddenPath},
		"list_files":     {"repo": forbidden},
	})

	if n := len(gh.Requests()); n != githubCalls {
		t.Errorf("the tool calls made %d GitHub requests, want none", n-githubCalls)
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

	log := stderr.String()
	if strings.Contains(log, forbidden) {
		t.Errorf("the server's log names %s:\n%s", forbidden, log)
	}

	checkGitHubUserAudit(t, log, forbidden)
}

// commonTerm is a search term that matches files in both repositories.
func commonTerm(t *testing.T, direct zoektDirect, allowed, forbidden string) string {
	t.Helper()

	for _, candidate := range []string{"hello", "func|def|class|package|import", "."} {
		if direct.search(
			t,
			"repo:^"+regexp.QuoteMeta(forbidden)+"$ "+candidate,
			&zoekt.SearchOptions{MaxDocDisplayCount: 1},
		).FileCount > 0 &&
			direct.search(t, "repo:^"+regexp.QuoteMeta(allowed)+"$ "+candidate, &zoekt.SearchOptions{MaxDocDisplayCount: 1}).FileCount > 0 {
			return candidate
		}
	}

	return ""
}

func checkUnlinkedCaller(t *testing.T, cs *mcp.ClientSession, calls map[string]map[string]any) {
	t.Helper()

	for tool, args := range calls {
		text, isError := call(t, cs, tool, args)
		if isError || !strings.HasPrefix(text, "No GitHub account is linked to your email") ||
			strings.Contains(text, "github.com/") {
			t.Errorf("%s as an unlinked caller: %q (error %v), want only the reason", tool, text, isError)
		}
	}
}

func checkGitHubUserAudit(t *testing.T, log, forbidden string) {
	t.Helper()

	var unlinked, linked int

	for _, line := range auditLines(t, log, forbidden) {
		switch line["github_user"] {
		case "unlinked":
			unlinked++
		case strconv.Itoa(aliceID):
			linked++
		default:
			t.Errorf("audit line %v, want github_user %d or unlinked", line, aliceID)
		}
	}

	if unlinked != 4 || linked == 0 {
		t.Errorf("got %d unlinked and %d linked audit lines, want 4 and some", unlinked, linked)
	}
}
