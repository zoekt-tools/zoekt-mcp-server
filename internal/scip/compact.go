package scip

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // Register pure-Go SQLite driver.
)

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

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

// CurrentManifest is the JSON schema of CURRENT.json in a snapshot directory.
type CurrentManifest struct {
	SchemaVersion string    `json:"schema_version"`
	SnapshotID    string    `json:"snapshot_id"`
	SQLitePath    string    `json:"sqlite_path"`
	StartedAt     time.Time `json:"started_at"`
	RepoCount     int       `json:"repo_count"`
}

// SourceMetadata is the trusted JSON metadata written by scip-dispatch at
// stagingDir/src/<org>/<repo>/source.json.
type SourceMetadata struct {
	Repo          string    `json:"repo"`
	GitHubRepoID  int64     `json:"github_repo_id"`
	Commit        string    `json:"commit"`
	DefaultBranch string    `json:"default_branch"`
	Languages     []string  `json:"languages"`
	FetchedAt     time.Time `json:"fetched_at"`
}

// CompactFiles compiles the provided repository SCIP inputs into a single
// immutable SQLite file at outSQLitePath. A corrupt or limit-violating
// repository is isolated and recorded in CompactReport.Skipped without aborting
// healthy repositories.
func CompactFiles(ctx context.Context, outSQLitePath string, inputs []RepoInput) (CompactReport, error) {
	return compactFilesWithID(ctx, outSQLitePath, newSnapshotID(time.Now().UTC()), inputs)
}

// CompactStagingDir discovers repositories from stagingDir/src/**/source.json
// and matching stagingDir/raw/<rel>/<commit>*.scip[.zst] artifacts, writes a
// new snapshot under outDir/snapshots/<snapshotID>/scip.sqlite, atomically
// updates outDir/CURRENT.json with a monotonic started_at guard, and prunes
// expired snapshots.
func CompactStagingDir(ctx context.Context, stagingDir, outDir string) (CompactReport, error) {
	startedAt := time.Now().UTC()

	inputs, preSkipped, err := discoverStagingInputs(stagingDir)
	if err != nil {
		return CompactReport{}, err
	}

	snapshotID := newSnapshotID(startedAt)
	relSQLite := path.Join("snapshots", snapshotID, "scip.sqlite")
	outSQLite := filepath.Join(outDir, filepath.FromSlash(relSQLite))

	report, err := compactFilesWithID(ctx, outSQLite, snapshotID, inputs)
	if err != nil {
		return CompactReport{}, err
	}
	report.Skipped = append(preSkipped, report.Skipped...)

	if err := publishCurrent(outDir, CurrentManifest{
		SchemaVersion: SchemaVersion,
		SnapshotID:    snapshotID,
		SQLitePath:    relSQLite,
		StartedAt:     startedAt,
		RepoCount:     report.RepoCount,
	}); err != nil {
		_ = os.RemoveAll(filepath.Join(outDir, "snapshots", snapshotID))
		return CompactReport{}, err
	}

	_ = gcSnapshots(outDir, snapshotID, time.Now().UTC())
	return report, nil
}

