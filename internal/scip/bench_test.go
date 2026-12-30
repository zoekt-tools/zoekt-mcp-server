package scip_test

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/proto"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

func buildSyntheticDataset(b *testing.B, numRepos, docsPerRepo int) ([]scip.RepoInput, string, string) {
	b.Helper()
	dir := b.TempDir()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	sharedSym := "scip-go gomod github.com/bench/repo-00 v1.0.0 pkg/SharedFunc()."
	inputs := make([]scip.RepoInput, 0, numRepos)
	now := time.Now().UTC()

	for r := range numRepos {
		repoName := fmt.Sprintf("github.com/bench/repo-%02d", r)
		idx := &scippb.Index{
			Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-go", Version: "0.1.25"}},
		}
		for d := range docsPerRepo {
			docSym := fmt.Sprintf("scip-go gomod %s v1.0.0 pkg/Func_%02d_%02d().", repoName, r, d)
			doc := &scippb.Document{
				RelativePath: fmt.Sprintf("pkg/file_%02d.go", d),
				Language:     "Go",
				Symbols: []*scippb.SymbolInformation{{
					Symbol:                 docSym,
					DisplayName:            fmt.Sprintf("Func_%02d_%02d", r, d),
					Kind:                   scippb.SymbolInformation_Function,
					SignatureDocumentation: &scippb.Signature{Language: "go", Text: fmt.Sprintf("func Func_%02d_%02d(ctx context.Context) error", r, d)},
					Documentation:          []string{"Synthetic benchmark function documentation."},
				}},
				Occurrences: []*scippb.Occurrence{
					{
						TypedRange:          scippb.Range{Start: scippb.Position{Line: 10, Character: 5}, End: scippb.Position{Line: 10, Character: 18}}.AsTypedRange(),
						TypedEnclosingRange: scippb.Range{Start: scippb.Position{Line: 10, Character: 0}, End: scippb.Position{Line: 25, Character: 1}}.AsTypedEnclosingRange(),
						Symbol:              docSym,
						SymbolRoles:         int32(scippb.SymbolRole_Definition),
					},
					{
						TypedRange:  scippb.Range{Start: scippb.Position{Line: 15, Character: 4}, End: scippb.Position{Line: 15, Character: 14}}.AsTypedRange(),
						Symbol:      sharedSym,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
					{
						TypedRange:  scippb.Range{Start: scippb.Position{Line: 16, Character: 4}, End: scippb.Position{Line: 16, Character: 8}}.AsTypedRange(),
						Symbol:      "local 0",
						SymbolRoles: int32(scippb.SymbolRole_Definition),
					},
					{
						TypedRange:  scippb.Range{Start: scippb.Position{Line: 17, Character: 4}, End: scippb.Position{Line: 17, Character: 8}}.AsTypedRange(),
						Symbol:      "local 0",
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
				},
			}
			if r == 0 && d == 0 {
				doc.Symbols = append(doc.Symbols, &scippb.SymbolInformation{
					Symbol:                 sharedSym,
					DisplayName:            "SharedFunc",
					Kind:                   scippb.SymbolInformation_Function,
					SignatureDocumentation: &scippb.Signature{Language: "go", Text: "func SharedFunc() error"},
					Documentation:          []string{"SharedFunc is called from every benchmark document."},
				})
				doc.Occurrences = append(doc.Occurrences, &scippb.Occurrence{
					TypedRange:          scippb.Range{Start: scippb.Position{Line: 5, Character: 5}, End: scippb.Position{Line: 5, Character: 15}}.AsTypedRange(),
					TypedEnclosingRange: scippb.Range{Start: scippb.Position{Line: 5, Character: 0}, End: scippb.Position{Line: 9, Character: 1}}.AsTypedEnclosingRange(),
					Symbol:              sharedSym,
					SymbolRoles:         int32(scippb.SymbolRole_Definition),
				})
			}
			idx.Documents = append(idx.Documents, doc)
		}
		raw, err := proto.Marshal(idx)
		if err != nil {
			b.Fatal(err)
		}
		zst := enc.EncodeAll(raw, nil)
		scipPath := filepath.Join(dir, fmt.Sprintf("repo-%02d.scip.zst", r))
		if err := os.WriteFile(scipPath, zst, 0o600); err != nil {
			b.Fatal(err)
		}
		inputs = append(inputs, scip.RepoInput{
			Name:          repoName,
			CommitSHA:     "0123456789abcdef0123456789abcdef01234567",
			DefaultBranch: "main",
			IndexedAt:     now,
			GitHubRepoID:  int64(1000 + r),
			SCIPPaths:     []string{scipPath},
		})
	}
	return inputs, "github.com/bench/repo-00", sharedSym
}

func BenchmarkSCIP(b *testing.B) {
	const (
		numRepos    = 50
		docsPerRepo = 20
	)
	ctx := b.Context()
	inputs, targetRepo, sharedSym := buildSyntheticDataset(b, numRepos, docsPerRepo)

	sharedDB := filepath.Join(b.TempDir(), "bench.sqlite")
	rep, err := scip.CompactFiles(ctx, sharedDB, inputs)
	if err != nil {
		b.Fatalf("CompactFiles setup: %v", err)
	}
	info, err := os.Stat(sharedDB)
	if err != nil {
		b.Fatalf("stat bench.sqlite: %v", err)
	}
	dbBytes := info.Size()
	b.Logf("dataset: %d repos, %d docs, %d symbols, sqlite size = %d bytes (%.2f MiB)",
		rep.RepoCount, rep.DocCount, rep.SymbolCount, dbBytes, float64(dbBytes)/(1<<20))

	b.Run("CompactFiles", func(b *testing.B) {
		outDir := b.TempDir()
		b.ResetTimer()
		for i := range b.N {
			out := filepath.Join(outDir, fmt.Sprintf("out-%d.sqlite", i))
			r, err := scip.CompactFiles(ctx, out, inputs)
			if err != nil {
				b.Fatalf("CompactFiles: %v", err)
			}
			if r.DocCount != numRepos*docsPerRepo {
				b.Fatalf("DocCount = %d, want %d", r.DocCount, numRepos*docsPerRepo)
			}
		}
		b.ReportMetric(float64(dbBytes), "db_bytes")
	})

	b.Run("OpenFile", func(b *testing.B) {
		opts := scip.Options{Logger: slog.New(slog.DiscardHandler)}
		b.ResetTimer()
		for range b.N {
			st, err := scip.OpenFile(ctx, sharedDB, opts)
			if err != nil {
				b.Fatalf("OpenFile: %v", err)
			}
			if err := st.Close(); err != nil {
				b.Fatalf("Close: %v", err)
			}
		}
	})

	store, err := scip.OpenFile(ctx, sharedDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		b.Fatalf("OpenFile warm: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })
	view := store.View(index.All())

	if _, err := view.Definitions(ctx, targetRepo, "pkg/file_00.go", sharedSym, 10); err != nil {
		b.Fatal(err)
	}
	if _, err := view.References(ctx, targetRepo, "pkg/file_00.go", sharedSym, 200); err != nil {
		b.Fatal(err)
	}

	b.Run("WarmDefinitions", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			res, err := view.Definitions(ctx, targetRepo, "pkg/file_00.go", sharedSym, 10)
			if err != nil {
				b.Fatalf("Definitions: %v", err)
			}
			if len(res.Definitions) != 1 || res.Definitions[0].Doc == nil {
				b.Fatalf("unexpected definitions result: %+v", res)
			}
		}
	})

	b.Run("WarmReferences", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			res, err := view.References(ctx, targetRepo, "pkg/file_00.go", sharedSym, 200)
			if err != nil {
				b.Fatalf("References: %v", err)
			}
			if len(res.References) != 200 || !res.Truncated {
				b.Fatalf("unexpected references result: len=%d truncated=%v", len(res.References), res.Truncated)
			}
		}
	})
}
