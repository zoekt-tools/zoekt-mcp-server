// Package githistory queries immutable bare Git repositories published in a
// read-only snapshot directory.
package githistory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

// Query errors that callers can translate into MCP responses.
var (
	ErrUnavailable = errors.New("git history is unavailable")
	ErrNotFound    = errors.New("git history repository or file not found")
	ErrRevision    = errors.New("unknown, ambiguous, or invalid Git revision")
	ErrPath        = errors.New("invalid repository-relative path")
	ErrTooLarge    = errors.New("git data exceeds the work limit")
	ErrCursor      = errors.New("invalid or expired comparison cursor")
)

const (
	maxManifestBytes = 2 << 20
	maxSnapshotBytes = 256 << 20
	maxStale         = 10 * time.Minute
	bareConfig       = "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"
)

var (
	repoPattern       = regexp.MustCompile(`^github\.com/[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	idPattern         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,79}$`)
	oidPattern        = regexp.MustCompile(`^[a-f0-9]{40}$`)
	refsDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	shortOIDPattern   = regexp.MustCompile(`^[a-fA-F0-9]{7,40}$`)
)

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	ID            string       `json:"id"`
	Repos         []repoRecord `json:"repos"`
}

type repoRecord struct {
	Name          string           `json:"name"`
	GitHubRepoID  int64            `json:"githubRepoID"`
	IndexedAt     time.Time        `json:"indexedAt"`
	DefaultBranch string           `json:"defaultBranch"`
	Commit        string           `json:"commit"`
	SnapshotID    string           `json:"snapshotID"`
	PackOID       string           `json:"packOID"`
	Files         map[string]int64 `json:"files"`
	RefsDigest    string           `json:"refsDigest,omitempty"`
}

func (r repoRecord) location() string {
	return filepath.Join("repos", strconv.FormatInt(r.GitHubRepoID, 10), r.SnapshotID+".git")
}

func (r repoRecord) validate() error {
	pack := "objects/pack/pack-" + r.PackOID
	files := []string{"HEAD", "config", "packed-refs", "objects/info/commit-graph", pack + ".pack", pack + ".idx"}
	if len(r.Name) > 255 || !repoPattern.MatchString(r.Name) ||
		strings.HasSuffix(r.Name, "/.") || strings.HasSuffix(r.Name, "/..") ||
		r.GitHubRepoID <= 0 || r.IndexedAt.IsZero() || !validRef("refs/heads/"+r.DefaultBranch) ||
		!oidPattern.MatchString(r.Commit) || !oidPattern.MatchString(r.PackOID) ||
		!idPattern.MatchString(r.SnapshotID) || (r.RefsDigest != "" && !refsDigestPattern.MatchString(r.RefsDigest)) || len(r.Files) != len(files) {
		return errors.New("invalid repository metadata")
	}
	var total int64
	for _, name := range files {
		size := r.Files[name]
		if size <= 0 || size > maxSnapshotBytes {
			return fmt.Errorf("invalid size for %s", name)
		}
		total += size
	}
	if total > maxSnapshotBytes || r.Files["config"] != int64(len(bareConfig)) ||
		r.Files["HEAD"] != int64(len(r.headFile())) {
		return errors.New("invalid snapshot size")
	}
	return nil
}

func (r repoRecord) headFile() string { return "ref: refs/heads/" + r.DefaultBranch + "\n" }

type catalog struct {
	id      string
	repos   map[string]repoRecord
	checked time.Time
}

// Store retains the last verified catalog while polling for a new one.
type Store struct {
	root        *os.Root
	git         string
	poll        time.Duration
	log         *slog.Logger
	active      atomic.Pointer[catalog]
	slots       chan struct{}
	layoutSlots chan struct{}
}

// OpenDir opens a read-only snapshot directory and loads its catalog if present.
func OpenDir(path string, poll time.Duration, log *slog.Logger) (*Store, error) {
	if path == "" || poll < 0 || poll > maxStale/2 {
		return nil, errors.New("git history requires a directory and a poll interval no greater than 5m")
	}
	if poll == 0 {
		poll = time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git history: %w", err)
	}
	git, err = filepath.Abs(git)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("git history path must be a directory")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	s := &Store{root: root, git: git, poll: poll, log: log, slots: make(chan struct{}, 2), layoutSlots: make(chan struct{}, 2)}
	if err := s.reload(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(err, root.Close())
	}
	return s, nil
}

