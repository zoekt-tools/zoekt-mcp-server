package tools_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const historyRepo = "github.com/org/history"

func fixtureHistory(t *testing.T, root string) (base, head string, record map[string]any) {
	t.Helper()
	work := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- Fixed test fixture commands.
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_DATE=2025-02-03T00:00:00Z", "GIT_COMMITTER_DATE=2025-02-03T00:00:00Z")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(work, "init", "-q", "-b", "main")
	git(work, "config", "user.name", "Example Author")
	git(work, "config", "user.email", "author@example.org")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "old line\n")
	write("switch", "file before directory\n")
	git(work, "add", "README.md", "switch")
	git(work, "commit", "-qm", "initial readme")
	base = git(work, "rev-parse", "HEAD")
	git(work, "tag", "-am", "release", "v1")
	git(work, "branch", "topic/old")
	write("README.md", "new line\n")
	write("new.go", "package example\n")
	if err := os.Remove(filepath.Join(work, "switch")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "switch"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("switch/child.txt", "directory child line\n")
	if err := os.Symlink("README.md", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "--all")
	git(work, "commit", "-qm", "update source")
	head = git(work, "rev-parse", "HEAD")
	bare := filepath.Join(root, "repos", "42", "snapshot.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o700); err != nil {
		t.Fatal(err)
	}
	git(work, "clone", "-q", "--no-local", "--bare", work, bare)
	git(bare, "gc", "--prune=now")
	git(bare, "pack-refs", "--all")
	git(bare, "commit-graph", "write", "--reachable", "--changed-paths")
	for _, entry := range []string{"branches", "description", "hooks", "info", "logs", "refs", "objects/info/packs"} {
		if err := os.RemoveAll(filepath.Join(bare, entry)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(bare, "refs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootDir, err := os.OpenRoot(bare)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootDir.Close() })
	files := map[string]int64{}
	var packOID string
	err = fs.WalkDir(rootDir.FS(), ".", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if strings.HasSuffix(entry.Name(), ".bitmap") || strings.HasSuffix(entry.Name(), ".rev") {
			return rootDir.Remove(path)
		}
		if strings.HasSuffix(entry.Name(), ".pack") {
			packOID = strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "pack-"), ".pack")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files[path] = info.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return base, head, map[string]any{
		"name": historyRepo, "githubRepoID": 42, "indexedAt": time.Now().UTC(), "defaultBranch": "main",
		"commit": head, "snapshotID": "snapshot", "packOID": packOID, "files": files, "refsDigest": strings.Repeat("a", 64),
	}
}

func publishHistory(t *testing.T, root, id string, repos ...map[string]any) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"schemaVersion": 1, "id": id, "repos": repos})
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(root, "next.json")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(root, "CURRENT.json")); err != nil {
		t.Fatal(err)
	}
}

func TestGitHistoryTools(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base, head, record := fixtureHistory(t, root)
	publishHistory(t, root, "first", record)
	history, err := tools.OpenGitHistoryDir(root, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
		host.GitHistory = history
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: tools.OnlyRepoGrants(tools.RepoGrant{Name: historyRepo, RepoID: 42})}, nil
		}
	})

	res, err := h.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 7 {
		t.Fatalf("tools with history enabled: %v", res.Tools)
	}
	refs := h.call(t, tools.ListRefs, map[string]any{"repo": historyRepo, "containsCommit": head}, false)
	contains(t, refs, "refs/heads/main")
	if strings.Contains(refs, "refs/tags/v1") {
		t.Fatalf("tag should not contain %s: %s", head, refs)
	}
	refs = h.call(t, tools.ListRefs, map[string]any{"repo": historyRepo, "tagsOnly": true}, false)
	contains(t, refs, "refs/tags/v1", base)
	refs = h.call(t, tools.ListRefs, map[string]any{"repo": historyRepo, "revisions": []string{"*refs/heads/topic/*"}}, false)
	contains(t, refs, "refs/heads/topic/old")
	h.call(t, tools.ListRefs, map[string]any{"repo": historyRepo, "limit": 3}, true)
	h.call(t, tools.ListRefs, map[string]any{"repo": historyRepo, "containsCommit": "--all"}, true)

	contents := h.call(t, tools.ReadFile, map[string]any{"repo": historyRepo, "path": "README.md", "revision": "v1"}, false)
	contains(t, contents, base, "1: old line")
	h.call(t, tools.ReadFile, map[string]any{"repo": historyRepo, "path": "link", "revision": "main"}, true)
	h.call(t, tools.ReadFile, map[string]any{"repo": historyRepo, "path": "../README.md", "revision": "main"}, true)

	query := map[string]any{
		"repos":        []string{historyRepo, "github.com/org/private"},
		"messageTerms": []string{"update", "source"}, "authors": []string{"EXAMPLE.ORG"},
		"files": []string{"new.go"}, "after": "2025-02-02", "before": "2025-02-04",
		"revisions": []string{"refs/heads/absent", "refs/heads/main", "refs/heads/nonexistent/*"}, "count": 5,
	}
	results := h.call(t, tools.CommitSearch, query, false)
	contains(t, results, head, "update source")
	if strings.Contains(results, "private") || strings.Contains(results, base) {
		t.Fatalf("unexpected commit results: %s", results)
	}
	query["messageTerms"] = []string{"update", "initial"}
	contains(t, h.call(t, tools.CommitSearch, query, false), "0 commits")

	compare := map[string]any{"repo": historyRepo, "base": "v1", "head": "main", "first": 1}
	page := h.call(t, tools.CompareRevisions, compare, false)
	contains(t, page, "README.md", "-old line", "+new line")
	_, cursor, ok := strings.Cut(page, "after=")
	if !ok || cursor == "" {
		t.Fatalf("missing cursor in %s", page)
	}
	compare["after"] = cursor
	page = h.call(t, tools.CompareRevisions, compare, false)
	contains(t, page, `"link"`)
	if strings.Contains(page, `M "README.md"`) {
		t.Fatalf("duplicate file in second page: %s", page)
	}
	delete(compare, "after")
	compare["first"] = 50
	page = h.call(t, tools.CompareRevisions, compare, false)
	if strings.Count(page, "+directory child line") != 1 {
		t.Fatalf("file-to-directory diff duplicated or lost the child diff: %s", page)
	}
	compare["after"] = cursor
	compare["head"] = base
	h.call(t, tools.CompareRevisions, compare, true)

	denied := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
		host.GitHistory = history
		host.Policy = func(context.Context, tools.Caller, tools.Tool) (tools.Access, error) {
			return tools.Access{Scope: tools.OnlyRepoGrants(tools.RepoGrant{Name: historyRepo, RepoID: 99})}, nil
		}
	})
	contains(t, denied.call(t, tools.ListRefs, map[string]any{"repo": historyRepo}, true), "unavailable")
	contains(t, denied.call(t, tools.CommitSearch, map[string]any{"repos": []string{historyRepo}}, false), "0 commits")
}

