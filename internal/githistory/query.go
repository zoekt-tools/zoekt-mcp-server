package githistory

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const maxRefs = 20000

// Ref is a branch or tag and its object ID.
type Ref struct {
	Name   string
	OID    string
	Peeled string
}

// RefQuery filters branches and tags by name and, when supplied, commit ancestry.
type RefQuery struct {
	HeadsOnly bool
	TagsOnly  bool
	Contains  string
	Revisions []string
	Limit     int
}

func matchRef(pattern, name string) (bool, error) {
	if pattern == "" || len(pattern) > 1024 || strings.ContainsFunc(pattern, unicode.IsControl) {
		return false, ErrRevision
	}
	// Sourcegraph accepts a leading * before the full ref name in a glob.
	if trimmed, ok := strings.CutPrefix(pattern, "*refs/"); ok {
		pattern = "refs/" + trimmed
	}
	if !strings.HasPrefix(pattern, "refs/") && strings.HasPrefix(name, "refs/") {
		_, short, _ := strings.Cut(strings.TrimPrefix(name, "refs/"), "/")
		if strings.HasPrefix(pattern, "heads/") || strings.HasPrefix(pattern, "tags/") {
			name = strings.TrimPrefix(name, "refs/")
		} else {
			name = short
		}
	}
	// Replace slashes so path.Match can match a glob across ref components.
	ok, err := path.Match(strings.ReplaceAll(pattern, "/", "\x01"), strings.ReplaceAll(name, "/", "\x01"))
	if err != nil {
		return false, ErrRevision
	}
	return ok, nil
}

// Refs returns matching refs in name order. It reports if a limit stops the scan or omits results.
func (r *Repository) Refs(ctx context.Context, q RefQuery) ([]Ref, bool, error) {
	for _, pattern := range q.Revisions {
		if _, err := matchRef(pattern, "refs/heads/main"); err != nil {
			return nil, false, err
		}
	}
	count := min(max(q.Limit, 1), maxRefs) + 1
	if len(q.Revisions) > 0 {
		count = maxRefs + 1
	}
	args := []string{
		"for-each-ref", "--count=" + strconv.Itoa(count), "--sort=refname",
		"--format=%(refname)%00%(objectname)%00%(*objectname)",
	}
	if q.Contains != "" {
		sha, err := r.Resolve(ctx, q.Contains)
		if err != nil {
			return nil, false, err
		}
		args = append(args, "--contains="+sha)
	}
	if !q.TagsOnly {
		args = append(args, "refs/heads/")
	}
	if !q.HeadsOnly {
		args = append(args, "refs/tags/")
	}
	out, err := r.run(ctx, 4<<20, args...)
	partial := errors.Is(err, ErrTooLarge)
	if err != nil && !partial {
		return nil, false, err
	}
	if partial {
		out = out[:bytes.LastIndexByte(out, '\n')+1]
	}
	var refs []Ref
	scanned := 0
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		scanned++
		if scanned > maxRefs {
			return refs, true, nil
		}
		fields := strings.Split(line, "\x00")
		if len(fields) != 3 || !oidPattern.MatchString(fields[1]) ||
			(fields[2] != "" && !oidPattern.MatchString(fields[2])) {
			return nil, false, errors.New("invalid Git ref record")
		}
		match := len(q.Revisions) == 0
		for _, pattern := range q.Revisions {
			ok, err := matchRef(pattern, fields[0])
			if err != nil {
				return nil, false, err
			}
			match = match || ok
		}
		if match {
			if len(refs) == q.Limit {
				return refs, true, nil
			}
			refs = append(refs, Ref{Name: fields[0], OID: fields[1], Peeled: fields[2]})
		}
	}
	return refs, partial, nil
}

// CommitQuery filters the commit walk for one repository.
type CommitQuery struct {
	Messages  []string
	Authors   []string
	Files     []string
	After     time.Time
	Before    time.Time
	Revisions []string
}

// Commit is the metadata shown for a matching commit.
type Commit struct {
	Repo    string
	OID     string
	Date    time.Time
	Author  string
	Subject string
}

