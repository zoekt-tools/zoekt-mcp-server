package scip

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	scippb "github.com/scip-code/scip/bindings/go/scip"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

// View restricts all SCIP queries to a single caller index.Scope, enforcing
// Scope.ContainsAt both before querying and before returning any row.
type View struct {
	store *Store
	scope index.Scope
}

// Document holds a decompressed official scip.Document protobuf together with
// its repository metadata and normalized file content hash.
type Document struct {
	Repo        RepoInfo
	Path        string
	Language    string
	ContentHash uint64
	Proto       *scippb.Document
}

// Range is a 0-based [Start, End) source range.
type Range struct {
	StartLine int32
	StartCol  int32
	EndLine   int32
	EndCol    int32
}

// SymbolDoc holds hover documentation attached to a symbol from a permitted
// repository.
type SymbolDoc struct {
	DisplayName   string
	Kind          scippb.SymbolInformation_Kind
	Signature     string
	Documentation string
	Repo          string
}

// Definition is a single symbol definition occurrence in a permitted
// repository.
type Definition struct {
	Repo           RepoInfo
	Path           string
	Range          Range
	Roles          int32
	EnclosingStart int32 // -1 when absent.
	EnclosingEnd   int32 // -1 when absent.
	Symbol         string
	Version        string
	Doc            *SymbolDoc
}

// DefinitionResult holds the resolved definitions and version-fallback status.
type DefinitionResult struct {
	Definitions     []Definition
	VersionFallback bool
	Truncated       bool
	// ExternalDoc is populated when Definitions is empty and the caller's own
	// permitted repository recorded hover documentation for the symbol.
	ExternalDoc *SymbolDoc
}

// Reference is a single non-definition symbol reference in a permitted
// repository.
type Reference struct {
	Repo            RepoInfo
	Path            string
	Range           Range
	Roles           int32
	Symbol          string
	Version         string
	ExactVersion    bool
	ViaRelationship bool
}

const maxRelatedNormKeys = 64

type locKey struct {
	repoID    int64
	path      string
	startLine int32
	startCol  int32
}

// ReferenceResult holds resolved references and whether more permitted
// references existed past the requested limit.
type ReferenceResult struct {
	References []Reference
	Truncated  bool
}

func (r RepoInfo) clone() RepoInfo {
	r.Languages = slices.Clone(r.Languages)
	return r
}

func (v *View) permitted(r RepoInfo) bool {
	return v.scope.ContainsAt(r.Name, r.IndexedAt, r.GitHubRepoID)
}

// Repos returns all repositories in the active snapshot permitted by the
// view's scope.
func (v *View) Repos(ctx context.Context) (map[string]RepoInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := v.store.acquire()
	if snap == nil {
		return nil, ErrUnavailable
	}
	defer snap.release()

	out := make(map[string]RepoInfo, len(snap.repos))
	for name, r := range snap.repos {
		if v.permitted(r) {
			out[name] = r.clone()
		}
	}
	return out, nil
}

// Document loads and decompresses the official scip.Document for (repo, path).
// It returns ErrOutOfScope when repo exists in the snapshot but fails
// Scope.ContainsAt, and ErrNotFound when the repository or document is absent.
func (v *View) Document(ctx context.Context, repo, path string) (*Document, error) {
	snap := v.store.acquire()
	if snap == nil {
		return nil, ErrUnavailable
	}
	defer snap.release()
	return v.loadDocument(ctx, snap, repo, path)
}

func (v *View) loadDocument(ctx context.Context, snap *snapshot, repo, path string) (*Document, error) {
	r, ok := snap.repos[repo]
	if !ok {
		return nil, ErrNotFound
	}
	if !v.permitted(r) {
		return nil, ErrOutOfScope
	}

	var lang string
	var hashBlob []byte
	var blob []byte
	err := snap.db.QueryRowContext(ctx,
		`SELECT language, content_hash, doc_proto FROM documents WHERE repo_id = ? AND path = ?`,
		r.RepoID, path,
	).Scan(&lang, &hashBlob, &blob)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("scip: query document: %w", err)
	}

	docProto, err := decodeDocumentProto(blob)
	if err != nil {
		return nil, err
	}
	return &Document{
		Repo:        r.clone(),
		Path:        path,
		Language:    lang,
		ContentHash: decodeContentHash(hashBlob),
		Proto:       docProto,
	}, nil
}