func TestReadFileWhenGitAndZoektAreOnDifferentGenerations(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, _, record := fixtureHistory(t, root)
	publishHistory(t, root, "first", record)
	const requested = "0123456789abcdef0123456789abcdef01234567"

	for _, tt := range []struct {
		name        string
		published   bool
		fileVersion string
		want        string
		wantError   bool
	}{
		{
			name: "indexed commit ahead of history", published: true, fileVersion: requested,
			want: "indexed content",
		},
		{
			name: "index reloaded before file read", fileVersion: strings.Repeat("b", 40),
			want: "indexed HEAD changed during the read", wantError: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := root
			if !tt.published {
				dir = t.TempDir()
			}
			history, err := tools.OpenGitHistoryDir(dir, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = history.Close() })
			server := &fakezoekt.Server{
				OnList: func(query.Q) (*zoekt.RepoList, error) {
					repo := zoekt.Repository{
						Name: historyRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: requested}},
					}
					return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: repo}}}, nil
				},
				OnSearch: func(query.Q, *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
					file := zoekt.FileMatch{
						Repository: historyRepo, FileName: "README.md", Version: tt.fileVersion, Content: []byte("indexed content"),
					}
					return &zoekt.SearchResult{Files: []zoekt.FileMatch{file}}, nil
				},
			}
			h := newHarness(t, server, func(host *tools.Host) { host.GitHistory = history })
			args := map[string]any{"repo": historyRepo, "path": "README.md", "revision": requested}
			contains(t, h.call(t, tools.ReadFile, args, tt.wantError), tt.want)
		})
	}
}

func TestGitHistoryReloadAndLayout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, _, record := fixtureHistory(t, root)
	history, err := tools.OpenGitHistoryDir(root, 5*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		history.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = history.Close()
	})
	h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) { host.GitHistory = history })
	args := map[string]any{"repo": historyRepo}
	contains(t, h.call(t, tools.ListRefs, args, true), "temporarily unavailable")
	publishHistory(t, root, "first", record)
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, err := h.session.CallTool(t.Context(), &mcp.CallToolParams{Name: string(tools.ListRefs), Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("published Git catalog was not loaded")
		}
		time.Sleep(10 * time.Millisecond)
	}

	bare := filepath.Join(root, "repos", "42", "snapshot.git")
	config := filepath.Join(bare, "config")
	backup := filepath.Join(t.TempDir(), "config")
	if err := os.Rename(config, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(backup, config); err != nil {
		t.Fatal(err)
	}
	contains(t, h.call(t, tools.ListRefs, args, true), "temporarily unavailable")
}

func contains(t *testing.T, got string, values ...string) {
	t.Helper()
	for _, value := range values {
		if !strings.Contains(got, value) {
			t.Fatalf("missing %q in:\n%s", value, got)
		}
	}
}
