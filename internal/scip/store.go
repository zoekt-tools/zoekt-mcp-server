package scip

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go SQLite driver.

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const (
	maxOpenConns    = 4
	connMaxIdleTime = 5 * time.Minute
)

// Options configures a read-only SCIP Store.
type Options struct {
	PollInterval time.Duration // Default 1m (OpenDir only).
	CacheBytes   int           // Default 32 MiB SQLite page cache cap.
	Logger       *slog.Logger
}

// RepoInfo holds trusted per-repository metadata stored in a SCIP snapshot.
type RepoInfo struct {
	RepoID        int64
	Name          string
	CommitSHA     string
	IndexedAt     time.Time
	GitHubRepoID  int64
	DefaultBranch string
	Languages     []string
	ToolInfo      string
	SourceSHA256  string
}

type snapshot struct {
	id               string
	path             string
	db               *sql.DB
	logger           *slog.Logger
	repos            map[string]RepoInfo
	byID             map[int64]RepoInfo
	hasRelationships bool
	refs             atomic.Int64
	isClosed         atomic.Bool
	closeOnce        sync.Once
	closeErr         error
}

func (s *snapshot) release() {
	if s.refs.Add(-1) == 0 && s.isClosed.Load() {
		if err := s.closeDB(); err != nil {
			s.logger.Warn("scip close retired snapshot failed", "snapshot_id", s.id, "error", err)
		}
	}
}

func (s *snapshot) retire() error {
	s.isClosed.Store(true)
	if s.refs.Load() == 0 {
		return s.closeDB()
	}
	return nil
}

func (s *snapshot) closeDB() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// Store serves read-only queries against a pre-compiled SCIP SQLite snapshot
// and optionally hot-reloads new snapshots published via CURRENT.json.
type Store struct {
	dir          string
	pollInterval time.Duration
	cacheBytes   int
	logger       *slog.Logger

	swapMu   sync.Mutex
	active   atomic.Pointer[snapshot]
	isClosed atomic.Bool
}

// OpenDir opens a snapshot directory managed via CURRENT.json. If CURRENT.json
// does not exist yet, OpenDir succeeds with no active snapshot so callers can
// start cleanly and pick up the first published snapshot via Run.
func OpenDir(ctx context.Context, dir string, opts Options) (*Store, error) {
	if dir == "" {
		return nil, errors.New("scip: directory path is required")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("scip: resolve dir: %w", err)
	}
	st := newStore(absDir, opts)
	if err := st.reload(ctx); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return st, nil
}

// OpenFile opens a single immutable SCIP SQLite file directly.
func OpenFile(ctx context.Context, sqlitePath string, opts Options) (*Store, error) {
	if sqlitePath == "" {
		return nil, errors.New("scip: sqlite path is required")
	}
	st := newStore("", opts)
	snap, err := openSnapshot(ctx, sqlitePath, "", st.cacheBytes, st.logger)
	if err != nil {
		return nil, err
	}
	st.active.Store(snap)
	return st, nil
}

func newStore(dir string, opts Options) *Store {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	cacheBytes := opts.CacheBytes
	if cacheBytes <= 0 {
		cacheBytes = defaultCacheBytes
	}
	return &Store{
		dir:          dir,
		pollInterval: poll,
		cacheBytes:   cacheBytes,
		logger:       cmp.Or(opts.Logger, slog.Default()),
	}
}

// View returns a scope-enforced query view over the store.
func (s *Store) View(scope index.Scope) *View {
	return &View{store: s, scope: scope}
}

// SnapshotID returns the active snapshot ID, or "" if none is loaded yet.
func (s *Store) SnapshotID() string {
	snap := s.acquire()
	if snap == nil {
		return ""
	}
	defer snap.release()
	return snap.id
}

// Run polls CURRENT.json at PollInterval and atomically hot-swaps snapshots
// until ctx is canceled. For stores opened with OpenFile, Run blocks until ctx
// is canceled.
func (s *Store) Run(ctx context.Context) {
	if s.dir == "" {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.reload(ctx); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.logger.Warn("scip snapshot reload failed", "error", err)
			}
		}
	}
}

// Close retires the active snapshot. Any in-flight query finishes cleanly before
// its underlying SQLite handle is closed.
func (s *Store) Close() error {
	s.swapMu.Lock()
	s.isClosed.Store(true)
	old := s.active.Swap(nil)
	s.swapMu.Unlock()
	if old == nil {
		return nil
	}
	return old.retire()
}

func (s *Store) acquire() *snapshot {
	for {
		snap := s.active.Load()
		if snap == nil {
			return nil
		}
		snap.refs.Add(1)
		if !snap.isClosed.Load() {
			return snap
		}
		snap.release()
	}
}