// Definitions resolves definitions for rawSymbol originating from (repo, path).
// Local symbols resolve exclusively within the same document. Global symbols
// try exact symbol match first and fall back to norm_key only when zero
// permitted definitions exist.
func (v *View) Definitions(ctx context.Context, repo, path, rawSymbol string, limit int) (*DefinitionResult, error) {
	snap := v.store.acquire()
	if snap == nil {
		return nil, ErrUnavailable
	}
	defer snap.release()

	if r, ok := snap.repos[repo]; ok && !v.permitted(r) {
		return nil, ErrOutOfScope
	}

	if scippb.IsLocalSymbol(rawSymbol) {
		return v.localDefinitions(ctx, snap, repo, path, rawSymbol, limit)
	}

	canonical, normKey, _, _ := CanonicalizeSymbol(rawSymbol, repo)
	callerRepo, hasCaller := snap.repos[repo]
	callerPermitted := hasCaller && v.permitted(callerRepo)
	var callerRepoID int64
	if callerPermitted {
		callerRepoID = callerRepo.RepoID
	}

	defs, err := v.queryDefinitions(ctx, snap, false, canonical, limit)
	if err != nil {
		return nil, err
	}

	res := &DefinitionResult{Definitions: defs}
	if len(res.Definitions) == 0 && normKey != "" {
		fallbackDefs, err := v.queryDefinitions(ctx, snap, true, normKey, limit)
		if err != nil {
			return nil, err
		}
		if len(fallbackDefs) > 0 {
			res.Definitions = fallbackDefs
			res.VersionFallback = true
		}
	}

	if len(res.Definitions) == 0 && snap.hasRelationships && normKey != "" {
		relDefs, truncated, err := v.queryRelatedDefinitions(ctx, snap, queryForwardRelNormKeys, normKey, RelDefinition, limit)
		if err != nil {
			return nil, err
		}
		res.Definitions = relDefs
		res.Truncated = truncated
	}

	if len(res.Definitions) > 0 {
		if err := v.attachSymbolDocs(ctx, snap, res.Definitions, callerRepoID); err != nil {
			return nil, err
		}
	}

	if len(res.Definitions) == 0 && callerPermitted {
		extDoc, err := v.lookupCallerExternalDoc(ctx, snap, canonical, normKey, callerRepo)
		if err != nil {
			return nil, err
		}
		res.ExternalDoc = extDoc
	}
	return res, nil
}

// Implementations resolves definitions of symbols that declare an
// is_implementation relationship targeting rawSymbol across permitted
// repositories. Local symbols and v1 snapshots return an empty result.
func (v *View) Implementations(ctx context.Context, repo, rawSymbol string, limit int) (*DefinitionResult, error) {
	snap := v.store.acquire()
	if snap == nil {
		return nil, ErrUnavailable
	}
	defer snap.release()

	if r, ok := snap.repos[repo]; ok && !v.permitted(r) {
		return nil, ErrOutOfScope
	}
	if !snap.hasRelationships || scippb.IsLocalSymbol(rawSymbol) {
		return &DefinitionResult{}, nil
	}

	_, normKey, _, isLocal := CanonicalizeSymbol(rawSymbol, repo)
	if isLocal || normKey == "" {
		return &DefinitionResult{}, nil
	}

	var callerRepoID int64
	if callerRepo, ok := snap.repos[repo]; ok && v.permitted(callerRepo) {
		callerRepoID = callerRepo.RepoID
	}

	defs, truncated, err := v.queryRelatedDefinitions(ctx, snap, queryReverseRelNormKeys, normKey, RelImplementation, limit)
	if err != nil {
		return nil, err
	}
	if len(defs) > 0 {
		if err := v.attachSymbolDocs(ctx, snap, defs, callerRepoID); err != nil {
			return nil, err
		}
	}
	return &DefinitionResult{
		Definitions: defs,
		Truncated:   truncated,
	}, nil
}

