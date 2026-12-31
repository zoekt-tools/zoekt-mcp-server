package tools_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// TestSchemas fails on any difference from schemas/<name>.json, because
// agents read these bytes. Run UPDATE_SNAPSHOTS=true go test ./tools/... and review the diff.
func TestSchemas(t *testing.T) {
	t.Parallel()
	update := os.Getenv("UPDATE_SNAPSHOTS") == "true"
	dir, err := os.OpenRoot(filepath.Join("..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	scipStore, err := tools.OpenSCIPDir(t.Context(), t.TempDir(), tools.SCIPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scipStore.Close() })
	history, err := tools.OpenGitHistoryDir(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	h := newHarness(t, &fakezoekt.Server{}, func(host *tools.Host) {
		host.SCIP = scipStore
		host.GitHistory = history
	})
	res, err := h.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	var listed []string
	for _, tool := range res.Tools {
		listed = append(listed, tool.Name)
		got, err := json.MarshalIndent(tool, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		path := tool.Name + ".json"
		if update {
			if err := dir.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := dir.ReadFile(path)
		if err != nil {
			t.Errorf("%s has no snapshot; run UPDATE_SNAPSHOTS=true go test ./tools/...: %v", tool.Name, err)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s; run UPDATE_SNAPSHOTS=true go test ./tools/... and review the diff.\ngot:\n%s", tool.Name, path, got)
		}
	}

	var want []string
	for _, name := range tools.Tools() {
		want = append(want, string(name))
	}
	if !slices.Equal(slices.Sorted(slices.Values(listed)), slices.Sorted(slices.Values(want))) {
		t.Errorf("listed tools %v, want Tools() %v", listed, want)
	}

	files, err := fs.Glob(dir.FS(), "*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if name := strings.TrimSuffix(filepath.Base(f), ".json"); !slices.Contains(listed, name) {
			t.Errorf("schemas/%s is a snapshot of no tool; delete it", f)
		}
	}
}

func TestReferenceToolTable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "docs", "reference.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), "\n## Tools\n")
	if !ok {
		t.Fatal("reference is missing the Tools section")
	}
	table, _, _ := strings.Cut(section, "\n### ")
	rowPattern := regexp.MustCompile("(?m)^\\|\\s*`([a-z][a-z0-9_]*)`\\s*\\|([^|]+)\\|")
	argPattern := regexp.MustCompile("`([a-zA-Z][a-zA-Z0-9_]*)`")
	documented := make(map[string][]string)
	for _, row := range rowPattern.FindAllStringSubmatch(table, -1) {
		name := row[1]
		if _, exists := documented[name]; exists {
			t.Errorf("duplicate Tools row for %s", name)
		}
		var args []string
		for _, match := range argPattern.FindAllStringSubmatch(row[2], -1) {
			args = append(args, match[1])
		}
		slices.Sort(args)
		documented[name] = args
	}
	dir, err := os.OpenRoot(filepath.Join("..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	for _, tool := range tools.Tools() {
		name := string(tool)
		args, ok := documented[name]
		if !ok {
			t.Errorf("reference Tools table is missing %s", name)
			continue
		}
		delete(documented, name)
		var snapshot struct {
			InputSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"inputSchema"`
		}
		data, err := dir.ReadFile(name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &snapshot); err != nil {
			t.Fatalf("decode %s schema: %v", name, err)
		}
		want := slices.Sorted(maps.Keys(snapshot.InputSchema.Properties))
		if !slices.Equal(args, want) {
			t.Errorf("%s reference arguments = %v, schema declares %v", name, args, want)
		}
	}
	if len(documented) > 0 {
		t.Errorf("reference Tools table lists unknown tools: %v", slices.Sorted(maps.Keys(documented)))
	}
}
