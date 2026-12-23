package index_test

import (
	"errors"
	"os"
	"slices"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

func realIndex(t *testing.T) *index.Client {
	t.Helper()

	addr := os.Getenv("ZOEKT_ADDR")
	if addr == "" {
		t.Skip("ZOEKT_ADDR is not set")
	}

	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return index.New(conn)
}

func reposOf(h index.Hits) []string {
	var repos []string
	for _, f := range h.Files {
		if !slices.Contains(repos, f.Repo) {
			repos = append(repos, f.Repo)
		}
	}

	return repos
}

func TestRealZoektKeepsEveryQueryInScope(t *testing.T) {
	t.Parallel()
	c := realIndex(t)
	ctx := t.Context()

	all, err := c.View(index.All()).Repos(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(all) < 2 {
		t.Skipf("the index has %d repositories; the test needs two", len(all))
	}

	inside, outside := all[0].Name, all[1].Name

	unrestricted, err := c.View(index.All()).Search(ctx, keyword(t, "func OR package OR import"), index.Want{Files: 200})
	if err != nil {
		t.Fatal(err)
	}

	if got := reposOf(unrestricted); len(got) < 2 {
		t.Fatalf("control: an unrestricted search found only %v", got)
	}

	// The second view holds a union whose other member Zoekt does not index,
	// so it must see what the first one sees.
	for _, scope := range []index.Scope{index.Only(inside), index.Union(index.Only(inside), index.Only("github.com/zoekt-mcp-test/absent"))} {
		checkRealScope(t, c, scope, inside, outside)
	}

	both, err := c.View(index.Union(index.Only(inside), index.Only(outside))).Repos(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(both) != 2 || both[0].Name != min(inside, outside) || both[1].Name != max(inside, outside) {
		t.Errorf("repos in a union of %s and %s: got %v", inside, outside, both)
	}
}

func checkRealScope(t *testing.T, c *index.Client, scope index.Scope, inside, outside string) {
	t.Helper()
	ctx := t.Context()
	view := c.View(scope)
	seen := 0

	for _, text := range []string{
		"func OR package OR import",
		"func OR repo:" + outside,
		"repo:" + outside,
		"(import) OR repo:.",
		"-repo:" + inside + " package",
		"NOT repo:" + inside,
		"/./",
		"case:yes PACKAGE OR repo:" + outside,
		"file:. OR lang:go",
		"count:all /./ OR repo:.",
		"repo:. rev:HEAD package",
		"type:symbol /./ OR repo:.",
	} {
		hits, err := view.Search(ctx, keyword(t, text), index.Want{Files: 200})
		if err != nil {
			t.Fatalf("search %q: %v", text, err)
		}

		seen += len(hits.Files)
		for _, repo := range reposOf(hits) {
			if repo != inside {
				t.Errorf("search %q reached %s through a scope of %s", text, repo, inside)
			}
		}
	}

	if seen == 0 {
		t.Fatalf("no query found anything in %s, so the scope check proved nothing", inside)
	}

	repos, err := view.Repos(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}

	if len(repos) != 1 || repos[0].Name != inside {
		t.Errorf("repos in a scope of %s: got %v", inside, repos)
	}

	paths, err := c.View(index.All()).Paths(ctx, outside, "")
	if err != nil || len(paths.Paths) == 0 {
		t.Fatalf("paths of %s: %+v, %v", outside, paths, err)
	}

	_, err = view.Read(ctx, outside, paths.Paths[0])
	if !errors.Is(err, index.ErrNotFound) {
		t.Errorf("read of an existing file outside the scope: got %v, want ErrNotFound", err)
	}

	doc, err := c.View(index.Only(outside)).Read(ctx, outside, paths.Paths[0])
	if err != nil || doc.Path != paths.Paths[0] || doc.Version == "" {
		t.Errorf("read of %s %s inside its scope: %+v, %v", outside, paths.Paths[0], doc, err)
	}
}

func TestRealZoektDefaultBranchIsHEAD(t *testing.T) {
	t.Parallel()

	repos, err := realIndex(t).View(index.All()).Repos(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range repos {
		if !slices.ContainsFunc(r.Branches, func(b index.Branch) bool { return b.Name == "HEAD" }) {
			t.Errorf("%s has branches %v; read_file and list_files read HEAD", r.Name, r.Branches)
		}
	}
}