func (v *View) attachSymbolDocs(ctx context.Context, snap *snapshot, defs []Definition, callerRepoID int64) error {
	type docCacheKey struct {
		symbol string
		repoID int64
	}
	docCache := make(map[docCacheKey]*SymbolDoc, len(defs))
	for i := range defs {
		key := docCacheKey{
			symbol: defs[i].Symbol,
			repoID: defs[i].Repo.RepoID,
		}
		doc, ok := docCache[key]
		if !ok {
			var err error
			doc, err = v.lookupSymbolDoc(ctx, snap, key.symbol, key.repoID, callerRepoID)
			if err != nil {
				return err
			}
			docCache[key] = doc
		}
		defs[i].Doc = doc
	}
	return nil
}

func (v *View) localDefinitions(ctx context.Context, snap *snapshot, repo, path, rawSymbol string, limit int) (*DefinitionResult, error) {
	doc, err := v.loadDocument(ctx, snap, repo, path)
	if err != nil {
		return nil, err
	}
	var symDoc *SymbolDoc
	for _, si := range doc.Proto.GetSymbols() {
		if si.GetSymbol() == rawSymbol {
			symDoc = &SymbolDoc{
				DisplayName:   si.GetDisplayName(),
				Kind:          si.GetKind(),
				Signature:     TruncateUTF8(si.GetSignatureDocumentation().GetText(), maxDocBytes),
				Documentation: TruncateUTF8(strings.Join(si.GetDocumentation(), "\n\n"), maxDocBytes),
				Repo:          doc.Repo.Name,
			}
			break
		}
	}

	var defs []Definition
	for _, occ := range doc.Proto.GetOccurrences() {
		if occ.GetSymbol() != rawSymbol {
			continue
		}
		roles := occ.GetSymbolRoles()
		if roles&int32(scippb.SymbolRole_Definition) == 0 {
			continue
		}
		r, ok := occ.SourceRange()
		if !ok {
			continue
		}
		encStart, encEnd := int32(-1), int32(-1)
		if er, hasEnc := occ.EnclosingSourceRange(); hasEnc {
			encStart = er.Start.Line
			encEnd = er.End.Line
		}
		defs = append(defs, Definition{
			Repo: doc.Repo.clone(),
			Path: doc.Path,
			Range: Range{
				StartLine: r.Start.Line,
				StartCol:  r.Start.Character,
				EndLine:   r.End.Line,
				EndCol:    r.End.Character,
			},
			Roles:          roles,
			EnclosingStart: encStart,
			EnclosingEnd:   encEnd,
			Symbol:         rawSymbol,
			Doc:            symDoc,
		})
	}

	slices.SortFunc(defs, func(a, b Definition) int {
		aFwd := a.Roles&int32(scippb.SymbolRole_ForwardDefinition) != 0
		bFwd := b.Roles&int32(scippb.SymbolRole_ForwardDefinition) != 0
		if aFwd != bFwd {
			if aFwd {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(a.Range.StartLine, b.Range.StartLine); c != 0 {
			return c
		}
		return cmp.Compare(a.Range.StartCol, b.Range.StartCol)
	})
	if limit > 0 && len(defs) > limit {
		defs = defs[:limit]
	}
	return &DefinitionResult{Definitions: defs}, nil
}

const (
	queryDefinitionsBySymbol = `
		SELECT d.repo_id, doc.path, d.start_line, d.start_col, d.end_line, d.end_col,
		       d.roles, d.enclosing_start, d.enclosing_end, s.symbol, s.version
		FROM symbols s
		JOIN definitions d ON d.sym_id = s.sym_id
		JOIN documents doc ON doc.doc_id = d.doc_id
		WHERE s.symbol = ?
		ORDER BY ((d.roles & 64) != 0) ASC, d.repo_id ASC, d.doc_id ASC, d.start_line ASC, d.start_col ASC`

	queryDefinitionsByNormKey = `
		SELECT d.repo_id, doc.path, d.start_line, d.start_col, d.end_line, d.end_col,
		       d.roles, d.enclosing_start, d.enclosing_end, s.symbol, s.version
		FROM symbols s
		JOIN definitions d ON d.sym_id = s.sym_id
		JOIN documents doc ON doc.doc_id = d.doc_id
		WHERE s.norm_key = ?
		ORDER BY ((d.roles & 64) != 0) ASC, d.repo_id ASC, d.doc_id ASC, d.start_line ASC, d.start_col ASC`

	queryRepoSymbolDocBySymbol = `
		SELECT sd.display_name, sd.kind, sd.signature, sd.documentation
		FROM symbols s
		JOIN symbol_docs sd ON sd.sym_id = s.sym_id
		WHERE s.symbol = ? AND sd.repo_id = ?
		LIMIT 1`

	queryRepoSymbolDocByNormKey = `
		SELECT sd.display_name, sd.kind, sd.signature, sd.documentation
		FROM symbols s
		JOIN symbol_docs sd ON sd.sym_id = s.sym_id
		WHERE s.norm_key = ? AND sd.repo_id = ?
		LIMIT 1`

	queryReferencesByNormKey = `
		SELECT r.repo_id, doc.path, r.start_line, r.start_col, r.end_col, r.roles, s.symbol, s.version
		FROM symbols s
		JOIN references_index r ON r.sym_id = s.sym_id
		JOIN documents doc ON doc.doc_id = r.doc_id
		WHERE s.norm_key = ?
		ORDER BY (s.symbol != ?) ASC, r.repo_id ASC, r.doc_id ASC, r.start_line ASC, r.start_col ASC`

	queryReferencesBySymbol = `
		SELECT r.repo_id, doc.path, r.start_line, r.start_col, r.end_col, r.roles, s.symbol, s.version
		FROM symbols s
		JOIN references_index r ON r.sym_id = s.sym_id
		JOIN documents doc ON doc.doc_id = r.doc_id
		WHERE s.symbol = ?
		ORDER BY (s.symbol != ?) ASC, r.repo_id ASC, r.doc_id ASC, r.start_line ASC, r.start_col ASC`

	queryForwardRelNormKeys = `
		SELECT sr.repo_id, dst.norm_key
		FROM symbols src
		JOIN symbol_relationships sr ON sr.src_sym_id = src.sym_id
		JOIN symbols dst ON dst.sym_id = sr.dst_sym_id
		WHERE src.norm_key = ? AND (sr.flags & ?) != 0`

	queryReverseRelNormKeys = `
		SELECT sr.repo_id, src.norm_key
		FROM symbols dst
		JOIN symbol_relationships sr ON sr.dst_sym_id = dst.sym_id
		JOIN symbols src ON src.sym_id = sr.src_sym_id
		WHERE dst.norm_key = ? AND (sr.flags & ?) != 0`
)

func (v *View) collectRelNormKeys(ctx context.Context, snap *snapshot, query, startNormKey string, mask RelationshipFlags, dst map[string]struct{}) error {
	rows, err := snap.db.QueryContext(ctx, query, startNormKey, uint8(mask))
	if err != nil {
		return fmt.Errorf("scip: query symbol_relationships: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var repoID int64
		var relatedNormKey string
		if err := rows.Scan(&repoID, &relatedNormKey); err != nil {
			return fmt.Errorf("scip: scan symbol_relationship: %w", err)
		}
		if relatedNormKey == "" || relatedNormKey == startNormKey {
			continue
		}
		r, ok := snap.byID[repoID]
		if !ok || !v.permitted(r) {
			continue
		}
		dst[relatedNormKey] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("scip: iterate symbol_relationships: %w", err)
	}
	return nil
}

func sortedCappedKeys(m map[string]struct{}, maxKeys int) ([]string, bool) {
	if len(m) == 0 {
		return nil, false
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if maxKeys > 0 && len(keys) > maxKeys {
		return keys[:maxKeys], true
	}
	return keys, false
}

func compareDefinitions(a, b Definition) int {
	aFwd := a.Roles&int32(scippb.SymbolRole_ForwardDefinition) != 0
	bFwd := b.Roles&int32(scippb.SymbolRole_ForwardDefinition) != 0
	if aFwd != bFwd {
		if aFwd {
			return 1
		}
		return -1
	}
	if c := cmp.Compare(a.Repo.RepoID, b.Repo.RepoID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Path, b.Path); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Range.StartLine, b.Range.StartLine); c != 0 {
		return c
	}
	return cmp.Compare(a.Range.StartCol, b.Range.StartCol)
}

func (v *View) queryRelatedDefinitions(ctx context.Context, snap *snapshot, relQuery, startNormKey string, mask RelationshipFlags, limit int) ([]Definition, bool, error) {
	relSet := make(map[string]struct{})
	if err := v.collectRelNormKeys(ctx, snap, relQuery, startNormKey, mask, relSet); err != nil {
		return nil, false, err
	}
	relKeys, capped := sortedCappedKeys(relSet, maxRelatedNormKeys)
	if len(relKeys) == 0 {
		return nil, false, nil
	}

	perKeyLimit := 0
	if limit > 0 {
		perKeyLimit = limit + 1
	}
	seen := make(map[locKey]struct{})
	var defs []Definition
	for _, rk := range relKeys {
		found, err := v.queryDefinitions(ctx, snap, true, rk, perKeyLimit)
		if err != nil {
			return nil, false, err
		}
		for _, d := range found {
			lk := locKey{
				repoID:    d.Repo.RepoID,
				path:      d.Path,
				startLine: d.Range.StartLine,
				startCol:  d.Range.StartCol,
			}
			if _, dup := seen[lk]; dup {
				continue
			}
			seen[lk] = struct{}{}
			defs = append(defs, d)
		}
	}
	slices.SortFunc(defs, compareDefinitions)
	truncated := capped
	if limit > 0 && len(defs) > limit {
		defs = defs[:limit]
		truncated = true
	}
	return defs, truncated, nil
}

func (v *View) queryDefinitions(ctx context.Context, snap *snapshot, byNormKey bool, key string, limit int) ([]Definition, error) {
	query := queryDefinitionsBySymbol
	if byNormKey {
		query = queryDefinitionsByNormKey
	}

	rows, err := snap.db.QueryContext(ctx, query, key)
	if err != nil {
		return nil, fmt.Errorf("scip: query definitions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var defs []Definition
	if limit > 0 {
		defs = make([]Definition, 0, min(limit, 64))
	}
	for rows.Next() {
		var repoID int64
		var def Definition
		if err := rows.Scan(
			&repoID, &def.Path,
			&def.Range.StartLine, &def.Range.StartCol, &def.Range.EndLine, &def.Range.EndCol,
			&def.Roles, &def.EnclosingStart, &def.EnclosingEnd,
			&def.Symbol, &def.Version,
		); err != nil {
			return nil, fmt.Errorf("scip: scan definition: %w", err)
		}
		r, ok := snap.byID[repoID]
		if !ok || !v.permitted(r) {
			continue
		}
		def.Repo = r.clone()
		defs = append(defs, def)
		if limit > 0 && len(defs) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scip: iterate definitions: %w", err)
	}
	return defs, nil
}

func (v *View) lookupSymbolDoc(ctx context.Context, snap *snapshot, canonicalSymbol string, defRepoID, callerRepoID int64) (*SymbolDoc, error) {
	rows, err := snap.db.QueryContext(ctx,
		`SELECT sd.repo_id, sd.display_name, sd.kind, sd.signature, sd.documentation
		 FROM symbols s
		 JOIN symbol_docs sd ON sd.sym_id = s.sym_id
		 WHERE s.symbol = ?`,
		canonicalSymbol,
	)
	if err != nil {
		return nil, fmt.Errorf("scip: query symbol_docs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var fallback *SymbolDoc
	var callerFallback *SymbolDoc
	for rows.Next() {
		var repoID int64
		var kind int32
		var doc SymbolDoc
		if err := rows.Scan(&repoID, &doc.DisplayName, &kind, &doc.Signature, &doc.Documentation); err != nil {
			return nil, fmt.Errorf("scip: scan symbol_doc: %w", err)
		}
		r, ok := snap.byID[repoID]
		if !ok || !v.permitted(r) {
			continue
		}
		doc.Kind = scippb.SymbolInformation_Kind(kind)
		doc.Repo = r.Name
		if repoID == defRepoID {
			return &doc, nil
		}
		if callerRepoID != 0 && repoID == callerRepoID {
			callerFallback = new(doc)
		} else if fallback == nil {
			fallback = new(doc)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scip: iterate symbol_docs: %w", err)
	}
	if callerFallback != nil {
		return callerFallback, nil
	}
	return fallback, nil
}

func (v *View) lookupCallerExternalDoc(ctx context.Context, snap *snapshot, canonical, normKey string, callerRepo RepoInfo) (*SymbolDoc, error) {
	if doc, err := queryRepoSymbolDoc(ctx, snap, queryRepoSymbolDocBySymbol, canonical, callerRepo); err != nil || doc != nil {
		return doc, err
	}
	if normKey != "" && normKey != canonical {
		return queryRepoSymbolDoc(ctx, snap, queryRepoSymbolDocByNormKey, normKey, callerRepo)
	}
	return nil, nil
}

func queryRepoSymbolDoc(ctx context.Context, snap *snapshot, query, key string, repo RepoInfo) (*SymbolDoc, error) {
	var kind int32
	var doc SymbolDoc
	err := snap.db.QueryRowContext(ctx, query, key, repo.RepoID).Scan(
		&doc.DisplayName, &kind, &doc.Signature, &doc.Documentation,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scip: query external symbol_doc: %w", err)
	}
	doc.Kind = scippb.SymbolInformation_Kind(kind)
	doc.Repo = repo.Name
	return &doc, nil
}

// References finds non-definition references to rawSymbol across permitted
// repositories. Local symbols resolve strictly inside (repo, path). Global
// symbols query by norm_key to include callers pinned to other versions and
// mark ExactVersion on each hit. Out-of-scope rows are filtered before limit
// accounting so Truncated reflects only permitted references.
func (v *View) References(ctx context.Context, repo, path, rawSymbol string, limit int) (*ReferenceResult, error) {
	snap := v.store.acquire()
	if snap == nil {
		return nil, ErrUnavailable
	}
	defer snap.release()

	if r, ok := snap.repos[repo]; ok && !v.permitted(r) {
		return nil, ErrOutOfScope
	}

	if scippb.IsLocalSymbol(rawSymbol) {
		return v.localReferences(ctx, snap, repo, path, rawSymbol, limit)
	}

	canonical, normKey, _, _ := CanonicalizeSymbol(rawSymbol, repo)
	query := queryReferencesByNormKey
	key := normKey
	if key == "" {
		query = queryReferencesBySymbol
		key = canonical
	}

	rows, err := snap.db.QueryContext(ctx, query, key, canonical)
	if err != nil {
		return nil, fmt.Errorf("scip: query references: %w", err)
	}
	defer func() { _ = rows.Close() }()

	res := &ReferenceResult{}
	if limit > 0 {
		res.References = make([]Reference, 0, min(limit, 64))
	}
	seen := make(map[locKey]struct{})
	for rows.Next() {
		var repoID int64
		var ref Reference
		if err := rows.Scan(
			&repoID, &ref.Path,
			&ref.Range.StartLine, &ref.Range.StartCol, &ref.Range.EndCol,
			&ref.Roles, &ref.Symbol, &ref.Version,
		); err != nil {
			return nil, fmt.Errorf("scip: scan reference: %w", err)
		}
		ref.Range.EndLine = ref.Range.StartLine
		r, ok := snap.byID[repoID]
		if !ok || !v.permitted(r) {
			continue
		}
		lk := locKey{
			repoID:    repoID,
			path:      ref.Path,
			startLine: ref.Range.StartLine,
			startCol:  ref.Range.StartCol,
		}
		if _, dup := seen[lk]; dup {
			continue
		}
		if limit > 0 && len(res.References) >= limit {
			res.Truncated = true
			break
		}
		seen[lk] = struct{}{}
		ref.Repo = r.clone()
		ref.ExactVersion = ref.Symbol == canonical
		res.References = append(res.References, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scip: iterate references: %w", err)
	}

	if !res.Truncated && snap.hasRelationships && normKey != "" {
		if err := v.appendRelatedReferences(ctx, snap, normKey, canonical, limit, seen, res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (v *View) appendRelatedReferences(ctx context.Context, snap *snapshot, startNormKey, canonical string, limit int, seen map[locKey]struct{}, res *ReferenceResult) error {
	relSet := make(map[string]struct{})
	if err := v.collectRelNormKeys(ctx, snap, queryForwardRelNormKeys, startNormKey, RelReference, relSet); err != nil {
		return err
	}
	if err := v.collectRelNormKeys(ctx, snap, queryReverseRelNormKeys, startNormKey, RelReference, relSet); err != nil {
		return err
	}
	relKeys, capped := sortedCappedKeys(relSet, maxRelatedNormKeys)
	if capped {
		res.Truncated = true
	}
	for _, rk := range relKeys {
		rows, err := snap.db.QueryContext(ctx, queryReferencesByNormKey, rk, canonical)
		if err != nil {
			return fmt.Errorf("scip: query related references: %w", err)
		}
		for rows.Next() {
			var repoID int64
			var ref Reference
			if err := rows.Scan(
				&repoID, &ref.Path,
				&ref.Range.StartLine, &ref.Range.StartCol, &ref.Range.EndCol,
				&ref.Roles, &ref.Symbol, &ref.Version,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scip: scan related reference: %w", err)
			}
			ref.Range.EndLine = ref.Range.StartLine
			r, ok := snap.byID[repoID]
			if !ok || !v.permitted(r) {
				continue
			}
			lk := locKey{
				repoID:    repoID,
				path:      ref.Path,
				startLine: ref.Range.StartLine,
				startCol:  ref.Range.StartCol,
			}
			if _, dup := seen[lk]; dup {
				continue
			}
			if limit > 0 && len(res.References) >= limit {
				res.Truncated = true
				_ = rows.Close()
				return nil
			}
			seen[lk] = struct{}{}
			ref.Repo = r.clone()
			ref.ExactVersion = false
			ref.ViaRelationship = true
			res.References = append(res.References, ref)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scip: iterate related references: %w", err)
		}
		_ = rows.Close()
	}
	return nil
}

func (v *View) localReferences(ctx context.Context, snap *snapshot, repo, path, rawSymbol string, limit int) (*ReferenceResult, error) {
	doc, err := v.loadDocument(ctx, snap, repo, path)
	if err != nil {
		return nil, err
	}

	var refs []Reference
	for _, occ := range doc.Proto.GetOccurrences() {
		if occ.GetSymbol() != rawSymbol {
			continue
		}
		roles := occ.GetSymbolRoles()
		if roles&int32(scippb.SymbolRole_Definition) != 0 {
			continue
		}
		r, ok := occ.SourceRange()
		if !ok {
			continue
		}
		refs = append(refs, Reference{
			Repo: doc.Repo.clone(),
			Path: doc.Path,
			Range: Range{
				StartLine: r.Start.Line,
				StartCol:  r.Start.Character,
				EndLine:   r.End.Line,
				EndCol:    r.End.Character,
			},
			Roles:        roles,
			Symbol:       rawSymbol,
			ExactVersion: true,
		})
	}

	slices.SortFunc(refs, func(a, b Reference) int {
		if c := cmp.Compare(a.Range.StartLine, b.Range.StartLine); c != 0 {
			return c
		}
		return cmp.Compare(a.Range.StartCol, b.Range.StartCol)
	})

	res := &ReferenceResult{References: refs}
	if limit > 0 && len(refs) > limit {
		res.References = refs[:limit]
		res.Truncated = true
	}
	return res, nil
}
