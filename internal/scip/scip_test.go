package scip_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

func writeSCIPFile(t *testing.T, dir, name string, idx *scippb.Index, compress bool) string {
	t.Helper()
	raw, err := proto.Marshal(idx)
	if err != nil {
		t.Fatalf("marshal scip index: %v", err)
	}
	if compress {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatalf("new zstd writer: %v", err)
		}
		raw = enc.EncodeAll(raw, nil)
		_ = enc.Close()
	}
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write scip file: %v", err)
	}
	return p
}

func writeHashesFile(t *testing.T, dir, name string, files map[string]string, compress bool) string {
	t.Helper()
	raw, err := json.Marshal(scip.HashesFile{Files: files})
	if err != nil {
		t.Fatalf("marshal hashes: %v", err)
	}
	if compress {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatalf("new zstd writer: %v", err)
		}
		raw = enc.EncodeAll(raw, nil)
		_ = enc.Close()
	}
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write hashes file: %v", err)
	}
	return p
}

func TestContentHashAndHex(t *testing.T) {
	t.Parallel()
	lf := []byte("package main\n\nfunc main() {}\n")
	crlf := []byte("package main\r\n\r\nfunc main() {}\r\n")

	hLF := scip.ContentHash(lf)
	hCRLF := scip.ContentHash(crlf)
	if hLF != hCRLF {
		t.Fatalf("CRLF hash %x != LF hash %x", hCRLF, hLF)
	}

	hexStr := scip.FormatContentHashHex(hLF)
	if len(hexStr) != 16 {
		t.Fatalf("hex length = %d, want 16 (%q)", len(hexStr), hexStr)
	}
	parsed, err := scip.ParseContentHashHex(hexStr)
	if err != nil {
		t.Fatalf("ParseContentHashHex(%q): %v", hexStr, err)
	}
	if parsed != hLF {
		t.Fatalf("parsed %x != original %x", parsed, hLF)
	}

	for _, bad := range []string{"", "1234", "zzzzzzzzzzzzzzzz", "0123456789abcdef0"} {
		if _, err := scip.ParseContentHashHex(bad); err == nil {
			t.Errorf("ParseContentHashHex(%q) succeeded, want error", bad)
		}
	}
}

func TestCanonicalizeSymbolAndHelpers(t *testing.T) {
	t.Parallel()

	canon, norm, ver, isLocal := scip.CanonicalizeSymbol("scip-go gomod github.com/org/lib v2.1.0 pkg/NewClient().", "github.com/org/lib")
	if isLocal {
		t.Fatalf("global symbol marked local")
	}
	if canon != "scip-go gomod github.com/org/lib v2.1.0 pkg/NewClient()." {
		t.Errorf("canonical = %q", canon)
	}
	if norm != "scip-go gomod github.com/org/lib * pkg/NewClient()." {
		t.Errorf("normKey = %q", norm)
	}
	if ver != "v2.1.0" {
		t.Errorf("version = %q, want v2.1.0", ver)
	}

	cA, nA, _, _ := scip.CanonicalizeSymbol("scip-typescript npm . . src/`fmt.ts`/format().", "github.com/org/web-a")
	cB, nB, _, _ := scip.CanonicalizeSymbol("scip-typescript npm . . src/`fmt.ts`/format().", "github.com/org/web-b")
	if cA == cB || nA == nB {
		t.Fatalf("anonymous packages collided: cA=%q cB=%q nA=%q nB=%q", cA, cB, nA, nB)
	}
	if !strings.Contains(cA, "repo:github.com/org/web-a") || !strings.Contains(nA, "repo:github.com/org/web-a *") {
		t.Errorf("unexpected anonymous canonicalization: canon=%q norm=%q", cA, nA)
	}

	lc, ln, lv, isLoc := scip.CanonicalizeSymbol("local 42", "github.com/org/lib")
	if !isLoc || lc != "local 42" || ln != "" || lv != "" {
		t.Errorf("local symbol = (%q, %q, %q, %v)", lc, ln, lv, isLoc)
	}

	jp := strings.Repeat("あ", 2000)
	trunc := scip.TruncateUTF8(jp, 4096)
	if len(trunc) > 4096 || !utf8.ValidString(trunc) {
		t.Fatalf("TruncateUTF8 invalid: len=%d valid=%v", len(trunc), utf8.ValidString(trunc))
	}
	if len(trunc) != 4095 {
		t.Errorf("TruncateUTF8 len = %d, want 4095", len(trunc))
	}

	for _, bad := range []string{"", "/etc/passwd", "../secret.go", "a/../b.go", "a/./b.go", "a\\b.go", "a\x00b.go", string([]byte{0xff, 0xfe})} {
		if _, err := scip.ValidateRelativePath(bad); err == nil {
			t.Errorf("ValidateRelativePath(%q) succeeded, want error", bad)
		}
	}
	if got, err := scip.ValidateRelativePath("internal/pkg/file.go"); err != nil || got != "internal/pkg/file.go" {
		t.Errorf("ValidateRelativePath valid failed: (%q, %v)", got, err)
	}
}

func TestDefinitionsReferencesScopeAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const (
		symLibV2     = "scip-go gomod github.com/org/lib v2.0.0 pkg/NewClient()."
		symLibV1     = "scip-go gomod github.com/org/lib v1.0.0 pkg/NewClient()."
		symExtFmt    = "scip-go gomod stdlib go1.27 fmt/Println()."
		symPrivate   = "scip-go gomod github.com/org/private v1.0.0 vault/Open()."
		symAnonTS    = "scip-typescript npm . . src/`util.ts`/format()."
		symLocalZero = "local 0"
	)

	longDoc := strings.Repeat("漢", 2000)

	libIdx := &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-go", Version: "0.1.25"}},
		Documents: []*scippb.Document{
			{
				RelativePath: "pkg/client.go",
				Language:     "Go",
				Symbols: []*scippb.SymbolInformation{
					{
						Symbol:                 symLibV2,
						DisplayName:            "NewClient",
						Kind:                   scippb.SymbolInformation_Function,
						SignatureDocumentation: &scippb.Signature{Language: "go", Text: "func NewClient(addr string) *Client"},
						Documentation:          []string{longDoc},
					},
					{
						Symbol:                 symLocalZero,
						DisplayName:            "localVar",
						Kind:                   scippb.SymbolInformation_Variable,
						SignatureDocumentation: &scippb.Signature{Language: "go", Text: "var localVar int"},
					},
				},
				Occurrences: []*scippb.Occurrence{
					{
						Range:       []int32{2, 5, 14},
						Symbol:      symLibV2,
						SymbolRoles: int32(scippb.SymbolRole_Definition | scippb.SymbolRole_ForwardDefinition),
					},
					{
						Range:          []int32{10, 5, 10, 14},
						EnclosingRange: []int32{10, 0, 22, 1},
						Symbol:         symLibV2,
						SymbolRoles:    int32(scippb.SymbolRole_Definition),
					},
					{
						Range:       []int32{30, 8, 17},
						Symbol:      symLibV2,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
					{
						Range:       []int32{12, 2, 10},
						Symbol:      symLocalZero,
						SymbolRoles: int32(scippb.SymbolRole_Definition),
					},
					{
						Range:       []int32{15, 9, 17},
						Symbol:      symLocalZero,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
				},
			},
		},
	}

	appIdx := &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-go", Version: "0.1.25"}},
		Documents: []*scippb.Document{
			{
				RelativePath: "cmd/main.go",
				Language:     "Go",
				Occurrences: []*scippb.Occurrence{
					{
						Range:       []int32{8, 10, 19},
						Symbol:      symLibV1,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
					{
						Range:       []int32{9, 5, 12},
						Symbol:      symExtFmt,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
					{
						Range:       []int32{11, 2, 5},
						Symbol:      symLocalZero,
						SymbolRoles: int32(scippb.SymbolRole_Definition),
					},
					{
						Range:       []int32{12, 2, 5},
						Symbol:      symLocalZero,
						SymbolRoles: int32(scippb.SymbolRole_ReadAccess),
					},
				},
			},
		},
		ExternalSymbols: []*scippb.SymbolInformation{
			{
				Symbol:                 symExtFmt,
				DisplayName:            "Println",
				Kind:                   scippb.SymbolInformation_Function,
				SignatureDocumentation: &scippb.Signature{Language: "go", Text: "func Println(a ...any) (n int, err error)"},
				Documentation:          []string{"Println formats using the default formats."},
			},
		},
	}

	webAIdx := &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-typescript", Version: "0.3.14"}},
		Documents: []*scippb.Document{{
			RelativePath: "src/util.ts",
			Language:     "TypeScript",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{1, 16, 22}, Symbol: symAnonTS, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{5, 2, 8}, Symbol: symAnonTS, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}
	webBIdx := &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-typescript", Version: "0.3.14"}},
		Documents: []*scippb.Document{{
			RelativePath: "src/util.ts",
			Language:     "TypeScript",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{20, 16, 22}, Symbol: symAnonTS, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}

	secretIdx := &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-go", Version: "0.1.25"}},
		Documents: []*scippb.Document{{
			RelativePath: "vault/open.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symPrivate,
				DisplayName:            "Open",
				SignatureDocumentation: &scippb.Signature{Text: "func Open(vaultKey string)"},
				Documentation:          []string{"PRIVATE REPO DOC"},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{3, 5, 9}, Symbol: symPrivate, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{14, 2, 11}, Symbol: symLibV2, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
				{Range: []int32{15, 2, 11}, Symbol: symLibV2, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	appSrcDir := filepath.Join(tmp, "src-app")
	if err := os.MkdirAll(filepath.Join(appSrcDir, "cmd"), 0o750); err != nil {
		t.Fatal(err)
	}
	appFileBytes := []byte("package main\r\nfunc main() {}\r\n")
	if err := os.WriteFile(filepath.Join(appSrcDir, "cmd", "main.go"), appFileBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	libContentHash := scip.ContentHash([]byte("package pkg\nfunc NewClient() {}\n"))
	libHashesPath := writeHashesFile(t, tmp, "lib.hashes.json.zst", map[string]string{
		"pkg/client.go": scip.FormatContentHashHex(libContentHash),
	}, true)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	outDB := filepath.Join(tmp, "scip.sqlite")
	report, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{
		{
			Name:          "github.com/org/lib",
			CommitSHA:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			DefaultBranch: "main",
			IndexedAt:     baseTime,
			GitHubRepoID:  101,
			SCIPPaths:     []string{writeSCIPFile(t, tmp, "lib.scip.zst", libIdx, true)},
			HashesPaths:   []string{libHashesPath},
		},
		{
			Name:          "github.com/org/app",
			CommitSHA:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			DefaultBranch: "main",
			IndexedAt:     baseTime,
			GitHubRepoID:  102,
			SCIPPaths:     []string{writeSCIPFile(t, tmp, "app.scip", appIdx, false)},
			SourceDir:     appSrcDir,
		},
		{
			Name:          "github.com/org/web-a",
			CommitSHA:     "cccccccccccccccccccccccccccccccccccccccc",
			DefaultBranch: "main",
			IndexedAt:     baseTime,
			GitHubRepoID:  103,
			SCIPPaths:     []string{writeSCIPFile(t, tmp, "web-a.scip.zst", webAIdx, true)},
		},
		{
			Name:          "github.com/org/web-b",
			CommitSHA:     "dddddddddddddddddddddddddddddddddddddddd",
			DefaultBranch: "main",
			IndexedAt:     baseTime,
			GitHubRepoID:  104,
			SCIPPaths:     []string{writeSCIPFile(t, tmp, "web-b.scip.zst", webBIdx, true)},
		},
		{
			Name:          "github.com/org/secret",
			CommitSHA:     "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			DefaultBranch: "main",
			IndexedAt:     baseTime,
			GitHubRepoID:  999,
			SCIPPaths:     []string{writeSCIPFile(t, tmp, "secret.scip.zst", secretIdx, true)},
		},
	})
	if err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}
	if report.RepoCount != 5 || report.DocCount != 5 || len(report.Skipped) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	pubScope := index.OnlyGrants(
		index.RepoGrant{Name: "github.com/org/lib", CreatedAt: baseTime.Add(-time.Hour), RepoID: 101},
		index.RepoGrant{Name: "github.com/org/app", CreatedAt: baseTime.Add(-time.Hour), RepoID: 102},
		index.RepoGrant{Name: "github.com/org/web-a", CreatedAt: baseTime.Add(-time.Hour), RepoID: 103},
		index.RepoGrant{Name: "github.com/org/web-b", CreatedAt: baseTime.Add(-time.Hour), RepoID: 104},
	)
	view := store.View(pubScope)

	repos, err := view.Repos(ctx)
	if err != nil {
		t.Fatalf("Repos: %v", err)
	}
	if len(repos) != 4 {
		t.Fatalf("len(Repos) = %d, want 4", len(repos))
	}
	if _, ok := repos["github.com/org/secret"]; ok {
		t.Fatalf("secret repo leaked in Repos()")
	}

	libDoc, err := view.Document(ctx, "github.com/org/lib", "pkg/client.go")
	if err != nil {
		t.Fatalf("Document(lib): %v", err)
	}
	if libDoc.ContentHash != libContentHash {
		t.Errorf("lib ContentHash = %x, want %x", libDoc.ContentHash, libContentHash)
	}
	appDoc, err := view.Document(ctx, "github.com/org/app", "cmd/main.go")
	if err != nil {
		t.Fatalf("Document(app): %v", err)
	}
	if appDoc.ContentHash != scip.ContentHash(appFileBytes) {
		t.Errorf("app ContentHash = %x, want %x", appDoc.ContentHash, scip.ContentHash(appFileBytes))
	}

	if _, err := view.Document(ctx, "github.com/org/secret", "vault/open.go"); !errors.Is(err, scip.ErrOutOfScope) {
		t.Errorf("Document(secret) err = %v, want ErrOutOfScope", err)
	}
	if _, err := view.Document(ctx, "github.com/org/does-not-exist", "a.go"); !errors.Is(err, scip.ErrNotFound) {
		t.Errorf("Document(missing) err = %v, want ErrNotFound", err)
	}

	exactDef, err := view.Definitions(ctx, "github.com/org/lib", "pkg/client.go", symLibV2, 10)
	if err != nil {
		t.Fatalf("Definitions(exact): %v", err)
	}
	if exactDef.VersionFallback {
		t.Errorf("exact match set VersionFallback=true")
	}
	if len(exactDef.Definitions) != 2 {
		t.Fatalf("len(Definitions) = %d, want 2", len(exactDef.Definitions))
	}
	if exactDef.Definitions[0].Range.StartLine != 10 {
		t.Errorf("first def StartLine = %d, want 10 (non-ForwardDefinition first)", exactDef.Definitions[0].Range.StartLine)
	}
	if exactDef.Definitions[0].EnclosingStart != 10 || exactDef.Definitions[0].EnclosingEnd != 22 {
		t.Errorf("enclosing = [%d, %d], want [10, 22]", exactDef.Definitions[0].EnclosingStart, exactDef.Definitions[0].EnclosingEnd)
	}
	if exactDef.Definitions[0].Doc == nil {
		t.Fatalf("missing SymbolDoc on definition")
	}
	gotDoc := exactDef.Definitions[0].Doc.Documentation
	if len(gotDoc) > 4096 || len(gotDoc) == 0 || !utf8.ValidString(gotDoc) {
		t.Errorf("documentation truncation invalid: len=%d valid=%v", len(gotDoc), utf8.ValidString(gotDoc))
	}

	fbDef, err := view.Definitions(ctx, "github.com/org/app", "cmd/main.go", symLibV1, 10)
	if err != nil {
		t.Fatalf("Definitions(fallback): %v", err)
	}
	if !fbDef.VersionFallback || len(fbDef.Definitions) != 2 {
		t.Fatalf("fallback = %v, len = %d, want true, 2", fbDef.VersionFallback, len(fbDef.Definitions))
	}
	if fbDef.Definitions[0].Repo.Name != "github.com/org/lib" || fbDef.Definitions[0].Version != "v2.0.0" {
		t.Errorf("fallback hit = %+v", fbDef.Definitions[0])
	}

	extDef, err := view.Definitions(ctx, "github.com/org/app", "cmd/main.go", symExtFmt, 10)
	if err != nil {
		t.Fatalf("Definitions(external): %v", err)
	}
	if len(extDef.Definitions) != 0 {
		t.Fatalf("external symbol unexpectedly found %d definitions", len(extDef.Definitions))
	}
	if extDef.ExternalDoc == nil || extDef.ExternalDoc.Signature != "func Println(a ...any) (n int, err error)" {
		t.Fatalf("ExternalDoc = %+v", extDef.ExternalDoc)
	}

	secDef, err := view.Definitions(ctx, "github.com/org/app", "cmd/main.go", symPrivate, 10)
	if err != nil {
		t.Fatalf("Definitions(secret from app): %v", err)
	}
	if len(secDef.Definitions) != 0 || secDef.ExternalDoc != nil {
		t.Fatalf("secret repo leaked: defs=%+v extDoc=%+v", secDef.Definitions, secDef.ExternalDoc)
	}

	defA, err := view.Definitions(ctx, "github.com/org/web-a", "src/util.ts", symAnonTS, 10)
	if err != nil || len(defA.Definitions) != 1 || defA.Definitions[0].Repo.Name != "github.com/org/web-a" || defA.Definitions[0].Range.StartLine != 1 {
		t.Fatalf("web-a anon definition = (%+v, %v)", defA, err)
	}
	defB, err := view.Definitions(ctx, "github.com/org/web-b", "src/util.ts", symAnonTS, 10)
	if err != nil || len(defB.Definitions) != 1 || defB.Definitions[0].Repo.Name != "github.com/org/web-b" || defB.Definitions[0].Range.StartLine != 20 {
		t.Fatalf("web-b anon definition = (%+v, %v)", defB, err)
	}

	locLibDef, err := view.Definitions(ctx, "github.com/org/lib", "pkg/client.go", symLocalZero, 10)
	if err != nil || len(locLibDef.Definitions) != 1 || locLibDef.Definitions[0].Range.StartLine != 12 {
		t.Fatalf("local def in lib = (%+v, %v)", locLibDef, err)
	}
	locAppDef, err := view.Definitions(ctx, "github.com/org/app", "cmd/main.go", symLocalZero, 10)
	if err != nil || len(locAppDef.Definitions) != 1 || locAppDef.Definitions[0].Range.StartLine != 11 {
		t.Fatalf("local def in app = (%+v, %v)", locAppDef, err)
	}
	locLibRefs, err := view.References(ctx, "github.com/org/lib", "pkg/client.go", symLocalZero, 10)
	if err != nil || len(locLibRefs.References) != 1 || locLibRefs.References[0].Range.StartLine != 15 {
		t.Fatalf("local refs in lib = (%+v, %v)", locLibRefs, err)
	}

	refs, err := view.References(ctx, "github.com/org/lib", "pkg/client.go", symLibV2, 10)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if refs.Truncated || len(refs.References) != 2 {
		t.Fatalf("refs = %+v, want 2 non-truncated refs", refs)
	}
	if !refs.References[0].ExactVersion || refs.References[0].Repo.Name != "github.com/org/lib" {
		t.Errorf("first ref = %+v, want exact version in lib", refs.References[0])
	}
	if refs.References[1].ExactVersion || refs.References[1].Repo.Name != "github.com/org/app" || refs.References[1].Version != "v1.0.0" {
		t.Errorf("second ref = %+v, want v1.0.0 ref in app", refs.References[1])
	}

	refsAtExactLimit, err := view.References(ctx, "github.com/org/lib", "pkg/client.go", symLibV2, 2)
	if err != nil {
		t.Fatalf("References(limit=2): %v", err)
	}
	if len(refsAtExactLimit.References) != 2 || refsAtExactLimit.Truncated {
		t.Errorf("limit=2 with out-of-scope hits: len=%d truncated=%v, want 2, false",
			len(refsAtExactLimit.References), refsAtExactLimit.Truncated)
	}
	refsTrunc, err := view.References(ctx, "github.com/org/lib", "pkg/client.go", symLibV2, 1)
	if err != nil {
		t.Fatalf("References(limit=1): %v", err)
	}
	if len(refsTrunc.References) != 1 || !refsTrunc.Truncated {
		t.Errorf("limit=1: len=%d truncated=%v, want 1, true", len(refsTrunc.References), refsTrunc.Truncated)
	}

	staleView := store.View(index.OnlyGrants(
		index.RepoGrant{Name: "github.com/org/lib", CreatedAt: baseTime.Add(time.Minute), RepoID: 101},
	))
	if _, err := staleView.Document(ctx, "github.com/org/lib", "pkg/client.go"); !errors.Is(err, scip.ErrOutOfScope) {
		t.Errorf("stale IndexedAt < CreatedAt: err = %v, want ErrOutOfScope", err)
	}
	mismatchView := store.View(index.OnlyGrants(
		index.RepoGrant{Name: "github.com/org/lib", CreatedAt: baseTime.Add(-time.Hour), RepoID: 777777},
	))
	if _, err := mismatchView.Document(ctx, "github.com/org/lib", "pkg/client.go"); !errors.Is(err, scip.ErrOutOfScope) {
		t.Errorf("mismatched GitHubRepoID: err = %v, want ErrOutOfScope", err)
	}
}

func TestCompactorSecurityAndFaultIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	healthyIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "ok.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{{
				Range:       []int32{0, 5, 8},
				Symbol:      "scip-go gomod github.com/org/ok v1.0.0 ok/Run().",
				SymbolRoles: int32(scippb.SymbolRole_Definition),
			}},
		}},
	}
	healthyPath := writeSCIPFile(t, tmp, "ok.scip.zst", healthyIdx, true)

	traversalIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "../escape.go",
			Language:     "Go",
		}},
	}
	traversalPath := writeSCIPFile(t, tmp, "traversal.scip.zst", traversalIdx, true)

	corruptPath := filepath.Join(tmp, "corrupt.scip.zst")
	if err := os.WriteFile(corruptPath, []byte{0x28, 0xb5, 0x2f, 0xfd, 0xde, 0xad, 0xbe, 0xef}, 0o600); err != nil {
		t.Fatal(err)
	}

	bombPath := filepath.Join(tmp, "bomb.scip.zst")
	{
		var compressed bytes.Buffer
		enc, err := zstd.NewWriter(&compressed, zstd.WithEncoderLevel(zstd.SpeedFastest))
		if err != nil {
			t.Fatal(err)
		}
		oneMiBIdx, err := proto.Marshal(&scippb.Index{
			ExternalSymbols: []*scippb.SymbolInformation{{
				Symbol:        "scip-go gomod github.com/org/bomb v1.0.0 pkg/Big().",
				Documentation: []string{strings.Repeat("a", 1<<20)},
			}},
		})
		if err != nil {
			_ = enc.Close()
			t.Fatal(err)
		}
		for range 514 {
			if _, err := enc.Write(oneMiBIdx); err != nil {
				_ = enc.Close()
				t.Fatal(err)
			}
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bombPath, compressed.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	varintBombPath := filepath.Join(tmp, "varint-bomb.scip")
	{
		var buf []byte
		buf = protowire.AppendTag(buf, 2, protowire.BytesType)
		buf = protowire.AppendVarint(buf, 10<<30)
		if err := os.WriteFile(varintBombPath, buf, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	outDB := filepath.Join(tmp, "out.sqlite")
	report, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{
		{Name: "github.com/org/ok", SCIPPaths: []string{healthyPath}},
		{Name: "github.com/org/traversal", SCIPPaths: []string{traversalPath}},
		{Name: "github.com/org/corrupt", SCIPPaths: []string{corruptPath}},
		{Name: "github.com/org/bomb", SCIPPaths: []string{bombPath}},
		{Name: "github.com/org/varint-bomb", SCIPPaths: []string{varintBombPath}},
	})
	if err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}
	if report.RepoCount != 1 {
		t.Fatalf("RepoCount = %d, want 1 (skipped=%+v)", report.RepoCount, report.Skipped)
	}
	if len(report.Skipped) != 4 {
		t.Fatalf("len(Skipped) = %d, want 4 (%+v)", len(report.Skipped), report.Skipped)
	}
	skippedByName := make(map[string]string, len(report.Skipped))
	for _, s := range report.Skipped {
		skippedByName[s.Name] = s.Reason
	}
	if !strings.Contains(skippedByName["github.com/org/bomb"], scip.ErrDecompressionLimit.Error()) {
		t.Errorf("bomb skip reason = %q, want ErrDecompressionLimit", skippedByName["github.com/org/bomb"])
	}
	if !strings.Contains(skippedByName["github.com/org/varint-bomb"], scip.ErrDecompressionLimit.Error()) {
		t.Errorf("varint-bomb skip reason = %q, want ErrDecompressionLimit", skippedByName["github.com/org/varint-bomb"])
	}
	if !strings.Contains(skippedByName["github.com/org/traversal"], "invalid path segment") {
		t.Errorf("traversal skip reason = %q", skippedByName["github.com/org/traversal"])
	}
	if skippedByName["github.com/org/corrupt"] == "" {
		t.Errorf("corrupt repo was not skipped")
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	repos, err := store.View(index.All()).Repos(ctx)
	if err != nil || len(repos) != 1 || repos["github.com/org/ok"].Name != "github.com/org/ok" {
		t.Fatalf("healthy repo missing after isolating bad repos: repos=%+v err=%v", repos, err)
	}
}

func TestStagingDirHotReloadAndGC(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	stagingDir := filepath.Join(tmp, "staging")
	outDir := filepath.Join(tmp, "out")

	store, err := scip.OpenDir(ctx, outDir, scip.Options{
		PollInterval: 10 * time.Millisecond,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("OpenDir before CURRENT.json: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	allView := store.View(index.All())
	if _, err := allView.Repos(ctx); !errors.Is(err, scip.ErrUnavailable) {
		t.Fatalf("Repos before snapshot: err = %v, want ErrUnavailable", err)
	}

	writeStagedRepo := func(commit string, defLine int32) {
		t.Helper()
		srcMetaDir := filepath.Join(stagingDir, "src", "org", "svc")
		rawRepoDir := filepath.Join(stagingDir, "raw", "org", "svc")
		if err := os.MkdirAll(srcMetaDir, 0o750); err != nil {
			t.Fatal(err)
		}
		metaBytes, err := json.Marshal(scip.SourceMetadata{
			Repo:          "github.com/org/svc",
			GitHubRepoID:  42,
			Commit:        commit,
			DefaultBranch: "main",
			Languages:     []string{"Go"},
			FetchedAt:     time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcMetaDir, "source.json"), metaBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		idx := &scippb.Index{
			Documents: []*scippb.Document{{
				RelativePath: "svc.go",
				Language:     "Go",
				Occurrences: []*scippb.Occurrence{
					{Range: []int32{defLine, 5, 10}, Symbol: "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", SymbolRoles: int32(scippb.SymbolRole_Definition)},
					{Range: []int32{defLine + 5, 2, 7}, Symbol: "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
				},
			}},
		}
		writeSCIPFile(t, rawRepoDir, commit+"-abc.scip.zst", idx, true)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	var runWG sync.WaitGroup
	runWG.Go(func() {
		store.Run(runCtx)
	})
	t.Cleanup(func() {
		cancelRun()
		runWG.Wait()
	})

	writeStagedRepo("1111111111111111111111111111111111111111", 10)
	rep1, err := scip.CompactStagingDir(ctx, stagingDir, outDir)
	if err != nil {
		t.Fatalf("CompactStagingDir v1: %v", err)
	}
	waitForSnapshot(t, store, rep1.SnapshotID)

	readerCtx, stopReaders := context.WithCancel(ctx)
	var readerErr atomic.Pointer[error]
	var readerQueries atomic.Int64
	var readersWG sync.WaitGroup
	for range 8 {
		readersWG.Go(func() {
			for readerCtx.Err() == nil {
				if _, err := allView.Document(ctx, "github.com/org/svc", "svc.go"); err != nil {
					readerErr.CompareAndSwap(nil, new(err))
					return
				}
				defs, err := allView.Definitions(ctx, "github.com/org/svc", "svc.go", "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", 5)
				if err != nil || len(defs.Definitions) != 1 {
					readerErr.CompareAndSwap(nil, new(errors.New("unexpected definitions during hot reload")))
					return
				}
				refs, err := allView.References(ctx, "github.com/org/svc", "svc.go", "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", 5)
				if err != nil || len(refs.References) != 1 {
					readerErr.CompareAndSwap(nil, new(errors.New("unexpected references during hot reload")))
					return
				}
				readerQueries.Add(1)
			}
		})
	}

	var lastSnapID string
	for i, commit := range []string{
		"2222222222222222222222222222222222222222",
		"3333333333333333333333333333333333333333",
		"4444444444444444444444444444444444444444",
	} {
		writeStagedRepo(commit, int32(20+i*10))
		rep, err := scip.CompactStagingDir(ctx, stagingDir, outDir)
		if err != nil {
			t.Fatalf("CompactStagingDir %d: %v", i, err)
		}
		lastSnapID = rep.SnapshotID
		waitForSnapshot(t, store, lastSnapID)
	}

	stopReaders()
	readersWG.Wait()
	if errPtr := readerErr.Load(); errPtr != nil {
		t.Fatalf("concurrent reader failed during hot reload: %v", *errPtr)
	}
	if readerQueries.Load() == 0 {
		t.Fatalf("concurrent readers executed 0 queries")
	}

	finalDefs, err := allView.Definitions(ctx, "github.com/org/svc", "svc.go", "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", 5)
	if err != nil || len(finalDefs.Definitions) != 1 || finalDefs.Definitions[0].Range.StartLine != 40 {
		t.Fatalf("final definitions = (%+v, %v), want StartLine=40", finalDefs, err)
	}

	oldTime := time.Now().Add(-48 * time.Hour)
	for i := range 8 {
		oldSnap := filepath.Join(outDir, "snapshots", "20200101T00000"+string(rune('0'+i))+"Z-old")
		if err := os.MkdirAll(oldSnap, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(oldSnap, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := scip.CompactStagingDir(ctx, stagingDir, outDir); err != nil {
		t.Fatalf("CompactStagingDir GC run: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(outDir, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "-old") {
			t.Errorf("expired snapshot %s was not garbage collected", e.Name())
		}
	}

	cancelRun()
	runWG.Wait()
	future := scip.CurrentManifest{
		SchemaVersion: scip.SchemaVersion,
		SnapshotID:    lastSnapID,
		SQLitePath:    "snapshots/" + lastSnapID + "/scip.sqlite",
		StartedAt:     time.Now().UTC().Add(time.Hour),
		RepoCount:     1,
	}
	raw, err := json.Marshal(future)
	if err != nil {
		t.Fatalf("marshal future manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scip.CompactStagingDir(ctx, stagingDir, outDir); !errors.Is(err, scip.ErrStaleSnapshot) {
		t.Fatalf("stale publish err = %v, want ErrStaleSnapshot", err)
	}
}

func TestConcurrentRunAndClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	stagingDir := filepath.Join(tmp, "staging")
	outDir := filepath.Join(tmp, "out")

	const (
		commit = "1111111111111111111111111111111111111111"
		sym    = "scip-go gomod github.com/org/race v1.0.0 race/Run()."
	)
	srcMetaDir := filepath.Join(stagingDir, "src", "org", "race")
	if err := os.MkdirAll(srcMetaDir, 0o750); err != nil {
		t.Fatal(err)
	}
	metaBytes, err := json.Marshal(scip.SourceMetadata{
		Repo:          "github.com/org/race",
		GitHubRepoID:  77,
		Commit:        commit,
		DefaultBranch: "main",
		Languages:     []string{"Go"},
		FetchedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMetaDir, "source.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSCIPFile(t, filepath.Join(stagingDir, "raw", "org", "race"), commit+"-1.scip.zst", &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "race.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{1, 5, 8}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}, true)

	if _, err := scip.CompactStagingDir(ctx, stagingDir, outDir); err != nil {
		t.Fatalf("CompactStagingDir initial: %v", err)
	}

	for range 5 {
		store, err := scip.OpenDir(ctx, outDir, scip.Options{
			PollInterval: time.Millisecond,
			Logger:       slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatalf("OpenDir: %v", err)
		}

		runCtx, cancelRun := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() {
			store.Run(runCtx)
		})
		wg.Go(func() {
			view := store.View(index.All())
			for runCtx.Err() == nil {
				_, _ = view.Repos(ctx)
				_, _ = view.Definitions(ctx, "github.com/org/race", "race.go", sym, 5)
			}
		})

		if _, err := scip.CompactStagingDir(ctx, stagingDir, outDir); err != nil {
			cancelRun()
			wg.Wait()
			t.Fatalf("CompactStagingDir reload: %v", err)
		}
		if err := store.Close(); err != nil {
			cancelRun()
			wg.Wait()
			t.Fatalf("Store.Close: %v", err)
		}
		cancelRun()
		wg.Wait()

		if _, err := store.View(index.All()).Repos(ctx); !errors.Is(err, scip.ErrUnavailable) {
			t.Fatalf("Repos after Close: err = %v, want ErrUnavailable", err)
		}
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const (
		commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		sym    = "scip-go gomod github.com/org/esc v1.0.0 esc/Fn()."
	)
	idx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "esc.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{1, 5, 7}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}
	outsideSCIP := writeSCIPFile(t, filepath.Join(tmp, "outside"), commit+"-1.scip.zst", idx, true)
	outsideDB := filepath.Join(tmp, "outside", "outside.sqlite")
	if _, err := scip.CompactFiles(ctx, outsideDB, []scip.RepoInput{
		{Name: "github.com/org/esc", SCIPPaths: []string{outsideSCIP}},
	}); err != nil {
		t.Fatalf("CompactFiles outside: %v", err)
	}

	t.Run("CURRENT.json sqlite_path symlink escape", func(t *testing.T) {
		outDir := filepath.Join(tmp, "out-symlink")
		if err := os.MkdirAll(filepath.Join(outDir, "snapshots"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDB, filepath.Join(outDir, "snapshots", "escape.sqlite")); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(scip.CurrentManifest{
			SchemaVersion: scip.SchemaVersion,
			SnapshotID:    "snap-escape",
			SQLitePath:    "snapshots/escape.sqlite",
			StartedAt:     time.Now().UTC(),
			RepoCount:     1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := scip.OpenDir(ctx, outDir, scip.Options{Logger: slog.New(slog.DiscardHandler)}); err == nil {
			t.Fatalf("OpenDir accepted symlink escaping outDir, want error")
		}
	})

	t.Run("CURRENT.json sqlite_path directory rejected", func(t *testing.T) {
		outDir := filepath.Join(tmp, "out-dir-path")
		if err := os.MkdirAll(filepath.Join(outDir, "snapshots", "adir"), 0o750); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(scip.CurrentManifest{
			SchemaVersion: scip.SchemaVersion,
			SnapshotID:    "snap-dir",
			SQLitePath:    "snapshots/adir",
			StartedAt:     time.Now().UTC(),
			RepoCount:     1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := scip.OpenDir(ctx, outDir, scip.Options{Logger: slog.New(slog.DiscardHandler)}); err == nil {
			t.Fatalf("OpenDir accepted directory sqlite_path, want error")
		}
	})

	t.Run("staging src source.json symlink escape", func(t *testing.T) {
		stagingDir := filepath.Join(tmp, "staging-src-symlink")
		outDir := filepath.Join(tmp, "staging-src-out")
		outsideMeta := filepath.Join(tmp, "outside", "source.json")
		metaBytes, err := json.Marshal(scip.SourceMetadata{
			Repo:   "github.com/org/esc",
			Commit: commit,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outsideMeta, metaBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		srcRepoDir := filepath.Join(stagingDir, "src", "org", "esc")
		if err := os.MkdirAll(srcRepoDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideMeta, filepath.Join(srcRepoDir, "source.json")); err != nil {
			t.Fatal(err)
		}
		writeSCIPFile(t, filepath.Join(stagingDir, "raw", "org", "esc"), commit+"-1.scip.zst", idx, true)

		rep, err := scip.CompactStagingDir(ctx, stagingDir, outDir)
		if err != nil {
			t.Fatalf("CompactStagingDir: %v", err)
		}
		if rep.RepoCount != 0 || len(rep.Skipped) != 1 {
			t.Fatalf("expected symlinked source.json to be skipped, got RepoCount=%d Skipped=%+v", rep.RepoCount, rep.Skipped)
		}
	})

	t.Run("staging raw file and dir symlink escape", func(t *testing.T) {
		stagingDir := filepath.Join(tmp, "staging-raw-symlink")
		outDir := filepath.Join(tmp, "staging-raw-out")

		writeMeta := func(rel, repo string) {
			t.Helper()
			dir := filepath.Join(stagingDir, "src", rel)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(scip.SourceMetadata{Repo: repo, Commit: commit})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "source.json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		writeMeta("org/file-esc", "github.com/org/file-esc")
		rawFileEscDir := filepath.Join(stagingDir, "raw", "org", "file-esc")
		if err := os.MkdirAll(rawFileEscDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSCIP, filepath.Join(rawFileEscDir, commit+"-1.scip.zst")); err != nil {
			t.Fatal(err)
		}

		writeMeta("org/dir-esc", "github.com/org/dir-esc")
		if err := os.Symlink(filepath.Join(tmp, "outside"), filepath.Join(stagingDir, "raw", "org", "dir-esc")); err != nil {
			t.Fatal(err)
		}

		rep, err := scip.CompactStagingDir(ctx, stagingDir, outDir)
		if err != nil {
			t.Fatalf("CompactStagingDir: %v", err)
		}
		if rep.RepoCount != 0 || len(rep.Skipped) != 2 {
			t.Fatalf("expected both raw symlink escapes to be skipped, got RepoCount=%d Skipped=%+v", rep.RepoCount, rep.Skipped)
		}
	})
}

func TestMultiSCIPFileDocumentMerge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const (
		symOne = "scip-go gomod github.com/org/multi v1.0.0 pkg/One()."
		symTwo = "scip-go gomod github.com/org/multi v1.0.0 pkg/Two()."
	)
	part1 := writeSCIPFile(t, tmp, "part1.scip.zst", &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-go", Version: "0.1.0"}},
		Documents: []*scippb.Document{{
			RelativePath: "pkg/shared.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:      symOne,
				DisplayName: "One",
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{5, 5, 8}, Symbol: symOne, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}, true)
	part2 := writeSCIPFile(t, tmp, "part2.scip.zst", &scippb.Index{
		Metadata: &scippb.Metadata{ToolInfo: &scippb.ToolInfo{Name: "scip-extra", Version: "0.2.0"}},
		Documents: []*scippb.Document{{
			RelativePath: "pkg/shared.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:      symTwo,
				DisplayName: "Two",
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{15, 5, 8}, Symbol: symTwo, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{20, 2, 5}, Symbol: symOne, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}, true)

	outDB := filepath.Join(tmp, "merged.sqlite")
	rep, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{{
		Name:      "github.com/org/multi",
		SCIPPaths: []string{part1, part2},
	}})
	if err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}
	if rep.RepoCount != 1 || rep.DocCount != 1 || len(rep.Skipped) != 0 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	view := store.View(index.All())
	doc, err := view.Document(ctx, "github.com/org/multi", "pkg/shared.go")
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if len(doc.Proto.GetOccurrences()) != 3 {
		t.Fatalf("merged occurrences = %d, want 3", len(doc.Proto.GetOccurrences()))
	}
	if len(doc.Proto.GetSymbols()) != 2 {
		t.Fatalf("merged symbols = %d, want 2", len(doc.Proto.GetSymbols()))
	}
	if doc.Repo.ToolInfo != "scip-extra@0.2.0,scip-go@0.1.0" {
		t.Errorf("ToolInfo = %q, want %q", doc.Repo.ToolInfo, "scip-extra@0.2.0,scip-go@0.1.0")
	}

	defsTwo, err := view.Definitions(ctx, "github.com/org/multi", "pkg/shared.go", symTwo, 5)
	if err != nil || len(defsTwo.Definitions) != 1 || defsTwo.Definitions[0].Range.StartLine != 15 {
		t.Fatalf("Definitions(symTwo) = (%+v, %v)", defsTwo, err)
	}
	refsOne, err := view.References(ctx, "github.com/org/multi", "pkg/shared.go", symOne, 5)
	if err != nil || len(refsOne.References) != 1 || refsOne.References[0].Range.StartLine != 20 {
		t.Fatalf("References(symOne) = (%+v, %v)", refsOne, err)
	}
}

func TestInvalidCurrentManifest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("corrupt JSON", func(t *testing.T) {
		outDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := scip.OpenDir(ctx, outDir, scip.Options{Logger: slog.New(slog.DiscardHandler)}); err == nil {
			t.Fatalf("OpenDir accepted corrupt CURRENT.json, want error")
		}
	})

	t.Run("empty snapshot_id", func(t *testing.T) {
		outDir := t.TempDir()
		raw, err := json.Marshal(scip.CurrentManifest{
			SchemaVersion: scip.SchemaVersion,
			SnapshotID:    "",
			SQLitePath:    "snapshots/x/scip.sqlite",
			StartedAt:     time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := scip.OpenDir(ctx, outDir, scip.Options{Logger: slog.New(slog.DiscardHandler)}); err == nil {
			t.Fatalf("OpenDir accepted empty snapshot_id, want error")
		}
	})
}

func TestRepoInfoLanguagesDefensiveCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const sym = "scip-go gomod github.com/org/copy v1.0.0 copy/Fn()."
	scipPath := writeSCIPFile(t, tmp, "copy.scip.zst", &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "copy.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{1, 5, 7}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{5, 2, 4}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}, true)

	outDB := filepath.Join(tmp, "copy.sqlite")
	if _, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{{
		Name:      "github.com/org/copy",
		Languages: []string{"Go", "SQL"},
		SCIPPaths: []string{scipPath},
	}}); err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	view := store.View(index.All())

	repos, err := view.Repos(ctx)
	if err != nil {
		t.Fatalf("Repos: %v", err)
	}
	repos["github.com/org/copy"].Languages[0] = "MUTATED_REPOS"

	doc, err := view.Document(ctx, "github.com/org/copy", "copy.go")
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if doc.Repo.Languages[0] != "Go" {
		t.Fatalf("Document saw mutated Languages[0] = %q, want Go", doc.Repo.Languages[0])
	}
	doc.Repo.Languages[0] = "MUTATED_DOC"

	defs, err := view.Definitions(ctx, "github.com/org/copy", "copy.go", sym, 5)
	if err != nil || len(defs.Definitions) != 1 {
		t.Fatalf("Definitions = (%+v, %v)", defs, err)
	}
	if defs.Definitions[0].Repo.Languages[0] != "Go" {
		t.Fatalf("Definitions saw mutated Languages[0] = %q, want Go", defs.Definitions[0].Repo.Languages[0])
	}
	defs.Definitions[0].Repo.Languages[0] = "MUTATED_DEF"

	refs, err := view.References(ctx, "github.com/org/copy", "copy.go", sym, 5)
	if err != nil || len(refs.References) != 1 {
		t.Fatalf("References = (%+v, %v)", refs, err)
	}
	if refs.References[0].Repo.Languages[0] != "Go" {
		t.Fatalf("References saw mutated Languages[0] = %q, want Go", refs.References[0].Repo.Languages[0])
	}
	refs.References[0].Repo.Languages[0] = "MUTATED_REF"

	reposAgain, err := view.Repos(ctx)
	if err != nil {
		t.Fatalf("Repos again: %v", err)
	}
	if reposAgain["github.com/org/copy"].Languages[0] != "Go" {
		t.Fatalf("Repos again saw mutated Languages[0] = %q, want Go", reposAgain["github.com/org/copy"].Languages[0])
	}
}

func waitForSnapshot(t *testing.T, store *scip.Store, wantID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if store.SnapshotID() == wantID {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for snapshot %q (current=%q)", wantID, store.SnapshotID())
}

func TestSymbolRelationshipsImplementationsAndReferences(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const (
		symIfaceV2   = "scip-go gomod github.com/org/api v2.0.0 store/Store#Get()."
		symIfaceV1   = "scip-go gomod github.com/org/api v1.0.0 store/Store#Get()."
		symMemImpl   = "scip-go gomod github.com/org/mem v1.0.0 mem/MemStore#Get()."
		symSQLImpl   = "scip-go gomod github.com/org/sql v1.0.0 sql/SQLStore#Get()."
		symGrand     = "scip-go gomod github.com/org/grand v1.0.0 grand/GrandStore#Get()."
		symVaultImpl = "scip-go gomod github.com/org/secret v1.0.0 vault/VaultStore#Get()."
		symPubA      = "scip-go gomod github.com/org/api v2.0.0 store/PubA()."
		symPubB      = "scip-go gomod github.com/org/api v2.0.0 store/PubB()."
	)

	apiIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "store/store.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symIfaceV2,
				DisplayName:            "Get",
				SignatureDocumentation: &scippb.Signature{Text: "Get(k string) string"},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{2, 1, 4}, Symbol: symIfaceV2, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				// Interface caller in api repo.
				{Range: []int32{10, 4, 7}, Symbol: symIfaceV2, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
				// PubA and PubB definitions and references (used to test unauthorized edge isolation).
				{Range: []int32{20, 5, 9}, Symbol: symPubA, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{21, 5, 9}, Symbol: symPubB, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{25, 2, 6}, Symbol: symPubB, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	// MemStore declares two SymbolInformation entries for the same symbol to
	// verify ON CONFLICT flag OR-merging (IsImplementation | IsReference), and
	// targets symIfaceV1 to verify cross-repo version mismatch via norm_key.
	memIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "mem/mem.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{
				{
					Symbol:                 symMemImpl,
					DisplayName:            "Get",
					SignatureDocumentation: &scippb.Signature{Text: "func (m *MemStore) Get(k string) string"},
					Relationships: []*scippb.Relationship{{
						Symbol:           symIfaceV1,
						IsImplementation: true,
					}},
				},
				{
					Symbol: symMemImpl,
					Relationships: []*scippb.Relationship{{
						Symbol:      symIfaceV1,
						IsReference: true,
					}},
				},
			},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{4, 18, 21}, Symbol: symMemImpl, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				// Direct caller of MemStore#Get.
				{Range: []int32{12, 4, 7}, Symbol: symMemImpl, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
				// Duplicate location: both symMemImpl and symIfaceV1 recorded at line 15, col 4.
				{Range: []int32{15, 4, 7}, Symbol: symMemImpl, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
				{Range: []int32{15, 4, 7}, Symbol: symIfaceV1, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	// SQLStore declares IsImplementation only (not IsReference).
	sqlIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "sql/sql.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symSQLImpl,
				DisplayName:            "Get",
				SignatureDocumentation: &scippb.Signature{Text: "func (s *SQLStore) Get(k string) string"},
				Relationships: []*scippb.Relationship{{
					Symbol:           symIfaceV2,
					IsImplementation: true,
				}},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{6, 18, 21}, Symbol: symSQLImpl, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{18, 4, 7}, Symbol: symSQLImpl, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	// GrandStore implements MemStore (2 hops away from Store).
	grandIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "grand/grand.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol: symGrand,
				Relationships: []*scippb.Relationship{{
					Symbol:           symMemImpl,
					IsImplementation: true,
					IsReference:      true,
				}},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{3, 18, 21}, Symbol: symGrand, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{9, 4, 7}, Symbol: symGrand, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	// Secret repo declares an implementation of Store AND an edge PubA -> PubB.
	secretIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "vault/vault.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{
				{
					Symbol: symVaultImpl,
					Relationships: []*scippb.Relationship{{
						Symbol:           symIfaceV2,
						IsImplementation: true,
						IsReference:      true,
					}},
				},
				{
					Symbol: symPubA,
					Relationships: []*scippb.Relationship{{
						Symbol:      symPubB,
						IsReference: true,
					}},
				},
			},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{5, 18, 21}, Symbol: symVaultImpl, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{11, 4, 7}, Symbol: symVaultImpl, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	outDB := filepath.Join(tmp, "rel.sqlite")
	if _, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{
		{Name: "github.com/org/api", IndexedAt: baseTime, GitHubRepoID: 1, SCIPPaths: []string{writeSCIPFile(t, tmp, "api.scip", apiIdx, false)}},
		{Name: "github.com/org/mem", IndexedAt: baseTime, GitHubRepoID: 2, SCIPPaths: []string{writeSCIPFile(t, tmp, "mem.scip", memIdx, false)}},
		{Name: "github.com/org/sql", IndexedAt: baseTime, GitHubRepoID: 3, SCIPPaths: []string{writeSCIPFile(t, tmp, "sql.scip", sqlIdx, false)}},
		{Name: "github.com/org/grand", IndexedAt: baseTime, GitHubRepoID: 4, SCIPPaths: []string{writeSCIPFile(t, tmp, "grand.scip", grandIdx, false)}},
		{Name: "github.com/org/secret", IndexedAt: baseTime, GitHubRepoID: 99, SCIPPaths: []string{writeSCIPFile(t, tmp, "secret.scip", secretIdx, false)}},
	}); err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	pubScope := index.OnlyGrants(
		index.RepoGrant{Name: "github.com/org/api", CreatedAt: baseTime.Add(-time.Hour), RepoID: 1},
		index.RepoGrant{Name: "github.com/org/mem", CreatedAt: baseTime.Add(-time.Hour), RepoID: 2},
		index.RepoGrant{Name: "github.com/org/sql", CreatedAt: baseTime.Add(-time.Hour), RepoID: 3},
		index.RepoGrant{Name: "github.com/org/grand", CreatedAt: baseTime.Add(-time.Hour), RepoID: 4},
	)
	view := store.View(pubScope)

	// Implementations of Store#Get: MemStore and SQLStore (cross-repo + version mismatch), never VaultStore.
	impls, err := view.Implementations(ctx, "github.com/org/api", symIfaceV2, 10)
	if err != nil {
		t.Fatalf("Implementations: %v", err)
	}
	if impls.Truncated || len(impls.Definitions) != 2 {
		t.Fatalf("Implementations = (%d, truncated=%v), want (2, false)", len(impls.Definitions), impls.Truncated)
	}
	gotRepos := []string{impls.Definitions[0].Repo.Name, impls.Definitions[1].Repo.Name}
	if gotRepos[0] != "github.com/org/mem" || gotRepos[1] != "github.com/org/sql" {
		t.Fatalf("Implementations repos = %v, want [mem sql]", gotRepos)
	}
	if impls.Definitions[0].Doc == nil || !strings.Contains(impls.Definitions[0].Doc.Signature, "MemStore") {
		t.Errorf("MemStore Doc = %+v, want signature", impls.Definitions[0].Doc)
	}

	// Implementations truncation with limit=1.
	implsLim, err := view.Implementations(ctx, "github.com/org/api", symIfaceV2, 1)
	if err != nil {
		t.Fatalf("Implementations(limit=1): %v", err)
	}
	if !implsLim.Truncated || len(implsLim.Definitions) != 1 {
		t.Fatalf("Implementations(limit=1) = (%d, truncated=%v), want (1, true)", len(implsLim.Definitions), implsLim.Truncated)
	}

	// Local symbol returns empty Implementations.
	localImpls, err := view.Implementations(ctx, "github.com/org/api", "local 0", 10)
	if err != nil || len(localImpls.Definitions) != 0 {
		t.Fatalf("Implementations(local) = (%+v, %v), want empty", localImpls, err)
	}

	// References of MemStore#Get:
	// - Direct: mem/mem.go:12 and mem/mem.go:15 (ViaRelationship=false)
	// - Related forward (Store#Get): store/store.go:10 (ViaRelationship=true); mem/mem.go:15 deduped!
	// - Related reverse (GrandStore#Get has IsReference -> MemStore): grand/grand.go:9 (ViaRelationship=true)
	memRefs, err := view.References(ctx, "github.com/org/mem", "mem/mem.go", symMemImpl, 20)
	if err != nil {
		t.Fatalf("References(MemStore): %v", err)
	}
	if memRefs.Truncated || len(memRefs.References) != 4 {
		t.Fatalf("References(MemStore) = %+v, want 4 refs", memRefs)
	}
	var directCount, relCount int
	for _, r := range memRefs.References {
		if r.Repo.Name == "github.com/org/secret" {
			t.Fatalf("secret repo leaked in References(MemStore)")
		}
		if r.ViaRelationship {
			relCount++
		} else {
			directCount++
		}
	}
	if directCount != 2 || relCount != 2 {
		t.Fatalf("References(MemStore) direct=%d rel=%d, want 2 and 2", directCount, relCount)
	}

	// References of Store#Get:
	// - Direct: store/store.go:10, mem/mem.go:15 (ViaRelationship=false)
	// - Reverse IsReference: MemStore#Get -> mem/mem.go:12 (ViaRelationship=true; line 15 deduped)
	// - SQLStore#Get has IsImplementation only (no IsReference), so sql/sql.go:18 is NOT included.
	// - VaultStore#Get is out of scope, so vault/vault.go:11 is NOT included.
	ifaceRefs, err := view.References(ctx, "github.com/org/api", "store/store.go", symIfaceV2, 20)
	if err != nil {
		t.Fatalf("References(Store): %v", err)
	}
	if len(ifaceRefs.References) != 3 {
		t.Fatalf("References(Store) = %+v, want 3 refs", ifaceRefs)
	}
	for _, r := range ifaceRefs.References {
		if r.Repo.Name == "github.com/org/sql" || r.Repo.Name == "github.com/org/secret" {
			t.Fatalf("unexpected repo %s in References(Store)", r.Repo.Name)
		}
	}

	// SQLStore#Get has IsImplementation only (no IsReference), so its References
	// must NOT expand to Store#Get's callers (mirrors Dog# -> Animal# in SCIP spec).
	sqlRefs, err := view.References(ctx, "github.com/org/sql", "sql/sql.go", symSQLImpl, 20)
	if err != nil {
		t.Fatalf("References(SQLStore): %v", err)
	}
	if len(sqlRefs.References) != 1 || sqlRefs.References[0].Repo.Name != "github.com/org/sql" || sqlRefs.References[0].ViaRelationship {
		t.Fatalf("References(SQLStore) = %+v, want only direct sql ref", sqlRefs.References)
	}

	// 1-hop boundary: References of GrandStore#Get includes MemStore callers
	// (1 hop), NOT Store#Get callers (2 hops).
	grandRefs, err := view.References(ctx, "github.com/org/grand", "grand/grand.go", symGrand, 20)
	if err != nil {
		t.Fatalf("References(GrandStore): %v", err)
	}
	for _, r := range grandRefs.References {
		if r.Repo.Name == "github.com/org/api" {
			t.Fatalf("2-hop reference leaked into References(GrandStore): %+v", r)
		}
	}
	if len(grandRefs.References) != 3 {
		t.Fatalf("References(GrandStore) count = %d, want 3 (1 direct + 2 MemStore refs)", len(grandRefs.References))
	}

	// Scope isolation on relationship edges: secret repo declared PubA -> PubB,
	// so pubScope (without secret) must NOT see PubB's reference when querying PubA.
	pubARefs, err := view.References(ctx, "github.com/org/api", "store/store.go", symPubA, 10)
	if err != nil {
		t.Fatalf("References(PubA): %v", err)
	}
	if len(pubARefs.References) != 0 {
		t.Fatalf("unauthorized edge leaked in References(PubA): %+v", pubARefs.References)
	}

	// With full scope (including secret), the PubA -> PubB edge IS visible.
	allView := store.View(index.All())
	pubARefsAll, err := allView.References(ctx, "github.com/org/api", "store/store.go", symPubA, 10)
	if err != nil {
		t.Fatalf("References(PubA, all): %v", err)
	}
	if len(pubARefsAll.References) != 1 || !pubARefsAll.References[0].ViaRelationship {
		t.Fatalf("References(PubA, all) = %+v, want 1 related ref", pubARefsAll)
	}
}

func TestRelDefinitionFallback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const (
		symAlias  = "scip-go gomod github.com/org/app v1.0.0 pkg/Alias."
		symTarget = "scip-go gomod github.com/org/lib v1.0.0 pkg/Target#"
	)

	libIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "pkg/target.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol:                 symTarget,
				DisplayName:            "Target",
				SignatureDocumentation: &scippb.Signature{Text: "type Target struct{}"},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{2, 5, 11}, Symbol: symTarget, SymbolRoles: int32(scippb.SymbolRole_Definition)},
			},
		}},
	}
	appIdx := &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "pkg/alias.go",
			Language:     "Go",
			Symbols: []*scippb.SymbolInformation{{
				Symbol: symAlias,
				Relationships: []*scippb.Relationship{{
					Symbol:       symTarget,
					IsDefinition: true,
				}},
			}},
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{4, 2, 7}, Symbol: symAlias, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	outDB := filepath.Join(tmp, "reldef.sqlite")
	if _, err := scip.CompactFiles(ctx, outDB, []scip.RepoInput{
		{Name: "github.com/org/lib", IndexedAt: baseTime, GitHubRepoID: 1, SCIPPaths: []string{writeSCIPFile(t, tmp, "lib.scip", libIdx, false)}},
		{Name: "github.com/org/app", IndexedAt: baseTime, GitHubRepoID: 2, SCIPPaths: []string{writeSCIPFile(t, tmp, "app.scip", appIdx, false)}},
	}); err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}

	store, err := scip.OpenFile(ctx, outDB, scip.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Permitted caller sees Target's definition via RelDefinition fallback.
	defs, err := store.View(index.All()).Definitions(ctx, "github.com/org/app", "pkg/alias.go", symAlias, 10)
	if err != nil {
		t.Fatalf("Definitions(Alias): %v", err)
	}
	if len(defs.Definitions) != 1 || defs.Definitions[0].Symbol != symTarget {
		t.Fatalf("Definitions(Alias) = %+v, want Target definition", defs)
	}

	// Scope lacking the edge repo (app) must not follow app's RelDefinition edge.
	libOnlyScope := index.OnlyGrants(index.RepoGrant{Name: "github.com/org/lib", CreatedAt: baseTime.Add(-time.Hour), RepoID: 1})
	defsLibOnly, err := store.View(libOnlyScope).Definitions(ctx, "github.com/org/lib", "pkg/target.go", symAlias, 10)
	if err != nil {
		t.Fatalf("Definitions(Alias, libOnly): %v", err)
	}
	if len(defsLibOnly.Definitions) != 0 {
		t.Fatalf("Definitions(Alias, libOnly) leaked %+v", defsLibOnly.Definitions)
	}
}

func TestSchemaV1BackwardCompatibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	const sym = "scip-go gomod github.com/org/v1 v1.0.0 pkg/Fn()."
	scipPath := writeSCIPFile(t, tmp, "v1.scip", &scippb.Index{
		Documents: []*scippb.Document{{
			RelativePath: "pkg/fn.go",
			Language:     "Go",
			Occurrences: []*scippb.Occurrence{
				{Range: []int32{1, 5, 7}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_Definition)},
				{Range: []int32{4, 2, 4}, Symbol: sym, SymbolRoles: int32(scippb.SymbolRole_ReadAccess)},
			},
		}},
	}, false)

	snapDir := filepath.Join(tmp, "out")
	dbPath := filepath.Join(snapDir, "snapshots", "snap-v1", "scip.sqlite")
	if _, err := scip.CompactFiles(ctx, dbPath, []scip.RepoInput{{
		Name:      "github.com/org/v1",
		SCIPPaths: []string{scipPath},
	}}); err != nil {
		t.Fatalf("CompactFiles: %v", err)
	}

	// Downgrade the snapshot to schema v1 by dropping symbol_relationships and
	// setting meta.schema_version = '1'.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE symbol_relationships; UPDATE meta SET value = '1' WHERE key = 'schema_version';`); err != nil {
		_ = db.Close()
		t.Fatalf("downgrade to v1: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	manifestRaw, err := json.Marshal(scip.CurrentManifest{
		SchemaVersion: "1",
		SnapshotID:    "snap-v1",
		SQLitePath:    "snapshots/snap-v1/scip.sqlite",
		StartedAt:     time.Now().UTC(),
		RepoCount:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "CURRENT.json"), manifestRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	checkStore := func(t *testing.T, st *scip.Store) {
		t.Helper()
		view := st.View(index.All())
		defs, err := view.Definitions(ctx, "github.com/org/v1", "pkg/fn.go", sym, 5)
		if err != nil || len(defs.Definitions) != 1 {
			t.Fatalf("v1 Definitions = (%+v, %v)", defs, err)
		}
		refs, err := view.References(ctx, "github.com/org/v1", "pkg/fn.go", sym, 5)
		if err != nil || len(refs.References) != 1 {
			t.Fatalf("v1 References = (%+v, %v)", refs, err)
		}
		impls, err := view.Implementations(ctx, "github.com/org/v1", sym, 5)
		if err != nil || len(impls.Definitions) != 0 {
			t.Fatalf("v1 Implementations = (%+v, %v), want empty", impls, err)
		}
	}

	t.Run("OpenFile", func(t *testing.T) {
		st, err := scip.OpenFile(ctx, dbPath, scip.Options{Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatalf("OpenFile v1: %v", err)
		}
		defer func() { _ = st.Close() }()
		checkStore(t, st)
	})

	t.Run("OpenDir", func(t *testing.T) {
		st, err := scip.OpenDir(ctx, snapDir, scip.Options{Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatalf("OpenDir v1: %v", err)
		}
		defer func() { _ = st.Close() }()
		checkStore(t, st)
	})
}