func compactFilesWithID(ctx context.Context, outSQLitePath, snapshotID string, inputs []RepoInput) (CompactReport, error) {
	if outSQLitePath == "" {
		return CompactReport{}, errors.New("scip: output sqlite path is required")
	}
	outDir := filepath.Dir(outSQLitePath)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return CompactReport{}, fmt.Errorf("scip: create output dir: %w", err)
	}

	tmpPath := outSQLitePath + ".tmp-" + randomHex(4)
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	db, err := sql.Open("sqlite", tmpPath)
	if err != nil {
		return CompactReport{}, fmt.Errorf("scip: open build db: %w", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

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

func (c *compactor) compactRepo(ctx context.Context, in RepoInput) (int, error) {
	hashes, err := loadHashesFiles(in.HashesPaths)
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
	var addedSymbols []string

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			c.nextRepoID = savedRepoID
			c.nextDocID = savedDocID
			c.nextSymID = savedSymID
			for _, sym := range addedSymbols {
				delete(c.symIDBySymbol, sym)
			}
		}
	}()

	stmts, err := prepareRepoStmts(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer stmts.close()

	repoID := c.nextRepoID
	c.nextRepoID++

	indexedAt := in.IndexedAt.UTC()
	if indexedAt.IsZero() {
		indexedAt = time.Now().UTC()
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO repos(repo_id, name, commit_sha, indexed_at, github_repo_id, default_branch, languages, tool_info, source_sha256)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repoID, in.Name, in.CommitSHA, indexedAt.Unix(), in.GitHubRepoID,
		in.DefaultBranch, strings.Join(in.Languages, ","), "", in.SourceSHA256,
	); err != nil {
		return 0, fmt.Errorf("insert repo: %w", err)
	}

	getOrInsertSym := func(canonical, normKey, version string) (int64, error) {
		if id, ok := c.symIDBySymbol[canonical]; ok {
			return id, nil
		}
		id := c.nextSymID
		c.nextSymID++
		if _, err := stmts.insertSym.ExecContext(ctx, id, canonical, normKey, version); err != nil {
			return 0, fmt.Errorf("insert symbol: %w", err)
		}
		c.symIDBySymbol[canonical] = id
		addedSymbols = append(addedSymbols, canonical)
		return id, nil
	}

	seenPaths := make(map[string]int64)
	langs := make(map[string]struct{}, len(in.Languages))
	for _, l := range in.Languages {
		if l != "" {
			langs[l] = struct{}{}
		}
	}
	var tools []string
	toolSet := make(map[string]struct{})
	sourceHasher := sha256.New()
	docCount := 0

	scipPaths := slices.Clone(in.SCIPPaths)
	slices.Sort(scipPaths)

	for _, scipPath := range scipPaths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := c.ingestSCIPFile(ctx, repoID, in.Name, scipPath, hashes, srcRoot, stmts, getOrInsertSym, seenPaths, langs, &tools, toolSet, sourceHasher, &docCount); err != nil {
			return 0, err
		}
	}

	sourceSHA := in.SourceSHA256
	if sourceSHA == "" {
		sourceSHA = hex.EncodeToString(sourceHasher.Sum(nil))
	}
	langList := make([]string, 0, len(langs))
	for l := range langs {
		langList = append(langList, l)
	}
	slices.Sort(langList)
	slices.Sort(tools)

	if _, err := tx.ExecContext(ctx,
		`UPDATE repos SET languages = ?, tool_info = ?, source_sha256 = ? WHERE repo_id = ?`,
		strings.Join(langList, ","), strings.Join(tools, ","), sourceSHA, repoID,
	); err != nil {
		return 0, fmt.Errorf("update repo metadata: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit repo tx: %w", err)
	}
	committed = true
	return docCount, nil
}

