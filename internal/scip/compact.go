package scip

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/proto"
)

// RepoInput describes one repository's SCIP artifacts to compile into a
// snapshot.
type RepoInput struct {
	Name          string
	CommitSHA     string
	DefaultBranch string
	IndexedAt     time.Time
	GitHubRepoID  int64
	Languages     []string
	SourceSHA256  string
	SCIPPaths     []string
	HashesPaths   []string
	SourceDir     string
	artifactRoot  string
}

// SkippedRepo records a repository isolated and skipped during compaction.
type SkippedRepo struct {
	Name   string
	Reason string
}

// CompactReport summarizes the outcome of a compaction run.
type CompactReport struct {
	SnapshotID  string
	OutputPath  string
	RepoCount   int
	DocCount    int
	SymbolCount int
	Skipped     []SkippedRepo
}

// CompactFiles compiles the provided repository SCIP inputs into a single
// immutable SQLite file at outSQLitePath. A corrupt or limit-violating
// repository is isolated and recorded in CompactReport.Skipped without aborting
// healthy repositories.
func CompactFiles(ctx context.Context, outSQLitePath string, inputs []RepoInput) (CompactReport, error) {
	return compactFilesWithID(ctx, outSQLitePath, newSnapshotID(time.Now().UTC()), inputs)
}