func (s *Store) reload(ctx context.Context) error {
	if s.isClosed.Load() {
		return nil
	}

	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return fmt.Errorf("scip: open snapshot dir: %w", err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			s.logger.Warn("scip close snapshot root failed", "dir", s.dir, "error", err)
		}
	}()

	manifest, err := readCurrentManifest(root)
	if err != nil {
		return err
	}
	if manifest.SchemaVersion != SchemaVersion {
		return fmt.Errorf("scip: unsupported CURRENT.json schema_version %q", manifest.SchemaVersion)
	}
	if manifest.SnapshotID == "" {
		return errors.New("scip: CURRENT.json missing snapshot_id")
	}
	if cur := s.active.Load(); cur != nil && cur.id == manifest.SnapshotID {
		return nil
	}

	sqlitePath, err := resolveManifestSQLitePath(root, s.dir, manifest.SQLitePath)
	if err != nil {
		return err
	}

	next, err := openSnapshot(ctx, sqlitePath, manifest.SnapshotID, s.cacheBytes, s.logger)
	if err != nil {
		return err
	}

	s.swapMu.Lock()
	if s.isClosed.Load() {
		s.swapMu.Unlock()
		if err := next.retire(); err != nil {
			s.logger.Warn("scip close retired snapshot failed", "snapshot_id", next.id, "error", err)
		}
		return nil
	}
	old := s.active.Swap(next)
	s.swapMu.Unlock()

	if old != nil {
		if err := old.retire(); err != nil {
			s.logger.Warn("scip close retired snapshot failed", "snapshot_id", old.id, "error", err)
		}
	}
	s.logger.Info("scip snapshot loaded", "snapshot_id", next.id, "repos", len(next.repos))
	return nil
}

func resolveManifestSQLitePath(root *os.Root, dir, manifestPath string) (string, error) {
	if manifestPath == "" {
		return "", errors.New("scip: CURRENT.json missing sqlite_path")
	}
	if filepath.IsAbs(manifestPath) {
		return "", fmt.Errorf("scip: CURRENT.json sqlite_path must be relative: %q", manifestPath)
	}
	cleanRel, err := ValidateRelativePath(filepath.ToSlash(manifestPath))
	if err != nil {
		return "", fmt.Errorf("scip: invalid CURRENT.json sqlite_path: %w", err)
	}
	info, err := root.Stat(cleanRel)
	if err != nil {
		return "", fmt.Errorf("scip: stat CURRENT.json sqlite_path: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("scip: CURRENT.json sqlite_path is a directory: %q", cleanRel)
	}
	return filepath.Join(dir, filepath.FromSlash(cleanRel)), nil
}

func openSnapshot(ctx context.Context, sqlitePath, expectedSnapshotID string, cacheBytes int, logger *slog.Logger) (*snapshot, error) {
	absPath, err := filepath.Abs(sqlitePath)
	if err != nil {
		return nil, fmt.Errorf("scip: resolve sqlite path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, fmt.Errorf("scip: stat sqlite: %w", err)
	}

	cacheKiB := max(cacheBytes/1024/maxOpenConns, 1)
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
		RawQuery: fmt.Sprintf(
			"mode=ro&immutable=1&_pragma=mmap_size(0)&_pragma=cache_size(-%d)",
			cacheKiB,
		),
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("scip: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxIdleTime(connMaxIdleTime)
	db.SetConnMaxLifetime(0)

	ok := false
	defer func() {
		if !ok {
			if err := db.Close(); err != nil {
				logger.Warn("scip close failed snapshot db", "path", absPath, "error", err)
			}
		}
	}()

	var schemaVer string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&schemaVer); err != nil {
		return nil, fmt.Errorf("scip: read schema_version: %w", err)
	}
	if schemaVer != SchemaVersion {
		return nil, fmt.Errorf("scip: unsupported schema_version %q (want %q)", schemaVer, SchemaVersion)
	}

	hasRelationships, err := hasTable(ctx, db, "symbol_relationships")
	if err != nil {
		return nil, err
	}

	snapID := expectedSnapshotID
	if snapID == "" {
		if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'snapshot_id'`).Scan(&snapID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("scip: read snapshot_id: %w", err)
		}
	}

	repos, byID, err := loadRepos(ctx, db)
	if err != nil {
		return nil, err
	}

	ok = true
	return &snapshot{
		id:               snapID,
		path:             absPath,
		db:               db,
		logger:           logger,
		repos:            repos,
		byID:             byID,
		hasRelationships: hasRelationships,
	}, nil
}

func hasTable(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found int
	err := db.QueryRowContext(ctx,
		`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`,
		name,
	).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("scip: check table %s: %w", name, err)
	}
	return true, nil
}

func loadRepos(ctx context.Context, db *sql.DB) (map[string]RepoInfo, map[int64]RepoInfo, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT repo_id, name, commit_sha, indexed_at, github_repo_id, default_branch, languages, tool_info, source_sha256 FROM repos`,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("scip: load repos: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byName := make(map[string]RepoInfo)
	byID := make(map[int64]RepoInfo)
	for rows.Next() {
		var r RepoInfo
		var indexedUnix int64
		var langs string
		if err := rows.Scan(
			&r.RepoID, &r.Name, &r.CommitSHA, &indexedUnix, &r.GitHubRepoID,
			&r.DefaultBranch, &langs, &r.ToolInfo, &r.SourceSHA256,
		); err != nil {
			return nil, nil, fmt.Errorf("scip: scan repo: %w", err)
		}
		if indexedUnix != 0 {
			r.IndexedAt = time.Unix(indexedUnix, 0).UTC()
		}
		if langs != "" {
			r.Languages = strings.Split(langs, ",")
		}
		byName[r.Name] = r
		byID[r.RepoID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("scip: iterate repos: %w", err)
	}
	return byName, byID, nil
}