func (c *compactor) ingestSCIPFile(
	ctx context.Context,
	repoID int64,
	repoName string,
	scipPath string,
	hashes map[string]uint64,
	srcRoot *os.Root,
	stmts *repoStmts,
	getOrInsertSym func(canonical, normKey, version string) (int64, error),
	seenPaths map[string]int64,
	langs map[string]struct{},
	tools *[]string,
	toolSet map[string]struct{},
	sourceHasher io.Writer,
	docCount *int,
) error {
	f, err := os.Open(scipPath) //nolint:gosec // scipPath is an explicit caller-provided artifact path
	if err != nil {
		return fmt.Errorf("open scip %s: %w", filepath.Base(scipPath), err)
	}
	defer func() { _ = f.Close() }()

	tee := io.TeeReader(f, sourceHasher)
	stream, cleanup, err := maybeDecompressZstd(tee)
	if err != nil {
		return fmt.Errorf("open zstd %s: %w", filepath.Base(scipPath), err)
	}
	defer cleanup()

	limited := &boundedReader{r: stream, remaining: c.maxDecompBytes}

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
			if _, ok := toolSet[label]; !ok {
				toolSet[label] = struct{}{}
				*tools = append(*tools, label)
			}
			return nil
		},
		VisitDocument: func(vctx context.Context, doc *scippb.Document) error {
			relPath, err := ValidateRelativePath(doc.GetRelativePath())
			if err != nil {
				return err
			}
			if lang := doc.GetLanguage(); lang != "" {
				langs[lang] = struct{}{}
			}

			docID, exists := seenPaths[relPath]
			if !exists {
				*docCount++
				if *docCount > c.maxDocs {
					return fmt.Errorf("repository exceeds maximum %d documents", c.maxDocs)
				}
				docID = c.nextDocID
				c.nextDocID++
				seenPaths[relPath] = docID

				contentHash := resolveContentHash(relPath, hashes, srcRoot)
				encoded, err := encodeDocumentProto(c.enc, doc)
				if err != nil {
					return err
				}
				if _, err := stmts.insertDoc.ExecContext(vctx, docID, repoID, relPath, doc.GetLanguage(), uint64ToSQLInt64(contentHash), encoded); err != nil {
					return fmt.Errorf("insert document %s: %w", relPath, err)
				}
			} else {
				if err := mergeDocumentProto(vctx, stmts, c.enc, docID, doc); err != nil {
					return fmt.Errorf("merge document %s: %w", relPath, err)
				}
			}

			for _, si := range doc.GetSymbols() {
				if err := indexSymbolDoc(vctx, stmts.upsertSymDoc, getOrInsertSym, repoID, repoName, si); err != nil {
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
				canonical, normKey, version, isLocal := CanonicalizeSymbol(rawSym, repoName)
				if isLocal {
					continue
				}
				symID, err := getOrInsertSym(canonical, normKey, version)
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
					if _, err := stmts.insertDef.ExecContext(vctx,
						symID, repoID, docID,
						r.Start.Line, r.Start.Character, r.End.Line, r.End.Character,
						roles, encStart, encEnd,
					); err != nil {
						return fmt.Errorf("insert definition: %w", err)
					}
				} else {
					if _, err := stmts.insertRef.ExecContext(vctx,
						symID, repoID, docID,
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
			return indexSymbolDoc(vctx, stmts.insertExtSymDoc, getOrInsertSym, repoID, repoName, si)
		},
	}

	if err := parseSCIPStreaming(ctx, limited, visitor); err != nil {
		if limited.exceeded || errors.Is(err, ErrDecompressionLimit) {
			return ErrDecompressionLimit
		}
		return fmt.Errorf("parse scip %s: %w", filepath.Base(scipPath), err)
	}
	return nil
}

const (
	maxSCIPMessageBytes = 64 << 20

	scipFieldMetadata        protowire.Number = 1
	scipFieldDocuments       protowire.Number = 2
	scipFieldExternalSymbols protowire.Number = 3
)

func parseSCIPStreaming(ctx context.Context, r *boundedReader, visit scippb.IndexVisitor) error {
	var buf []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		tag, err := readProtoVarint(r)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		fieldNum, wireType := protowire.DecodeTag(tag)
		if fieldNum <= 0 {
			return fmt.Errorf("invalid protobuf field number %d", fieldNum)
		}
		if wireType != protowire.BytesType {
			return fmt.Errorf("unexpected wire type %d for field %d", wireType, fieldNum)
		}
		msgLen, err := readProtoVarint(r)
		if err != nil {
			return err
		}
		if msgLen > uint64(max(r.remaining, 0)) {
			r.exceeded = true
			return ErrDecompressionLimit
		}
		if msgLen > maxSCIPMessageBytes {
			return fmt.Errorf("scip message field %d length %d exceeds %d-byte limit", fieldNum, msgLen, maxSCIPMessageBytes)
		}
		n := int(msgLen)
		if cap(buf) < n {
			buf = make([]byte, n)
		} else {
			buf = buf[:n]
		}
		if n > 0 {
			if _, err := io.ReadFull(r, buf); err != nil {
				return err
			}
		}
		switch fieldNum {
		case scipFieldMetadata:
			if visit.VisitMetadata != nil {
				var m scippb.Metadata
				if err := proto.Unmarshal(buf, &m); err != nil {
					return fmt.Errorf("unmarshal metadata: %w", err)
				}
				if err := visit.VisitMetadata(ctx, &m); err != nil {
					return err
				}
			}
		case scipFieldDocuments:
			if visit.VisitDocument != nil {
				var d scippb.Document
				if err := proto.Unmarshal(buf, &d); err != nil {
					return fmt.Errorf("unmarshal document: %w", err)
				}
				if err := visit.VisitDocument(ctx, &d); err != nil {
					return err
				}
			}
		case scipFieldExternalSymbols:
			if visit.VisitExternalSymbol != nil {
				var si scippb.SymbolInformation
				if err := proto.Unmarshal(buf, &si); err != nil {
					return fmt.Errorf("unmarshal external symbol: %w", err)
				}
				if err := visit.VisitExternalSymbol(ctx, &si); err != nil {
					return err
				}
			}
		}
	}
}