// Close releases the directory handle after callers and Run have stopped.
func (s *Store) Close() error { return s.root.Close() }

// Run polls CURRENT.json until the context ends.
func (s *Store) Run(ctx context.Context) {
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.reload(); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.log.Warn("Git history catalog reload failed", "error", err)
			}
		}
	}
}

func (s *Store) reload() error {
	data, err := readRegular(s.root, "CURRENT.json", maxManifestBytes)
	if err != nil {
		return err
	}
	var m manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return fmt.Errorf("git history CURRENT.json: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) || m.SchemaVersion != 1 ||
		!idPattern.MatchString(m.ID) || m.Repos == nil || len(m.Repos) > 500 {
		return errors.New("invalid Git history catalog")
	}
	repos := make(map[string]repoRecord, len(m.Repos))
	ids := make(map[int64]bool, len(m.Repos))
	for _, r := range m.Repos {
		if err := r.validate(); err != nil {
			return fmt.Errorf("git history repo %q: %w", r.Name, err)
		}
		if _, found := repos[r.Name]; found || ids[r.GitHubRepoID] {
			return errors.New("duplicate Git history repository")
		}
		repos[r.Name] = r
		ids[r.GitHubRepoID] = true
	}
	now := time.Now()
	if prev := s.active.Load(); prev == nil || prev.id != m.ID {
		s.log.Info("Git history catalog loaded", "id", m.ID, "repos", len(repos))
	}
	s.active.Store(&catalog{id: m.ID, repos: repos, checked: now})
	return nil
}

// View pins one catalog and applies the caller's repository scope.
type View struct {
	store   *Store
	catalog *catalog
	scope   index.Scope
}

// View pins the latest usable catalog to the supplied scope.
func (s *Store) View(scope index.Scope) *View {
	c := s.active.Load()
	if c != nil && time.Since(c.checked) > maxStale {
		c = nil
	}
	return &View{store: s, catalog: c, scope: scope}
}

// Open checks access before inspecting the repository on disk.
func (v *View) Open(ctx context.Context, name string) (*Repository, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !v.scope.Contains(name) {
		return nil, ErrNotFound
	}
	if v.catalog == nil {
		return nil, ErrUnavailable
	}
	r, ok := v.catalog.repos[name]
	if !ok || !v.scope.ContainsAt(name, r.IndexedAt, r.GitHubRepoID) {
		return nil, ErrNotFound
	}
	if err := v.store.inspectLayout(ctx, r); err != nil {
		return nil, err
	}
	return &Repository{store: v.store, record: r, dir: filepath.Join(v.store.root.Name(), r.location())}, nil
}

// A mounted filesystem operation can remain blocked after the caller's
// deadline. Keep those operations on a bounded number of workers.
func (s *Store) inspectLayout(ctx context.Context, r repoRecord) error {
	select {
	case s.layoutSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-s.layoutSlots }()
		done <- s.checkLayout(ctx, r)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) checkLayout(ctx context.Context, r repoRecord) error {
	rel := r.location()
	for _, dir := range []string{"repos", filepath.Dir(rel), rel} {
		info, err := s.root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return ErrUnavailable
		}
	}
	root, err := s.root.OpenRoot(rel)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = root.Close() }()

	dirs := map[string]bool{".": true, "refs": true, "objects": true, "objects/pack": true, "objects/info": true}
	seen := 0
	for dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := root.Open(dir)
		if err != nil {
			return ErrUnavailable
		}
		entries, err := f.ReadDir(9)
		_ = f.Close()
		if err != nil && !errors.Is(err, io.EOF) || len(entries) == 9 {
			return ErrUnavailable
		}
		for _, entry := range entries {
			path := filepath.ToSlash(filepath.Join(dir, entry.Name()))
			if dirs[path] && entry.IsDir() {
				continue
			}
			size, ok := r.Files[path]
			if !ok || !entry.Type().IsRegular() {
				return ErrUnavailable
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() != size {
				return ErrUnavailable
			}
			seen++
		}
	}
	if seen != len(r.Files) {
		return ErrUnavailable
	}
	for path, want := range map[string]string{"config": bareConfig, "HEAD": r.headFile()} {
		data, err := readRegular(root, path, int64(len(want)))
		if err != nil || string(data) != want {
			return ErrUnavailable
		}
	}
	return nil
}

func readRegular(root *os.Root, path string, maxBytes int64) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, ErrTooLarge
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, ErrTooLarge
	}
	return data, err
}
