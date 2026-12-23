package e2e_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/zoekt"
	webserverv1 "github.com/sourcegraph/zoekt/grpc/protos/zoekt/webserver/v1"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// exec writes the server's stderr from its own goroutine.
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

func env(t *testing.T) (string, string) {
	t.Helper()

	addr, binary := os.Getenv("ZOEKT_ADDR"), os.Getenv("E2E_BINARY")
	if addr == "" || binary == "" {
		t.Skip("set ZOEKT_ADDR and E2E_BINARY, or run test/e2e/local.sh")
	}

	return addr, binary
}

func writeFile(t *testing.T, name string, b []byte) string {
	t.Helper()
	dir := t.TempDir()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	err = root.WriteFile(name, b, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Join(dir, name)
}

// zoektDirect asks Zoekt with no server in between, as the oracle.
type zoektDirect struct {
	rpc webserverv1.WebserverServiceClient
}

func dialZoekt(t *testing.T, addr string) zoektDirect {
	t.Helper()

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return zoektDirect{webserverv1.NewWebserverServiceClient(conn)}
}

func (z zoektDirect) repos(t *testing.T) []string {
	t.Helper()

	resp, err := z.rpc.List(t.Context(), &webserverv1.ListRequest{
		Query: query.QToProto(&query.Const{Value: true}),
		Opts:  (&zoekt.ListOptions{Field: zoekt.RepoListFieldRepos}).ToProto(),
	})
	if err != nil {
		t.Fatal(err)
	}

	repos := zoekt.RepoListFromProto(resp).Repos

	names := make([]string, 0, len(repos))
	for _, e := range repos {
		names = append(names, e.Repository.Name)
	}

	slices.Sort(names)

	return names
}

func (z zoektDirect) repo(t *testing.T, name string) *zoekt.Repository {
	t.Helper()

	resp, err := z.rpc.List(t.Context(), &webserverv1.ListRequest{
		Query: query.QToProto(query.NewRepoSet(name)),
		Opts:  (&zoekt.ListOptions{Field: zoekt.RepoListFieldRepos}).ToProto(),
	})
	if err != nil {
		t.Fatal(err)
	}

	list := zoekt.RepoListFromProto(resp).Repos
	if len(list) != 1 {
		t.Fatalf("Zoekt lists %d repositories named %s", len(list), name)
	}

	return &list[0].Repository
}

func (z zoektDirect) search(t *testing.T, q string, opts *zoekt.SearchOptions) *zoekt.SearchResult {
	t.Helper()

	parsed, err := query.Parse(q)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := z.rpc.Search(t.Context(), &webserverv1.SearchRequest{Query: query.QToProto(parsed), Opts: opts.ToProto()})
	if err != nil {
		t.Fatal(err)
	}

	return zoekt.SearchResultFromProto(resp, nil, nil)
}

func text(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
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

	if res.IsError {
		t.Fatalf("%s returned a tool error: %s", tool, b.String())
	}

	return b.String()
}

// checkTools returns the term and the path it read, which no audit line may
// carry.
func checkTools(t *testing.T, cs *mcp.ClientSession, direct zoektDirect) (string, string) {
	t.Helper()
	allRepos := direct.repos(t)

	repo := os.Getenv("E2E_REPO")
	if repo == "" {
		repo = allRepos[0]
	}

	term := os.Getenv("E2E_TERM")
	if term == "" {
		term = "func|class|def|package"
	}

	listed := text(t, cs, "list_repos", map[string]any{"query": ""})
	t.Logf("list_repos:\n%s", listed)

	if want := count(len(allRepos), "repository", "repositories") + ".\n"; !strings.HasPrefix(listed, want) {
		t.Errorf("list_repos does not start with %q, which Zoekt's own List gives", want)
	}

	for _, name := range allRepos {
		if !strings.Contains(listed, "\n"+name+"  ") {
			t.Errorf("list_repos does not list %s", name)
		}
	}

	q := fmt.Sprintf("repo:^%s$ /%s/", regexp.QuoteMeta(repo), term)
	found := text(t, cs, "keyword_search", map[string]any{"query": q})
	t.Logf("keyword_search %q:\n%s", q, found)

	oracle := direct.search(
		t,
		fmt.Sprintf("repo:^%s$ case:no %s", regexp.QuoteMeta(repo), term),
		&zoekt.SearchOptions{MaxDocDisplayCount: 1},
	)
	if oracle.FileCount == 0 {
		t.Fatalf("Zoekt finds nothing for %q; pick E2E_REPO and E2E_TERM that match", q)
	}

	checkFileCount(t, found, oracle.FileCount)

	path := ""
	for l := range strings.SplitSeq(found, "\n") {
		if rest, ok := strings.CutPrefix(l, repo+" "); ok && path == "" {
			path = rest
		}
	}

	if path == "" {
		t.Fatalf("keyword_search shows no file of %s", repo)
	}

	read := text(t, cs, "read_file", map[string]any{"repo": repo, "path": path, "endLine": 20})
	t.Logf("read_file %s %s:\n%s", repo, path, read)

	whole := direct.search(
		t,
		fmt.Sprintf("repo:^%s$ file:^%s$", regexp.QuoteMeta(repo), regexp.QuoteMeta(path)),
		&zoekt.SearchOptions{Whole: true, MaxDocDisplayCount: 1},
	)
	if len(whole.Files) != 1 {
		t.Fatalf("Zoekt has %d files for %s %s", len(whole.Files), repo, path)
	}

	lines := strings.Split(string(whole.Files[0].Content), "\n")
	for i := range min(20, len(lines)-1) {
		if want := fmt.Sprintf("\n%d: %s\n", i+1, strings.TrimSuffix(lines[i], "\r")); !strings.Contains(read+"\n", want) {
			t.Errorf("read_file line %d is not Zoekt's %q", i+1, lines[i])
		}
	}

	checkListFiles(t, cs, direct, repo)
	checkSymbols(t, cs, direct, repo)

	return term, path
}

// checkSymbols finds a definition in repo with type:symbol when Zoekt has
// symbol data for it, and is told that it has none otherwise.
func checkSymbols(t *testing.T, cs *mcp.ClientSession, direct zoektDirect, repo string) {
	t.Helper()

	q := fmt.Sprintf("type:symbol repo:^%s$ /./", regexp.QuoteMeta(repo))
	found := text(t, cs, "keyword_search", map[string]any{"query": q})
	t.Logf("keyword_search %q:\n%s", q, found)

	switch {
	case !direct.repo(t, repo).HasSymbols:
		if !strings.HasPrefix(found, "No symbol data") {
			t.Errorf("type:symbol in %s, which has no symbol data, says %q", repo, found)
		}
	case !regexp.MustCompile(`(?m)^\d+: .*  \[\w+\]$`).MatchString(found):
		t.Errorf("type:symbol in %s shows no definition with its kind", repo)
	}
}

// checkRevisions reads path at every revision that names the indexed HEAD,
// and checks that another one names the indexed commit instead.
func checkRevisions(t *testing.T, cs *mcp.ClientSession, direct zoektDirect, path string) {
	t.Helper()

	repo := os.Getenv("E2E_REPO")
	if repo == "" {
		repo = direct.repos(t)[0]
	}

	r := direct.repo(t, repo)
	revs := []string{"HEAD"}

	for _, b := range r.Branches {
		if b.Name == "HEAD" {
			revs = append(revs, b.Version[:7])
		}
	}

	if b := r.RawConfig["default-branch"]; b != "" {
		revs = append(revs, b)
	} else if strings.HasPrefix(repo, "github.com/e2e/") {
		t.Errorf("%s has no zoekt.default-branch, which scripts/zoekt.sh sync records", repo)
	}

	for _, rev := range revs {
		text(t, cs, "read_file", map[string]any{"repo": repo, "path": path, "endLine": 1, "revision": rev})
	}

	got, isError := call(t, cs, "read_file", map[string]any{"repo": repo, "path": path, "revision": "no-such-branch"})
	if !isError || !strings.Contains(got, "at commit "+revs[1]) {
		t.Errorf(
			"read_file at revision no-such-branch: %q (error %v), want an error that names commit %s",
			got,
			isError,
			revs[1],
		)
	}
}

// checkListFiles compares list_files of the root, directly and recursively,
// with the paths Zoekt itself has.
func checkListFiles(t *testing.T, cs *mcp.ClientSession, direct zoektDirect, repo string) {
	t.Helper()
	all := direct.search(
		t,
		fmt.Sprintf("repo:^%s$ file:.", regexp.QuoteMeta(repo)),
		&zoekt.SearchOptions{MaxDocDisplayCount: 10_000},
	)

	const dir = ""

	var want []string

	for _, f := range all.Files {
		rest, ok := strings.CutPrefix(f.FileName, dir)
		if !ok {
			continue
		}

		entry := f.FileName
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			entry = dir + rest[:i+1]
		}

		if !slices.Contains(want, entry) {
			want = append(want, entry)
		}
	}

	listed := text(t, cs, "list_files", map[string]any{"repo": repo, "path": dir})
	t.Logf("list_files %s %q:\n%s", repo, dir, listed)
	_, body, _ := strings.Cut(listed, "\n\n")
	body, _, _ = strings.Cut(body, "\n\n")
	got := strings.Split(body, "\n")

	recursive := text(t, cs, "list_files", map[string]any{"repo": repo, "recursive": true})
	if want := count(all.FileCount, "file", "files") + " in " + repo + " at HEAD."; !strings.HasPrefix(recursive, want) {
		header, _, _ := strings.Cut(recursive, "\n")
		t.Errorf("recursive list_files header %q, want %q", header, want)
	}

	if len(all.Files) < all.FileCount {
		return
	}

	slices.Sort(want)

	sorted := slices.Clone(got)
	slices.Sort(sorted)

	if !slices.Equal(sorted, want) {
		t.Errorf("list_files %s %q lists %v, want %v", repo, dir, got, want)
	}

	for i := 1; i < len(got); i++ {
		if strings.HasSuffix(got[i], "/") && !strings.HasSuffix(got[i-1], "/") {
			t.Errorf("list_files %s %q lists directory %s after file %s", repo, dir, got[i], got[i-1])
		}
	}
}