func readProtoVarint(r io.Reader) (uint64, error) {
	var raw [10]byte
	var one [1]byte
	for i := range raw {
		n, err := r.Read(one[:])
		if n == 0 {
			if i == 0 && errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			if err != nil {
				return 0, err
			}
			return 0, io.ErrUnexpectedEOF
		}
		raw[i] = one[0]
		if one[0] < 0x80 {
			v, m := protowire.ConsumeVarint(raw[:i+1])
			if m < 0 {
				return 0, protowire.ParseError(m)
			}
			return v, nil
		}
	}
	return 0, errors.New("protobuf varint overflow")
}

func indexSymbolDoc(
	ctx context.Context,
	stmt *sql.Stmt,
	getOrInsertSym func(canonical, normKey, version string) (int64, error),
	repoID int64,
	repoName string,
	si *scippb.SymbolInformation,
) error {
	rawSym := si.GetSymbol()
	if rawSym == "" || scippb.IsLocalSymbol(rawSym) {
		return nil
	}
	canonical, normKey, version, isLocal := CanonicalizeSymbol(rawSym, repoName)
	if isLocal {
		return nil
	}
	symID, err := getOrInsertSym(canonical, normKey, version)
	if err != nil {
		return err
	}
	sig := TruncateUTF8(si.GetSignatureDocumentation().GetText(), maxDocBytes)
	docText := TruncateUTF8(strings.Join(si.GetDocumentation(), "\n\n"), maxDocBytes)
	if _, err := stmt.ExecContext(ctx, symID, repoID, si.GetDisplayName(), int32(si.GetKind()), sig, docText); err != nil {
		return fmt.Errorf("insert symbol_doc: %w", err)
	}
	return nil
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
		s.insertDef, s.insertRef,
	} {
		if st != nil {
			_ = st.Close()
		}
	}
}

func encodeDocumentProto(enc *zstd.Encoder, doc *scippb.Document) ([]byte, error) {
	raw, err := proto.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal document: %w", err)
	}
	return enc.EncodeAll(raw, nil), nil
}

func mergeDocumentProto(ctx context.Context, stmts *repoStmts, enc *zstd.Encoder, docID int64, incoming *scippb.Document) error {
	var existingBlob []byte
	if err := stmts.selectDocProto.QueryRowContext(ctx, docID).Scan(&existingBlob); err != nil {
		return err
	}
	existing, err := decodeDocumentProto(existingBlob)
	if err != nil {
		return err
	}
	existing.Occurrences = append(existing.Occurrences, incoming.GetOccurrences()...)
	existing.Symbols = append(existing.Symbols, incoming.GetSymbols()...)
	merged, err := encodeDocumentProto(enc, existing)
	if err != nil {
		return err
	}
	_, err = stmts.updateDocProto.ExecContext(ctx, merged, docID)
	return err
}