func compactFilesWithID(ctx context.Context, outSQLitePath, snapshotID string, inputs []RepoInput) (CompactReport, error) {
	if outSQLitePath == "" {
		return CompactReport{}, errors.New("scip: output sqlite path is required")
	}
	outDir := filepath.Dir(outSQLitePath)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return CompactReport{}, fmt.Errorf("scip: create output dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(outDir, ".scip-*.sqlite.tmp")
	if err != nil {
		return CompactReport{}, fmt.Errorf("scip: create temp sqlite: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Close(); err != nil {
		return CompactReport{}, fmt.Errorf("scip: close temp sqlite: %w", err)
	}

	db, err := sql.Open("sqlite", tmpPath)
	if err != nil {
		return CompactReport{}, fmt.Errorf("scip: open build db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	dbClosed := false
	defer func() {
		if !dbClosed {
			_ = db.Close()
		}
	}()

	if _, err := db.ExecContext(ctx, buildPragmas); err != nil {
		return CompactReport{}, fmt.Errorf("scip: set build pragmas: %w", err)
	}
	if _, err := db.ExecContext(ctx, schemaDDL); err != nil {
		return CompactReport{}, fmt.Errorf("scip: create schema: %w", err)
	}

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return CompactReport{}, fmt.Errorf("scip: init zstd encoder: %w", err)
	}
	defer func() { _ = enc.Close() }()

	sorted := slices.Clone(inputs)
	slices.SortFunc(sorted, func(a, b RepoInput) int {
		return cmp.Compare(a.Name, b.Name)
	})

	b := &compactor{
		db:             db,
		enc:            enc,
		symIDBySymbol:  make(map[string]int64),
		nextRepoID:     1,
		nextDocID:      1,
		nextSymID:      1,
		maxDecompBytes: maxDecompressedBytes,
		maxDocs:        maxDocsPerRepo,
	}

	report := CompactReport{
		SnapshotID: snapshotID,
		OutputPath: outSQLitePath,
	}

	for _, in := range sorted {
		if err := ctx.Err(); err != nil {
			return CompactReport{}, err
		}
		if in.Name == "" {
			report.Skipped = append(report.Skipped, SkippedRepo{Name: "", Reason: "empty repository name"})
			continue
		}
		if len(in.SCIPPaths) == 0 {
			report.Skipped = append(report.Skipped, SkippedRepo{Name: in.Name, Reason: "no SCIP input paths"})
			continue
		}
		docs, err := b.compactRepo(ctx, in)
		if err != nil {
			if ctx.Err() != nil {
				return CompactReport{}, ctx.Err()
			}
			report.Skipped = append(report.Skipped, SkippedRepo{Name: in.Name, Reason: err.Error()})
			continue
		}
		report.RepoCount++
		report.DocCount += docs
	}
	report.SymbolCount = len(b.symIDBySymbol)

	builtAt := time.Now().UTC().Format(time.RFC3339)
	metaRows := [][2]string{
		{"schema_version", SchemaVersion},
		{"snapshot_id", snapshotID},
		{"built_at", builtAt},
		{"repo_count", strconv.Itoa(report.RepoCount)},
	}
	for _, kv := range metaRows {
		if _, err := db.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES(?, ?)`, kv[0], kv[1]); err != nil {
			return CompactReport{}, fmt.Errorf("scip: write meta %s: %w", kv[0], err)
		}
	}

	if _, err := db.ExecContext(ctx, `ANALYZE;`); err != nil {
		return CompactReport{}, fmt.Errorf("scip: analyze: %w", err)
	}
	var integrity string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check;`).Scan(&integrity); err != nil {
		return CompactReport{}, fmt.Errorf("scip: integrity_check: %w", err)
	}
	if integrity != "ok" {
		return CompactReport{}, fmt.Errorf("scip: integrity_check failed: %s", integrity)
	}

	dbClosed = true
	if err := db.Close(); err != nil {
		return CompactReport{}, fmt.Errorf("scip: close build db: %w", err)
	}
	if err := os.Rename(tmpPath, outSQLitePath); err != nil {
		return CompactReport{}, fmt.Errorf("scip: rename sqlite: %w", err)
	}
	cleanupTmp = false
	return report, nil
}

type compactor struct {
	db             *sql.DB
	enc            *zstd.Encoder
	symIDBySymbol  map[string]int64
	nextRepoID     int64
	nextDocID      int64
	nextSymID      int64
	maxDecompBytes int64
	maxDocs        int
}

type repoCompactor struct {
	parent       *compactor
	repoID       int64
	repoName     string
	hashes       map[string]uint64
	srcRoot      *os.Root
	artRoot      *os.Root
	stmts        *repoStmts
	addedSymbols []string
	seenPaths    map[string]int64
	langs        map[string]struct{}
	toolSet      map[string]struct{}
	sourceHasher hash.Hash
	docCount     int
}

func (c *compactor) compactRepo(ctx context.Context, in RepoInput) (int, error) {
	var artRoot *os.Root
	if in.artifactRoot != "" {
		var err error
		artRoot, err = os.OpenRoot(in.artifactRoot)
		if err != nil {
			return 0, fmt.Errorf("open artifact root: %w", err)
		}
		defer func() { _ = artRoot.Close() }()
	}

	hashes, err := loadHashesFiles(artRoot, in.HashesPaths)
	if err != nil {
		return 0, fmt.Errorf("load hashes: %w", err)
	}

	var srcRoot *os.Root
	if in.SourceDir != "" {
		srcRoot, err = os.OpenRoot(in.SourceDir)
		if err != nil {
			return 0, fmt.Errorf("open source dir: %w", err)
		}
		defer func() { _ = srcRoot.Close() }()
	}

	savedRepoID := c.nextRepoID
	savedDocID := c.nextDocID
	savedSymID := c.nextSymID

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}

	rc := &repoCompactor{
		parent:       c,
		repoID:       c.nextRepoID,
		repoName:     in.Name,
		hashes:       hashes,
		srcRoot:      srcRoot,
		artRoot:      artRoot,
		seenPaths:    make(map[string]int64),
		langs:        make(map[string]struct{}, len(in.Languages)),
		toolSet:      make(map[string]struct{}),
		sourceHasher: sha256.New(),
	}
	c.nextRepoID++

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			c.nextRepoID = savedRepoID
			c.nextDocID = savedDocID
			c.nextSymID = savedSymID
			for _, sym := range rc.addedSymbols {
				delete(c.symIDBySymbol, sym)
			}
		}
	}()

	stmts, err := prepareRepoStmts(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer stmts.close()
	rc.stmts = stmts

	indexedAt := in.IndexedAt.UTC()
	if indexedAt.IsZero() {
		indexedAt = time.Now().UTC()
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO repos(repo_id, name, commit_sha, indexed_at, github_repo_id, default_branch, languages, tool_info, source_sha256)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rc.repoID, in.Name, in.CommitSHA, indexedAt.Unix(), in.GitHubRepoID,
		in.DefaultBranch, strings.Join(in.Languages, ","), "", in.SourceSHA256,
	); err != nil {
		return 0, fmt.Errorf("insert repo: %w", err)
	}

	for _, l := range in.Languages {
		if l != "" {
			rc.langs[l] = struct{}{}
		}
	}

	scipPaths := slices.Clone(in.SCIPPaths)
	slices.Sort(scipPaths)

	for _, scipPath := range scipPaths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := rc.ingestSCIPFile(ctx, scipPath); err != nil {
			return 0, err
		}
	}

	sourceSHA := in.SourceSHA256
	if sourceSHA == "" {
		sourceSHA = hex.EncodeToString(rc.sourceHasher.Sum(nil))
	}
	langList := slices.Sorted(maps.Keys(rc.langs))
	toolList := slices.Sorted(maps.Keys(rc.toolSet))

	if _, err := tx.ExecContext(ctx,
		`UPDATE repos SET languages = ?, tool_info = ?, source_sha256 = ? WHERE repo_id = ?`,
		strings.Join(langList, ","), strings.Join(toolList, ","), sourceSHA, rc.repoID,
	); err != nil {
		return 0, fmt.Errorf("update repo metadata: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit repo tx: %w", err)
	}
	committed = true
	return rc.docCount, nil
}