var filesInHeader = regexp.MustCompile(` in (\d+) files?\.$`)

// checkFileCount compares the file count in a keyword_search reply with
// Zoekt's own. A reply that stopped at a time or match limit says its
// counts are lower bounds, and Zoekt alone has no such limit.
func checkFileCount(t *testing.T, reply string, want int) {
	t.Helper()

	header, _, _ := strings.Cut(reply, "\n")

	m := filesInHeader.FindStringSubmatch(header)
	if m == nil {
		t.Errorf("keyword_search header %q has no file count", header)

		return
	}

	got, _ := strconv.Atoi(m[1])
	if partial := strings.Contains(reply, "counts are lower bounds"); got != want && (!partial || got > want) {
		t.Errorf("keyword_search header %q counts %d files, want %d, which Zoekt counts", header, got, want)
	}
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}

	return fmt.Sprintf("%d %s", n, many)
}

func auditLines(t *testing.T, stderr string, forbidden ...string) []map[string]any {
	t.Helper()

	var audit []map[string]any

	sc := bufio.NewScanner(strings.NewReader(stderr))
	for sc.Scan() {
		var line map[string]any

		err := json.Unmarshal(sc.Bytes(), &line)
		if err != nil {
			t.Errorf("stderr line is not JSON: %q", sc.Text())

			continue
		}

		if line["component"] != "audit" {
			continue
		}

		audit = append(audit, line)

		t.Logf("audit: %s", sc.Text())

		for _, f := range forbidden {
			if strings.Contains(sc.Text(), f) {
				t.Errorf("audit line carries %q: %s", f, sc.Text())
			}
		}
	}

	return audit
}