func decodeDocumentProto(blob []byte) (*scippb.Document, error) {
	dec, err := zstd.NewReader(bytes.NewReader(blob), zstd.WithDecoderMaxMemory(maxDecompressedBytes))
	if err != nil {
		return nil, fmt.Errorf("scip: init zstd decoder: %w", err)
	}
	defer dec.Close()

	limited := &boundedReader{r: dec, remaining: maxDecompressedBytes}
	raw, err := io.ReadAll(limited)
	if err != nil {
		if limited.exceeded {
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

func resolveContentHash(relPath string, hashes map[string]uint64, srcRoot *os.Root) uint64 {
	if h, ok := hashes[relPath]; ok {
		return h
	}
	if srcRoot == nil {
		return 0
	}
	data, err := srcRoot.ReadFile(relPath)
	if err != nil {
		return 0
	}
	return ContentHash(data)
}

func loadHashesFiles(paths []string) (map[string]uint64, error) {
	out := make(map[string]uint64)
	for _, p := range paths {
		if err := loadOneHashesFile(p, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func loadOneHashesFile(p string, out map[string]uint64) error {
	f, err := os.Open(p) //nolint:gosec // explicit caller-provided hashes artifact path
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	stream, cleanup, err := maybeDecompressZstd(f)
	if err != nil {
		return err
	}
	defer cleanup()

	limited := &boundedReader{r: stream, remaining: 64 << 20}
	var hf HashesFile
	if err := json.NewDecoder(limited).Decode(&hf); err != nil {
		if limited.exceeded {
			return fmt.Errorf("hashes file %s exceeds size limit", filepath.Base(p))
		}
		return fmt.Errorf("decode hashes %s: %w", filepath.Base(p), err)
	}
	for filePath, hexHash := range hf.Files {
		h, err := ParseContentHashHex(hexHash)
		if err != nil {
			return fmt.Errorf("hashes %s[%s]: %w", filepath.Base(p), filePath, err)
		}
		out[filePath] = h
	}
	return nil
}

func maybeDecompressZstd(r io.Reader) (io.Reader, func(), error) {
	br := bufio.NewReader(r)
	head, err := br.Peek(len(zstdMagic))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, func() {}, err
	}
	if len(head) == len(zstdMagic) && bytes.Equal(head, zstdMagic) {
		dec, err := zstd.NewReader(br)
		if err != nil {
			return nil, func() {}, err
		}
		return dec, dec.Close, nil
	}
	return br, func() {}, nil
}

type boundedReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, ErrDecompressionLimit
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func discoverStagingInputs(stagingDir string) ([]RepoInput, []SkippedRepo, error) {
	srcDir := filepath.Join(stagingDir, "src")
	rawDir := filepath.Join(stagingDir, "raw")

	var inputs []RepoInput
	var skipped []SkippedRepo

	err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || d.Name() != "source.json" {
			return nil
		}
		relDir, err := filepath.Rel(srcDir, filepath.Dir(p))
		if err != nil {
			return err
		}
		if in, sk := loadStagingRepo(p, rawDir, relDir); sk != nil {
			skipped = append(skipped, *sk)
		} else {
			inputs = append(inputs, in)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("scip: walk staging src dir: %w", err)
	}
	return inputs, skipped, nil
}

func loadStagingRepo(sourceJSONPath, rawDir, relDir string) (RepoInput, *SkippedRepo) {
	data, err := os.ReadFile(sourceJSONPath) //nolint:gosec // walking caller-configured stagingDir
	if err != nil {
		return RepoInput{}, &SkippedRepo{Name: relDir, Reason: fmt.Sprintf("read source.json: %v", err)}
	}
	var meta SourceMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return RepoInput{}, &SkippedRepo{Name: relDir, Reason: fmt.Sprintf("parse source.json: %v", err)}
	}
	if meta.Repo == "" || meta.Commit == "" {
		return RepoInput{}, &SkippedRepo{Name: cmp.Or(meta.Repo, relDir), Reason: "source.json missing repo or commit"}
	}

	repoRawDir := filepath.Join(rawDir, relDir)
	entries, err := os.ReadDir(repoRawDir)
	if err != nil {
		return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("no raw artifacts for commit %s", meta.Commit)}
	}
	var scipPaths, hashPaths []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, meta.Commit) {
			continue
		}
		full := filepath.Join(repoRawDir, name)
		switch {
		case strings.HasSuffix(name, ".scip.zst"), strings.HasSuffix(name, ".scip"):
			scipPaths = append(scipPaths, full)
		case strings.HasSuffix(name, ".hashes.json.zst"), strings.HasSuffix(name, ".hashes.json"):
			hashPaths = append(hashPaths, full)
		}
	}
	if len(scipPaths) == 0 {
		return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("no matching .scip artifact for commit %s", meta.Commit)}
	}
	slices.Sort(scipPaths)
	slices.Sort(hashPaths)
	return RepoInput{
		Name:          meta.Repo,
		CommitSHA:     meta.Commit,
		DefaultBranch: meta.DefaultBranch,
		IndexedAt:     meta.FetchedAt,
		GitHubRepoID:  meta.GitHubRepoID,
		Languages:     meta.Languages,
		SCIPPaths:     scipPaths,
		HashesPaths:   hashPaths,
	}, nil
}