func (rc *repoCompactor) getOrInsertSym(ctx context.Context, canonical, normKey, version string) (int64, error) {
	if id, ok := rc.parent.symIDBySymbol[canonical]; ok {
		return id, nil
	}
	id := rc.parent.nextSymID
	rc.parent.nextSymID++
	if _, err := rc.stmts.insertSym.ExecContext(ctx, id, canonical, normKey, version); err != nil {
		return 0, fmt.Errorf("insert symbol: %w", err)
	}
	rc.parent.symIDBySymbol[canonical] = id
	rc.addedSymbols = append(rc.addedSymbols, canonical)
	return id, nil
}

func (rc *repoCompactor) ingestSCIPFile(ctx context.Context, scipPath string) error {
	f, err := openArtifact(rc.artRoot, scipPath)
	if err != nil {
		return fmt.Errorf("open scip %s: %w", filepath.Base(scipPath), err)
	}
	defer func() { _ = f.Close() }()

	tee := io.TeeReader(f, rc.sourceHasher)
	stream, cleanup, err := maybeDecompressZstd(tee)
	if err != nil {
		return fmt.Errorf("open zstd %s: %w", filepath.Base(scipPath), err)
	}
	defer cleanup()

	limited := &boundedReader{r: stream, remaining: rc.parent.maxDecompBytes}

	visitor := scippb.IndexVisitor{
		VisitMetadata: func(_ context.Context, m *scippb.Metadata) error {
			ti := m.GetToolInfo()
			if ti == nil || ti.GetName() == "" {
				return nil
			}
			label := ti.GetName()
			if ti.GetVersion() != "" {
				label += "@" + ti.GetVersion()
			}
			rc.toolSet[label] = struct{}{}
			return nil
		},
		VisitDocument: func(vctx context.Context, doc *scippb.Document) error {
			relPath, err := ValidateRelativePath(doc.GetRelativePath())
			if err != nil {
				return err
			}
			if lang := doc.GetLanguage(); lang != "" {
				rc.langs[lang] = struct{}{}
			}

			docID, exists := rc.seenPaths[relPath]
			if !exists {
				rc.docCount++
				if rc.docCount > rc.parent.maxDocs {
					return fmt.Errorf("repository exceeds maximum %d documents", rc.parent.maxDocs)
				}
				docID = rc.parent.nextDocID
				rc.parent.nextDocID++
				rc.seenPaths[relPath] = docID

				contentHash := resolveContentHash(relPath, rc.hashes, rc.srcRoot)
				encoded, err := encodeDocumentProto(rc.parent.enc, doc)
				if err != nil {
					return err
				}
				if _, err := rc.stmts.insertDoc.ExecContext(vctx, docID, rc.repoID, relPath, doc.GetLanguage(), encodeContentHash(contentHash), encoded); err != nil {
					return fmt.Errorf("insert document %s: %w", relPath, err)
				}
			} else {
				if err := rc.mergeDocumentProto(vctx, docID, doc); err != nil {
					return fmt.Errorf("merge document %s: %w", relPath, err)
				}
			}

			for _, si := range doc.GetSymbols() {
				if err := rc.indexSymbolDoc(vctx, rc.stmts.upsertSymDoc, si); err != nil {
					return err
				}
			}

			for _, occ := range doc.GetOccurrences() {
				rawSym := occ.GetSymbol()
				if rawSym == "" || scippb.IsLocalSymbol(rawSym) {
					continue
				}
				r, ok := occ.SourceRange()
				if !ok {
					continue
				}
				canonical, normKey, version, isLocal := CanonicalizeSymbol(rawSym, rc.repoName)
				if isLocal {
					continue
				}
				symID, err := rc.getOrInsertSym(vctx, canonical, normKey, version)
				if err != nil {
					return err
				}
				roles := occ.GetSymbolRoles()
				if roles&int32(scippb.SymbolRole_Definition) != 0 {
					encStart, encEnd := int32(-1), int32(-1)
					if er, hasEnc := occ.EnclosingSourceRange(); hasEnc {
						encStart = er.Start.Line
						encEnd = er.End.Line
					}
					if _, err := rc.stmts.insertDef.ExecContext(vctx,
						symID, rc.repoID, docID,
						r.Start.Line, r.Start.Character, r.End.Line, r.End.Character,
						roles, encStart, encEnd,
					); err != nil {
						return fmt.Errorf("insert definition: %w", err)
					}
				} else {
					if _, err := rc.stmts.insertRef.ExecContext(vctx,
						symID, rc.repoID, docID,
						r.Start.Line, r.Start.Character, r.End.Character,
						roles,
					); err != nil {
						return fmt.Errorf("insert reference: %w", err)
					}
				}
			}
			return nil
		},
		VisitExternalSymbol: func(vctx context.Context, si *scippb.SymbolInformation) error {
			return rc.indexSymbolDoc(vctx, rc.stmts.insertExtSymDoc, si)
		},
	}

	if err := parseSCIPStreaming(ctx, limited, visitor); err != nil {
		if limited.isExceeded || errors.Is(err, ErrDecompressionLimit) || errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			return ErrDecompressionLimit
		}
		return fmt.Errorf("parse scip %s: %w", filepath.Base(scipPath), err)
	}
	return nil
}

