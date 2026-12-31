// Package scip compiles SCIP indexes into an immutable SQLite query store and
// serves scope-enforced code navigation queries over it.
package scip

import (
	"errors"
	"time"
)

const (
	// SchemaVersion is the SQLite schema version written to meta['schema_version']
	// and CURRENT.json.
	SchemaVersion = "2"

	maxDecompressedBytes = 512 << 20
	maxManifestBytes     = 1 << 20
	maxDocsPerRepo       = 200_000
	maxDocBytes          = 4096
	defaultCacheBytes    = 32 << 20
	defaultPollInterval  = time.Minute
	retainSnapshots      = 5
	retainSnapshotAge    = 24 * time.Hour
)

// RelationshipFlags is a bitmask encoding SCIP Relationship booleans.
type RelationshipFlags uint8

// RelationshipFlags bit values corresponding to scip.Relationship fields.
const (
	RelReference      RelationshipFlags = 1 << 0
	RelImplementation RelationshipFlags = 1 << 1
	RelTypeDefinition RelationshipFlags = 1 << 2
	RelDefinition     RelationshipFlags = 1 << 3
)

var (
	// ErrNotFound reports that a requested repository or document does not exist
	// in the active SCIP snapshot.
	ErrNotFound = errors.New("scip: not found")

	// ErrOutOfScope reports that a repository exists in the snapshot but is
	// excluded by the caller's index.Scope.
	ErrOutOfScope = errors.New("scip: repository outside caller scope")

	// ErrUnavailable reports that the store has no active snapshot yet (for
	// example before the first CURRENT.json is published).
	ErrUnavailable = errors.New("scip: no active snapshot")

	// ErrDecompressionLimit reports that an input exceeded maxDecompressedBytes.
	ErrDecompressionLimit = errors.New("scip: input exceeds 512 MiB decompression limit")

	// ErrStaleSnapshot reports that CURRENT.json already points to a newer
	// compaction run than the one attempting to publish.
	ErrStaleSnapshot = errors.New("scip: existing CURRENT.json has a newer started_at")
)

const buildPragmas = `
PRAGMA page_size = 16384;
PRAGMA journal_mode = OFF;
PRAGMA synchronous = OFF;
`

const schemaDDL = `
CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE repos (
    repo_id        INTEGER PRIMARY KEY,
    name           TEXT    NOT NULL UNIQUE,
    commit_sha     TEXT    NOT NULL,
    indexed_at     INTEGER NOT NULL,
    github_repo_id INTEGER NOT NULL,
    default_branch TEXT    NOT NULL,
    languages      TEXT    NOT NULL,
    tool_info      TEXT    NOT NULL,
    source_sha256  TEXT    NOT NULL
);

CREATE TABLE documents (
    doc_id       INTEGER PRIMARY KEY,
    repo_id      INTEGER NOT NULL,
    path         TEXT    NOT NULL,
    language     TEXT    NOT NULL,
    content_hash BLOB    NOT NULL,
    doc_proto    BLOB    NOT NULL,
    UNIQUE (repo_id, path)
);

CREATE TABLE symbols (
    sym_id   INTEGER PRIMARY KEY,
    symbol   TEXT NOT NULL UNIQUE,
    norm_key TEXT NOT NULL,
    version  TEXT NOT NULL
);
CREATE INDEX idx_symbols_norm_key ON symbols(norm_key);

CREATE TABLE symbol_docs (
    sym_id        INTEGER NOT NULL,
    repo_id       INTEGER NOT NULL,
    display_name  TEXT    NOT NULL,
    kind          INTEGER NOT NULL,
    signature     TEXT    NOT NULL,
    documentation TEXT    NOT NULL,
    PRIMARY KEY (sym_id, repo_id)
) WITHOUT ROWID;

CREATE TABLE definitions (
    sym_id          INTEGER NOT NULL,
    repo_id         INTEGER NOT NULL,
    doc_id          INTEGER NOT NULL,
    start_line      INTEGER NOT NULL,
    start_col       INTEGER NOT NULL,
    end_line        INTEGER NOT NULL,
    end_col         INTEGER NOT NULL,
    roles           INTEGER NOT NULL,
    enclosing_start INTEGER NOT NULL,
    enclosing_end   INTEGER NOT NULL,
    PRIMARY KEY (sym_id, repo_id, doc_id, start_line, start_col)
) WITHOUT ROWID;

CREATE TABLE references_index (
    sym_id     INTEGER NOT NULL,
    repo_id    INTEGER NOT NULL,
    doc_id     INTEGER NOT NULL,
    start_line INTEGER NOT NULL,
    start_col  INTEGER NOT NULL,
    end_col    INTEGER NOT NULL,
    roles      INTEGER NOT NULL,
    PRIMARY KEY (sym_id, repo_id, doc_id, start_line, start_col)
) WITHOUT ROWID;

CREATE TABLE symbol_relationships (
    src_sym_id INTEGER NOT NULL,
    dst_sym_id INTEGER NOT NULL,
    repo_id    INTEGER NOT NULL,
    flags      INTEGER NOT NULL,
    PRIMARY KEY (src_sym_id, dst_sym_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_symbol_relationships_dst ON symbol_relationships(dst_sym_id, flags);
`
