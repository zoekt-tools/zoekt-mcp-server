package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/cli"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

type repoMappingFlag struct {
	entries []repoMapping
}

type repoMapping struct {
	repo string
	path string
}

func (f *repoMappingFlag) String() string {
	var b strings.Builder
	for i, e := range f.entries {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(e.repo)
		b.WriteByte('=')
		b.WriteString(e.path)
	}
	return b.String()
}

func (f *repoMappingFlag) Set(val string) error {
	repo, p, ok := strings.Cut(val, "=")
	if !ok || repo == "" || p == "" {
		return fmt.Errorf("expected <repo>=<path>, got %q", val)
	}
	f.entries = append(f.entries, repoMapping{repo: repo, path: p})
	return nil
}

func scipCompact(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("scip-compact", flag.ContinueOnError)
	fs.SetOutput(stderr)

	stagingDir := fs.String("staging-dir", "", "staging directory containing src/**/source.json and raw/ artifacts")
	outDir := fs.String("out-dir", "", "output snapshot directory where snapshots/ and CURRENT.json are written")
	outFile := fs.String("out", "", "output SQLite file path for local single-file mode")
	sourceRoot := fs.String("source-root", "", "optional root directory of checked-out source files for content hashing in -out mode")
	commitSHA := fs.String("commit", "", "optional commit SHA applied to -repo inputs in -out mode")
	logLevel := fs.String("log-level", "info", "log level (debug, info, warn, error)")

	var repos repoMappingFlag
	var hashes repoMappingFlag
	fs.Var(&repos, "repo", "repeatable <name>=<scip-path> mapping for -out mode")
	fs.Var(&hashes, "hashes", "repeatable <name>=<hashes-json-path> mapping for -out mode")

	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "Usage: zoekt-mcp-server scip-compact [flags]\n\nCompiles SCIP indexes into an immutable SQLite query store.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments: %q\n", fs.Args())
		fs.Usage()
		return 2
	}

	logger, err := cli.NewLogger(stderr, "scip-compact", *logLevel)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	dirMode := *stagingDir != "" || *outDir != ""
	fileMode := *outFile != "" || len(repos.entries) > 0 || len(hashes.entries) > 0 || *sourceRoot != "" || *commitSHA != ""

	if dirMode && fileMode {
		_, _ = fmt.Fprintln(stderr, "cannot combine -staging-dir/-out-dir with -out/-repo flags")
		fs.Usage()
		return 2
	}
	if !dirMode && !fileMode {
		_, _ = fmt.Fprintln(stderr, "specify either -staging-dir and -out-dir, or -out and at least one -repo")
		fs.Usage()
		return 2
	}

	ctx, stop := cli.SignalContext()
	defer stop()

	var report scip.CompactReport
	if dirMode {
		if *stagingDir == "" || *outDir == "" {
			_, _ = fmt.Fprintln(stderr, "both -staging-dir and -out-dir are required in directory mode")
			fs.Usage()
			return 2
		}
		report, err = scip.CompactStagingDir(ctx, *stagingDir, *outDir)
	} else {
		if *outFile == "" || len(repos.entries) == 0 {
			_, _ = fmt.Fprintln(stderr, "both -out and at least one -repo are required in file mode")
			fs.Usage()
			return 2
		}
		inputs, buildErr := buildRepoInputs(repos.entries, hashes.entries, *sourceRoot, *commitSHA)
		if buildErr != nil {
			_, _ = fmt.Fprintln(stderr, buildErr)
			return 2
		}
		report, err = scip.CompactFiles(ctx, *outFile, inputs)
	}
	if err != nil {
		logger.Error("compaction failed", "error", err)
		return 1
	}

	for _, sk := range report.Skipped {
		logger.Warn("skipped repository", "repo", sk.Name, "reason", sk.Reason)
	}
	logger.Info("compaction complete",
		"snapshot_id", report.SnapshotID,
		"output", report.OutputPath,
		"repos", report.RepoCount,
		"docs", report.DocCount,
		"symbols", report.SymbolCount,
		"skipped", len(report.Skipped),
	)
	return 0
}

func buildRepoInputs(repos, hashes []repoMapping, sourceRoot, commitSHA string) ([]scip.RepoInput, error) {
	byName := make(map[string]*scip.RepoInput, len(repos))
	now := time.Now().UTC()

	for _, r := range repos {
		in, ok := byName[r.repo]
		if !ok {
			in = &scip.RepoInput{
				Name:      r.repo,
				CommitSHA: commitSHA,
				IndexedAt: now,
			}
			byName[r.repo] = in
		}
		in.SCIPPaths = append(in.SCIPPaths, r.path)
	}

	for _, h := range hashes {
		in, ok := byName[h.repo]
		if !ok {
			return nil, fmt.Errorf("-hashes references unknown repo %q", h.repo)
		}
		in.HashesPaths = append(in.HashesPaths, h.path)
	}

	out := make([]scip.RepoInput, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		in := byName[name]
		if sourceRoot != "" {
			relName := filepath.FromSlash(name)
			if !filepath.IsLocal(relName) {
				return nil, fmt.Errorf("invalid repo name %q for -source-root", name)
			}
			candidate := filepath.Join(sourceRoot, relName)
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				in.SourceDir = candidate
			} else if len(byName) == 1 {
				in.SourceDir = sourceRoot
			}
		}
		out = append(out, *in)
	}
	return out, nil
}
