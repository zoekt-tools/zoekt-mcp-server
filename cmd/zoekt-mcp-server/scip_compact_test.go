package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/proto"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

func writeTestSCIP(t *testing.T, path string, idx *scippb.Index, compress bool) {
	t.Helper()
	raw, err := proto.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	if compress {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		raw = enc.EncodeAll(raw, nil)
		_ = enc.Close()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSCIPCompactCLIFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name:       "help",
			args:       []string{"scip-compact", "-h"},
			wantCode:   0,
			wantStderr: "Usage: zoekt-mcp-server scip-compact",
		},
		{
			name:       "no flags",
			args:       []string{"scip-compact"},
			wantCode:   2,
			wantStderr: "specify either -staging-dir and -out-dir",
		},
		{
			name:       "mixed modes",
			args:       []string{"scip-compact", "-staging-dir", "/tmp/s", "-out-dir", "/tmp/o", "-out", "/tmp/x.sqlite"},
			wantCode:   2,
			wantStderr: "cannot combine",
		},
		{
			name:       "missing out-dir",
			args:       []string{"scip-compact", "-staging-dir", "/tmp/s"},
			wantCode:   2,
			wantStderr: "both -staging-dir and -out-dir are required",
		},
		{
			name:       "missing repo in file mode",
			args:       []string{"scip-compact", "-out", "/tmp/x.sqlite"},
			wantCode:   2,
			wantStderr: "both -out and at least one -repo are required",
		},
		{
			name:       "bad repo mapping",
			args:       []string{"scip-compact", "-out", "/tmp/x.sqlite", "-repo", "noequals"},
			wantCode:   2,
			wantStderr: "expected <repo>=<path>",
		},
		{
			name:       "hashes unknown repo",
			args:       []string{"scip-compact", "-out", "/tmp/x.sqlite", "-repo", "github.com/org/a=/tmp/a.scip", "-hashes", "github.com/org/b=/tmp/b.json"},
			wantCode:   2,
			wantStderr: "-hashes references unknown repo",
		},
		{
			name:       "extra positional args",
			args:       []string{"scip-compact", "extra"},
			wantCode:   2,
			wantStderr: "unexpected arguments",
		},
		{
			name:       "invalid repo name for source-root",
			args:       []string{"scip-compact", "-out", "/tmp/x.sqlite", "-repo", "../escape=/tmp/a.scip", "-source-root", "/tmp/src"},
			wantCode:   2,
			wantStderr: "invalid repo name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if got := run(tt.args, &stdout, &stderr); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d; stderr:\n%s", got, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestSCIPCompactCLIFileMode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const sym = "scip-go gomod github.com/org/demo v1.0.0 demo/Hello()."
	scipPath := filepath.Join(tmp, "demo.scip.zst")
	writeTestSCIP(t, scipPath, &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "hello.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 sym,
				DisplayName:            "Hello",
				SignatureDocumentation: &scippb.Signature{Text: "func Hello() string"},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{4, 5, 10}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}, true)

	srcRoot := filepath.Join(tmp, "src")
	fileBytes := []byte("package demo\nfunc Hello() string { return \"hi\" }\n")
	if err := os.MkdirAll(filepath.Join(srcRoot, "github.com", "org", "demo"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "github.com", "org", "demo", "hello.go"), fileBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	outSQLite := filepath.Join(tmp, "demo.sqlite")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"scip-compact",
		"-out", outSQLite,
		"-repo", "github.com/org/demo=" + scipPath,
		"-source-root", srcRoot,
		"-commit", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}

	store, err := scip.OpenFile(ctx, outSQLite, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	v := store.View(index.All())
	doc, err := v.Document(ctx, "github.com/org/demo", "hello.go")
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if doc.ContentHash != scip.ContentHash(fileBytes) {
		t.Errorf("ContentHash = %x, want %x", doc.ContentHash, scip.ContentHash(fileBytes))
	}
	if doc.Repo.CommitSHA != "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" {
		t.Errorf("CommitSHA = %q", doc.Repo.CommitSHA)
	}
	defs, err := v.Definitions(ctx, "github.com/org/demo", "hello.go", sym, 5)
	if err != nil || len(defs.Definitions) != 1 || defs.Definitions[0].Doc == nil {
		t.Fatalf("Definitions = (%+v, %v)", defs, err)
	}
}

func TestSCIPCompactCLIDirMode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	stagingDir := filepath.Join(tmp, "staging")
	outDir := filepath.Join(tmp, "out")

	const (
		commit = "1234567890abcdef1234567890abcdef12345678"
		sym    = "scip-go gomod github.com/org/staged v1.0.0 pkg/Run()."
	)
	srcMetaDir := filepath.Join(stagingDir, "src", "org", "staged")
	if err := os.MkdirAll(srcMetaDir, 0o750); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(scip.SourceMetadata{
		Repo:          "github.com/org/staged",
		GitHubRepoID:  555,
		Commit:        commit,
		DefaultBranch: "main",
		Languages:     []string{"Go"},
		FetchedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMetaDir, "source.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}

	writeTestSCIP(t, filepath.Join(stagingDir, "raw", "org", "staged", commit+"-1.scip.zst"), &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "run.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{2, 5, 8}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{9, 2, 5}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}, true)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"scip-compact",
		"-staging-dir", stagingDir,
		"-out-dir", outDir,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}

	store, err := scip.OpenDir(ctx, outDir, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenDir: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	v := store.View(index.All())
	defs, err := v.Definitions(ctx, "github.com/org/staged", "run.go", sym, 5)
	if err != nil || len(defs.Definitions) != 1 {
		t.Fatalf("Definitions = (%+v, %v)", defs, err)
	}
	refs, err := v.References(ctx, "github.com/org/staged", "run.go", sym, 5)
	if err != nil || len(refs.References) != 1 {
		t.Fatalf("References = (%+v, %v)", refs, err)
	}
}