func (rc *repoCompactor) indexSymbolDoc(ctx context.Context, stmt *sql.Stmt, si *scippb.SymbolInformation) error {
	rawSym := si.GetSymbol()
	if rawSym == "" || scippb.IsLocalSymbol(rawSym) {
		return nil
	}
	canonical, normKey, version, isLocal := CanonicalizeSymbol(rawSym, rc.repoName)
	if isLocal {
		return nil
	}
	symID, err := rc.getOrInsertSym(ctx, canonical, normKey, version)
	if err != nil {
		return err
	}
	sig := TruncateUTF8(si.GetSignatureDocumentation().GetText(), maxDocBytes)
	docText := TruncateUTF8(strings.Join(si.GetDocumentation(), "\n\n"), maxDocBytes)
	if _, err := stmt.ExecContext(ctx, symID, rc.repoID, si.GetDisplayName(), int32(si.GetKind()), sig, docText); err != nil {
		return fmt.Errorf("insert symbol_doc: %w", err)
	}
	for _, rel := range si.GetRelationships() {
		flags := relationshipFlags(rel)
		if flags == 0 {
			continue
		}
		dstRaw := rel.GetSymbol()
		if dstRaw == "" || scippb.IsLocalSymbol(dstRaw) {
			continue
		}
		dstCanon, dstNorm, dstVer, dstLocal := CanonicalizeSymbol(dstRaw, rc.repoName)
		if dstLocal {
			continue
		}
		dstSymID, err := rc.getOrInsertSym(ctx, dstCanon, dstNorm, dstVer)
		if err != nil {
			return err
		}
		if _, err := rc.stmts.upsertRel.ExecContext(ctx, symID, dstSymID, rc.repoID, uint8(flags)); err != nil {
			return fmt.Errorf("insert symbol_relationship: %w", err)
		}
	}
	return nil
}

func relationshipFlags(rel *scippb.Relationship) RelationshipFlags {
	var f RelationshipFlags
	if rel.GetIsReference() {
		f |= RelReference
	}
	if rel.GetIsImplementation() {
		f |= RelImplementation
	}
	if rel.GetIsTypeDefinition() {
		f |= RelTypeDefinition
	}
	if rel.GetIsDefinition() {
		f |= RelDefinition
	}
	return f
}

func (rc *repoCompactor) mergeDocumentProto(ctx context.Context, docID int64, incoming *scippb.Document) error {
	var existingBlob []byte
	if err := rc.stmts.selectDocProto.QueryRowContext(ctx, docID).Scan(&existingBlob); err != nil {
		return err
	}
	existing, err := decodeDocumentProto(existingBlob)
	if err != nil {
		return err
	}
	existing.Occurrences = append(existing.Occurrences, incoming.GetOccurrences()...)
	existing.Symbols = append(existing.Symbols, incoming.GetSymbols()...)
	merged, err := encodeDocumentProto(rc.parent.enc, existing)
	if err != nil {
		return err
	}
	_, err = rc.stmts.updateDocProto.ExecContext(ctx, merged, docID)
	return err
}

