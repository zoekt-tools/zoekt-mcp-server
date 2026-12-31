package scip

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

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

	gcSnapshots(outDir, snapshotID, time.Now().UTC())
	return report, nil
}

func discoverStagingInputs(stagingDir string) ([]RepoInput, []SkippedRepo, error) {
	srcDir := filepath.Join(stagingDir, "src")
	rawDir := filepath.Join(stagingDir, "raw")

	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return nil, nil, fmt.Errorf("scip: open staging src dir: %w", err)
	}
	defer func() { _ = srcRoot.Close() }()

	var rawRoot *os.Root
	rawRoot, err = os.OpenRoot(rawDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("scip: open staging raw dir: %w", err)
	}
	if rawRoot != nil {
		defer func() { _ = rawRoot.Close() }()
	}

	var inputs []RepoInput
	var skipped []SkippedRepo

	err = fs.WalkDir(srcRoot.FS(), ".", func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || d.Name() != "source.json" {
			return nil
		}
		relDir := path.Dir(relPath)
		if in, sk := loadStagingRepo(srcRoot, rawRoot, rawDir, relPath, relDir); sk != nil {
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

func loadStagingRepo(srcRoot, rawRoot *os.Root, rawDir, sourceJSONRel, relDir string) (RepoInput, *SkippedRepo) {
	f, err := srcRoot.Open(sourceJSONRel)
	if err != nil {
		return RepoInput{}, &SkippedRepo{Name: relDir, Reason: fmt.Sprintf("read source.json: %v", err)}
	}
	data, readErr := readLimited(f, maxManifestBytes)
	_ = f.Close()
	if readErr != nil {
		return RepoInput{}, &SkippedRepo{Name: relDir, Reason: fmt.Sprintf("read source.json: %v", readErr)}
	}

	var meta SourceMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return RepoInput{}, &SkippedRepo{Name: relDir, Reason: fmt.Sprintf("parse source.json: %v", err)}
	}
	if meta.Repo == "" || meta.Commit == "" {
		return RepoInput{}, &SkippedRepo{Name: cmp.Or(meta.Repo, relDir), Reason: "source.json missing repo or commit"}
	}

	if rawRoot == nil {
		return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("no raw artifacts for commit %s", meta.Commit)}
	}
	dirFile, err := rawRoot.Open(relDir)
	if err != nil {
		return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("no raw artifacts for commit %s: %v", meta.Commit, err)}
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("read raw artifacts for commit %s: %v", meta.Commit, err)}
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
		isSCIP := strings.HasSuffix(name, ".scip.zst") || strings.HasSuffix(name, ".scip")
		isHashes := strings.HasSuffix(name, ".hashes.json.zst") || strings.HasSuffix(name, ".hashes.json")
		if !isSCIP && !isHashes {
			continue
		}
		relArt := path.Join(relDir, name)
		info, err := rawRoot.Stat(relArt)
		if err != nil {
			return RepoInput{}, &SkippedRepo{Name: meta.Repo, Reason: fmt.Sprintf("invalid raw artifact %s: %v", name, err)}
		}
		if info.IsDir() {
			continue
		}
		relPath := filepath.FromSlash(relArt)
		if isSCIP {
			scipPaths = append(scipPaths, relPath)
		} else {
			hashPaths = append(hashPaths, relPath)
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
		artifactRoot:  rawDir,
	}, nil
}

func publishCurrent(outDir string, next CurrentManifest) error {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return fmt.Errorf("scip: create outDir: %w", err)
	}
	outRoot, err := os.OpenRoot(outDir)
	if err != nil {
		return fmt.Errorf("scip: open outDir: %w", err)
	}
	existing, err := readCurrentManifest(outRoot)
	_ = outRoot.Close()
	if err == nil {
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

	tmpFile, err := os.CreateTemp(outDir, ".CURRENT.json.*.tmp")
	if err != nil {
		return fmt.Errorf("scip: create temp CURRENT.json: %w", err)
	}
	tmp := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("scip: write temp CURRENT.json: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("scip: sync temp CURRENT.json: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("scip: close temp CURRENT.json: %w", err)
	}
	currentPath := filepath.Join(outDir, "CURRENT.json")
	if err := os.Rename(tmp, currentPath); err != nil {
		return fmt.Errorf("scip: atomic publish CURRENT.json: %w", err)
	}
	cleanup = false
	return nil
}

func readCurrentManifest(root *os.Root) (CurrentManifest, error) {
	f, err := root.Open("CURRENT.json")
	if err != nil {
		return CurrentManifest{}, fmt.Errorf("scip: open CURRENT.json: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := readLimited(f, maxManifestBytes)
	if err != nil {
		return CurrentManifest{}, fmt.Errorf("scip: read CURRENT.json: %w", err)
	}
	var m CurrentManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return CurrentManifest{}, fmt.Errorf("scip: parse CURRENT.json: %w", err)
	}
	return m, nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d-byte limit", limit)
	}
	return data, nil
}

func gcSnapshots(outDir, activeID string, now time.Time) {
	snapsDir := filepath.Join(outDir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if err != nil {
		return
	}
	type candidate struct {
		name    string
		modTime time.Time
	}
	candidates := make([]candidate, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		candidates = append(candidates, candidate{name: e.Name(), modTime: info.ModTime()})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return cmp.Compare(b.name, a.name)
	})

	cutoff := now.Add(-retainSnapshotAge)
	for i, c := range candidates {
		if c.name == activeID || i < retainSnapshots || c.modTime.After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(snapsDir, c.name))
	}
}

func newSnapshotID(ts time.Time) string {
	return ts.UTC().Format("20060102T150405.000000000Z") + "-" + strings.ToLower(rand.Text()[:8])
}
