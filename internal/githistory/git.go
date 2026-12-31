package githistory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
	"unicode"
)

// Repository identifies an immutable bare snapshot that the caller can read.
type Repository struct {
	store  *Store
	record repoRecord
	dir    string
}

var errRevisionNotFound = fmt.Errorf("%w: no matching commit", ErrRevision)

type limitedOutput struct {
	buffer    bytes.Buffer
	remaining int
	truncated bool
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	n, _ := b.buffer.Write(p[:min(len(p), b.remaining)])
	b.remaining -= n
	if n < len(p) {
		b.truncated = true
		return n, ErrTooLarge
	}
	return n, nil
}

func (r *Repository) run(ctx context.Context, maxBytes int, args ...string) ([]byte, error) {
	select {
	case r.store.slots <- struct{}{}:
		defer func() { <-r.store.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	flags := []string{
		"--git-dir=" + r.dir, "--no-pager", "--literal-pathspecs",
		"-c", "safe.directory=" + r.dir,
		"-c", "core.attributesFile=" + os.DevNull,
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "protocol.allow=never",
		"-c", "core.commitGraph=true",
	}
	flags = append(flags, args...)
	cmd := exec.CommandContext(ctx, r.store.git, flags...) // #nosec G204 -- Fixed subcommands, validated refs and paths.
	cmd.WaitDelay = time.Second
	cmd.Dir = r.store.root.Name()
	cmd.Env = []string{
		"LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0",
	}
	out := &limitedOutput{remaining: maxBytes}
	cmd.Stdout = out
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if out.truncated {
		return out.buffer.Bytes(), ErrTooLarge
	}
	return out.buffer.Bytes(), err
}

func validRef(ref string) bool {
	if len(ref) > 1024 || strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.ContainsAny(ref, "~^:?*[\\") || strings.ContainsFunc(ref, func(r rune) bool {
		return unicode.IsControl(r) || r == ' '
	}) || strings.HasSuffix(ref, ".") {
		return false
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func validPath(p string) bool {
	if p == "." || p == "" || len(p) > 4096 || strings.ContainsRune(p, 0) || path.Clean(p) != p || strings.HasPrefix(p, "/") {
		return false
	}
	return p != ".." && !strings.HasPrefix(p, "../")
}

// Resolve accepts a branch, tag, or commit ID and returns a full commit ID.
func (r *Repository) Resolve(ctx context.Context, revision string) (string, error) {
	switch {
	case revision == "HEAD":
	case shortOIDPattern.MatchString(revision):
		revision = strings.ToLower(revision)
	case strings.HasPrefix(revision, "refs/heads/") || strings.HasPrefix(revision, "refs/tags/"):
		if !validRef(revision) {
			return "", ErrRevision
		}
	default:
		if revision == "@" || strings.HasPrefix(revision, "-") || strings.HasPrefix(revision, "refs/") ||
			!validRef("refs/heads/"+revision) {
			return "", ErrRevision
		}
		var found string
		for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
			sha, err := r.resolveCommit(ctx, prefix+revision)
			if errors.Is(err, errRevisionNotFound) {
				continue
			}
			if err != nil {
				return "", err
			}
			if found != "" {
				return "", ErrRevision
			}
			found = sha
		}
		if found == "" {
			return "", errRevisionNotFound
		}
		return found, nil
	}
	return r.resolveCommit(ctx, revision)
}

func (r *Repository) resolveCommit(ctx context.Context, ref string) (string, error) {
	out, err := r.run(ctx, 128, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return "", errRevisionNotFound
	}
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !oidPattern.MatchString(sha) {
		return "", errors.New("unexpected Git object ID")
	}
	if ref == "HEAD" && sha != r.record.Commit {
		return "", ErrUnavailable
	}
	return sha, nil
}

// Blob reads a regular file at an already resolved commit.
func (r *Repository) Blob(ctx context.Context, commit, file string) ([]byte, error) {
	if !oidPattern.MatchString(commit) || !validPath(file) {
		return nil, ErrPath
	}
	out, err := r.run(ctx, 8192, "ls-tree", "-z", "--full-tree", commit, "--", file)
	if err != nil {
		return nil, err
	}
	record, tail, ok := bytes.Cut(out, []byte{0})
	meta, name, entry := strings.Cut(string(record), "\t")
	if !ok || len(tail) != 0 || !entry || name != file {
		return nil, ErrNotFound
	}
	fields := strings.Fields(meta)
	if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") ||
		fields[1] != "blob" || !oidPattern.MatchString(fields[2]) {
		return nil, ErrNotFound
	}
	data, err := r.run(ctx, 8<<20, "cat-file", "blob", fields[2])
	if err == nil && bytes.ContainsRune(data, 0) {
		return nil, fmt.Errorf("%w: binary file", ErrNotFound)
	}
	return data, err
}
