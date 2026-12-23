package tools_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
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
	h := newHarness(t, &fakezoekt.Server{}, nil)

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
			err := dir.WriteFile(path, got, 0o644)
			if err != nil {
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
			t.Errorf(
				"%s differs from %s; run UPDATE_SNAPSHOTS=true go test ./tools/... and review the diff.\ngot:\n%s",
				tool.Name,
				path,
				got,
			)
		}
	}

	want := make([]string, 0, len(tools.Tools()))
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
