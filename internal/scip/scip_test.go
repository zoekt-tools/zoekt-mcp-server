package scip_test

import (
	"bytes"
	"context"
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
	runWG.Add(1)
	go func() {
		defer runWG.Done()
		store.Run(runCtx)
	}()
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
	var readerErr atomic.Value
	var readerQueries atomic.Int64
	var readersWG sync.WaitGroup
	for range 8 {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for readerCtx.Err() == nil {
				if _, err := allView.Document(ctx, "github.com/org/svc", "svc.go"); err != nil {
					readerErr.Store(err)
					return
				}
				defs, err := allView.Definitions(ctx, "github.com/org/svc", "svc.go", "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", 5)
				if err != nil || len(defs.Definitions) != 1 {
					readerErr.Store(errors.New("unexpected definitions during hot reload"))
					return
				}
				refs, err := allView.References(ctx, "github.com/org/svc", "svc.go", "scip-go gomod github.com/org/svc v1.0.0 svc/Serve().", 5)
				if err != nil || len(refs.References) != 1 {
					readerErr.Store(errors.New("unexpected references during hot reload"))
					return
				}
				readerQueries.Add(1)
			}
		}()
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
	if errVal := readerErr.Load(); errVal != nil {
		t.Fatalf("concurrent reader failed during hot reload: %v", errVal)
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
	raw, _ := json.Marshal(future)
	if err := os.WriteFile(filepath.Join(outDir, "CURRENT.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scip.CompactStagingDir(ctx, stagingDir, outDir); !errors.Is(err, scip.ErrStaleSnapshot) {
		t.Fatalf("stale publish err = %v, want ErrStaleSnapshot", err)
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