func (r *Repository) revisionSet(ctx context.Context, revisions []string) ([]string, error) {
	if len(revisions) == 0 {
		revisions = []string{"HEAD"}
	}
	var commits []string
	var globs []string
	for _, rev := range revisions {
		if strings.ContainsAny(rev, "*?[") {
			globs = append(globs, rev)
			continue
		}
		commit, err := r.Resolve(ctx, rev)
		if errors.Is(err, errRevisionNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		commits = append(commits, commit)
	}
	if len(globs) > 0 {
		const maxTips = 100
		refs, partial, err := r.Refs(ctx, RefQuery{Revisions: globs, Limit: maxTips})
		if err != nil {
			return nil, err
		}
		if partial {
			return nil, ErrTooLarge
		}
		for _, ref := range refs {
			commit, err := r.Resolve(ctx, ref.Name)
			if errors.Is(err, errRevisionNotFound) {
				continue // Tags may point to trees or blobs.
			}
			if err != nil {
				return nil, err
			}
			commits = append(commits, commit)
		}
	}
	if len(commits) == 0 {
		return nil, errRevisionNotFound
	}
	return slices.Compact(slices.Sorted(slices.Values(commits))), nil
}

// Commits returns matching commits. It reports when a limit ends the scan.
func (r *Repository) Commits(ctx context.Context, q CommitQuery) ([]Commit, bool, error) {
	for _, file := range q.Files {
		if !validPath(file) {
			return nil, false, ErrPath
		}
	}
	revisions, err := r.revisionSet(ctx, q.Revisions)
	if err != nil {
		return nil, false, err
	}
	const maxCommits = 5000
	args := []string{
		"log", "--no-notes", "--no-show-signature", "--fixed-strings", "--regexp-ignore-case", "--all-match",
		"--max-count=" + strconv.Itoa(maxCommits+1), "--format=format:%H%x00%ct%x00%an <%ae>%x00%s", "-z",
	}
	for _, term := range q.Messages {
		args = append(args, "--grep="+term)
	}
	for _, author := range q.Authors {
		args = append(args, "--author="+author)
	}
	if !q.After.IsZero() {
		args = append(args, "--since-as-filter="+q.After.UTC().Format(time.RFC3339))
	}
	if !q.Before.IsZero() {
		args = append(args, "--until="+q.Before.UTC().Format(time.RFC3339))
	}
	if len(q.Files) > 0 {
		args = append(args, "--full-history")
	}
	args = append(args, revisions...)
	args = append(args, "--")
	args = append(args, q.Files...)
	out, err := r.run(ctx, 4<<20, args...)
	partial := errors.Is(err, ErrTooLarge)
	if err != nil && !partial {
		return nil, false, err
	}
	fields := strings.Split(string(out), "\x00")
	if !partial && len(out) > 0 && len(fields)%4 != 0 {
		return nil, false, errors.New("invalid Git log record")
	}
	var commits []Commit
	for scanned := 0; len(fields) >= 4 && scanned < maxCommits; scanned++ {
		if partial && len(fields) == 4 {
			break
		}
		unix, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || !oidPattern.MatchString(fields[0]) {
			return nil, false, errors.New("invalid Git log record")
		}
		date := time.Unix(unix, 0).UTC()
		if (q.After.IsZero() || date.After(q.After)) && (q.Before.IsZero() || date.Before(q.Before)) {
			commits = append(commits, Commit{Repo: r.record.Name, OID: fields[0], Date: date, Author: fields[2], Subject: fields[3]})
		}
		fields = fields[4:]
	}
	return commits, partial || len(fields) >= 4, nil
}

const maxChangedPaths = 10000

// Change is one changed path in a tree comparison.
type Change struct {
	Status string
	Path   string
}

// Comparison holds the ordered changed paths at two resolved commits.
type Comparison struct {
	repo    *Repository
	Base    string
	Head    string
	Changes []Change
	Offset  int
	Limited bool
}

// Compare resolves both revisions and lists the changed paths.
func (r *Repository) Compare(ctx context.Context, base, head, after string) (*Comparison, error) {
	baseOID, err := r.Resolve(ctx, base)
	if err != nil {
		return nil, err
	}
	headOID, err := r.Resolve(ctx, head)
	if err != nil {
		return nil, err
	}
	c := &Comparison{repo: r, Base: baseOID, Head: headOID}
	if after != "" {
		prefix := c.cursorPrefix()
		data, err := base64.RawURLEncoding.DecodeString(after)
		offset, ok := strings.CutPrefix(string(data), prefix)
		n, parseErr := strconv.Atoi(offset)
		if err != nil || !ok || parseErr != nil || n <= 0 || n >= maxChangedPaths {
			return nil, ErrCursor
		}
		c.Offset = n
	}
	out, err := r.diff(ctx, 4<<20, "--name-status", "-z", baseOID, headOID, "--")
	c.Limited = errors.Is(err, ErrTooLarge)
	if err != nil && !c.Limited {
		return nil, err
	}
	fields := strings.Split(string(out), "\x00")
	for len(fields) >= 3 && len(c.Changes) < maxChangedPaths {
		if len(fields[0]) != 1 || !validPath(fields[1]) {
			return nil, errors.New("invalid Git diff record")
		}
		c.Changes = append(c.Changes, Change{Status: fields[0], Path: fields[1]})
		fields = fields[2:]
	}
	c.Limited = c.Limited || len(fields) >= 3
	if c.Offset > 0 && c.Offset >= len(c.Changes) {
		return nil, ErrCursor
	}
	return c, nil
}

func (c *Comparison) cursorPrefix() string {
	return fmt.Sprintf("v1:%d:%s:%s:%s:", c.repo.record.GitHubRepoID, c.repo.record.SnapshotID, c.Base, c.Head)
}

// Cursor returns a token for the changed path at the given offset.
func (c *Comparison) Cursor(offset int) string {
	if offset <= c.Offset || offset >= len(c.Changes) {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(c.cursorPrefix() + strconv.Itoa(offset)))
}

// Patch reads a bounded patch for a changed path.
func (c *Comparison) Patch(ctx context.Context, change Change, maxBytes int) ([]byte, bool, error) {
	out, err := c.repo.diff(ctx, maxBytes, "--patch", c.Base, c.Head, "--",
		":(top,literal)"+change.Path, ":(top,exclude,literal)"+change.Path+"/")
	if errors.Is(err, ErrTooLarge) {
		return out, true, nil
	}
	return out, false, err
}

func (r *Repository) diff(ctx context.Context, maxBytes int, args ...string) ([]byte, error) {
	flags := []string{
		"--no-literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv",
		"--no-color", "--no-renames", "--ignore-submodules=none",
	}
	return r.run(ctx, maxBytes, append(flags, args...)...)
}