type repoStmts struct {
	insertDoc       *sql.Stmt
	selectDocProto  *sql.Stmt
	updateDocProto  *sql.Stmt
	insertSym       *sql.Stmt
	upsertSymDoc    *sql.Stmt
	insertExtSymDoc *sql.Stmt
	insertDef       *sql.Stmt
	insertRef       *sql.Stmt
	upsertRel       *sql.Stmt
}

func prepareRepoStmts(ctx context.Context, tx *sql.Tx) (*repoStmts, error) {
	s := &repoStmts{}
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = tx.PrepareContext(ctx, q)
		return st
	}
	s.insertDoc = prep(`INSERT INTO documents(doc_id, repo_id, path, language, content_hash, doc_proto) VALUES(?, ?, ?, ?, ?, ?)`)
	s.selectDocProto = prep(`SELECT doc_proto FROM documents WHERE doc_id = ?`)
	s.updateDocProto = prep(`UPDATE documents SET doc_proto = ? WHERE doc_id = ?`)
	s.insertSym = prep(`INSERT INTO symbols(sym_id, symbol, norm_key, version) VALUES(?, ?, ?, ?)`)
	s.upsertSymDoc = prep(`INSERT INTO symbol_docs(sym_id, repo_id, display_name, kind, signature, documentation)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(sym_id, repo_id) DO UPDATE SET
			display_name  = CASE WHEN excluded.display_name  != '' THEN excluded.display_name  ELSE symbol_docs.display_name  END,
			kind          = CASE WHEN excluded.kind          != 0  THEN excluded.kind          ELSE symbol_docs.kind          END,
			signature     = CASE WHEN excluded.signature     != '' THEN excluded.signature     ELSE symbol_docs.signature     END,
			documentation = CASE WHEN excluded.documentation != '' THEN excluded.documentation ELSE symbol_docs.documentation END`)
	s.insertExtSymDoc = prep(`INSERT OR IGNORE INTO symbol_docs(sym_id, repo_id, display_name, kind, signature, documentation) VALUES(?, ?, ?, ?, ?, ?)`)
	s.insertDef = prep(`INSERT OR IGNORE INTO definitions(sym_id, repo_id, doc_id, start_line, start_col, end_line, end_col, roles, enclosing_start, enclosing_end) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	s.insertRef = prep(`INSERT OR IGNORE INTO references_index(sym_id, repo_id, doc_id, start_line, start_col, end_col, roles) VALUES(?, ?, ?, ?, ?, ?, ?)`)
	s.upsertRel = prep(`INSERT INTO symbol_relationships(src_sym_id, dst_sym_id, repo_id, flags)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(src_sym_id, dst_sym_id, repo_id) DO UPDATE SET
			flags = symbol_relationships.flags | excluded.flags`)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("prepare statements: %w", err)
	}
	return s, nil
}

func (s *repoStmts) close() {
	for _, st := range []*sql.Stmt{
		s.insertDoc, s.selectDocProto, s.updateDocProto,
		s.insertSym, s.upsertSymDoc, s.insertExtSymDoc,
		s.insertDef, s.insertRef, s.upsertRel,
	} {
		if st != nil {
			_ = st.Close()
		}
	}
}

var sharedZstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(maxDecompressedBytes),
	)
})

func encodeDocumentProto(enc *zstd.Encoder, doc *scippb.Document) ([]byte, error) {
	raw, err := proto.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal document: %w", err)
	}
	return enc.EncodeAll(raw, nil), nil
}

func decodeDocumentProto(blob []byte) (*scippb.Document, error) {
	dec, err := sharedZstdDecoder()
	if err != nil {
		return nil, fmt.Errorf("scip: init zstd decoder: %w", err)
	}
	raw, err := dec.DecodeAll(blob, nil)
	if err != nil {
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			return nil, ErrDecompressionLimit
		}
		return nil, fmt.Errorf("scip: decompress document: %w", err)
	}
	var doc scippb.Document
	if err := proto.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("scip: unmarshal document: %w", err)
	}
	return &doc, nil
}

func encodeContentHash(v uint64) []byte {
	return binary.BigEndian.AppendUint64(make([]byte, 0, 8), v)
}

func decodeContentHash(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}