func publishCurrent(outDir string, next CurrentManifest) error {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return fmt.Errorf("scip: create outDir: %w", err)
	}
	currentPath := filepath.Join(outDir, "CURRENT.json")
	if existing, err := readCurrentManifest(currentPath); err == nil {
		if existing.StartedAt.After(next.StartedAt) {
			return fmt.Errorf("%w: existing=%s candidate=%s",
				ErrStaleSnapshot, existing.StartedAt.Format(time.RFC3339Nano), next.StartedAt.Format(time.RFC3339Nano))
		}
		if existing.StartedAt.Equal(next.StartedAt) {
			next.StartedAt = existing.StartedAt.Add(time.Nanosecond)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("scip: read existing CURRENT.json: %w", err)
	}

	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("scip: marshal CURRENT.json: %w", err)
	}
	raw = append(raw, '\n')

	tmp := filepath.Join(outDir, ".CURRENT.json.tmp-"+randomHex(4))
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("scip: write temp CURRENT.json: %w", err)
	}
	if err := os.Rename(tmp, currentPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("scip: atomic publish CURRENT.json: %w", err)
	}
	return nil
}

func readCurrentManifest(manifestPath string) (CurrentManifest, error) {
	data, err := os.ReadFile(manifestPath) //nolint:gosec // manifestPath is derived from configured store directory
	if err != nil {
		return CurrentManifest{}, err
	}
	var m CurrentManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return CurrentManifest{}, fmt.Errorf("parse CURRENT.json: %w", err)
	}
	return m, nil
}

func gcSnapshots(outDir, activeID string, now time.Time) error {
	snapsDir := filepath.Join(outDir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if err != nil {
		return err
	}
	type candidate struct {
		name    string
		modTime time.Time
	}
	var all []candidate
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		all = append(all, candidate{name: e.Name(), modTime: info.ModTime()})
	}
	slices.SortFunc(all, func(a, b candidate) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return cmp.Compare(b.name, a.name)
	})

	cutoff := now.Add(-retainSnapshotAge)
	for i, c := range all {
		if c.name == activeID || i < retainSnapshots || c.modTime.After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(snapsDir, c.name))
	}
	return nil
}

func newSnapshotID(ts time.Time) string {
	return ts.UTC().Format("20060102T150405.000000000Z") + "-" + randomHex(4)
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func uint64ToSQLInt64(v uint64) int64 {
	return int64(v) //nolint:gosec // intentional bit-preserving two's complement conversion for SQLite 64-bit INTEGER
}

func sqlInt64ToUint64(v int64) uint64 {
	return uint64(v) //nolint:gosec // intentional bit-preserving inverse of uint64ToSQLInt64
}
