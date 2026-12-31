package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/githistory"
)

// GitHistory is a read-only Git history store mounted from a snapshot directory.
type GitHistory struct{ store *githistory.Store }

// OpenGitHistoryDir opens a directory published through CURRENT.json. An empty
// directory can receive its first snapshot after the server starts.
func OpenGitHistoryDir(path string, pollInterval time.Duration, logger *slog.Logger) (*GitHistory, error) {
	store, err := githistory.OpenDir(path, pollInterval, logger)
	if err != nil {
		return nil, err
	}
	return &GitHistory{store: store}, nil
}

// Run polls for new catalogs until ctx ends.
func (h *GitHistory) Run(ctx context.Context) { h.store.Run(ctx) }

// Close releases the snapshot directory handle.
func (h *GitHistory) Close() error { return h.store.Close() }

type listRefsIn struct {
	Repo           string   `json:"repo" jsonschema:"Use a repository name from list_repos."`
	TagsOnly       bool     `json:"tagsOnly,omitempty" jsonschema:"Return only tags."`
	HeadsOnly      bool     `json:"headsOnly,omitempty" jsonschema:"Return only branches."`
	ContainsCommit string   `json:"containsCommit,omitempty" jsonschema:"Return only refs whose history contains this commit."`
	Revisions      []string `json:"revisions,omitempty" jsonschema:"Match branch names, tag names, or ref globs."`
	Count          int      `json:"count,omitempty" jsonschema:"Limit the result to this many refs. The default is 50 and the maximum is 100."`
}

func listRefs(ctx context.Context, c call, in listRefsIn) (reply, error) {
	count, err := historyCount("count", in.Count, c.limits)
	if err != nil {
		return reply{}, err
	}
	if in.Repo == "" || in.TagsOnly && in.HeadsOnly {
		return reply{}, fixable("repo is required and tagsOnly and headsOnly are mutually exclusive")
	}
	if !historyTerms(in.Revisions, 20, 1024) {
		return reply{}, fixable("supply up to 20 nonempty revisions")
	}
	repo, err := c.history.Open(ctx, in.Repo)
	if err != nil {
		return reply{}, historyError(err)
	}
	refs, partial, err := repo.Refs(ctx, githistory.RefQuery{
		HeadsOnly: in.HeadsOnly, TagsOnly: in.TagsOnly, Contains: in.ContainsCommit,
		Revisions: in.Revisions, Limit: count,
	})
	if err != nil {
		return reply{}, historyError(err)
	}
	body := newBudget(c.limits)
	r := reply{facts: Facts{Repos: []string{in.Repo}}}
	for _, ref := range refs {
		line := fmt.Sprintf("%s %s", sanitizeLine(ref.Name, 256), ref.OID)
		if ref.Peeled != "" {
			line += " -> " + ref.Peeled
		}
		if !body.add(line) {
			break
		}
		r.facts.Results++
	}
	r.facts.Truncated = partial || body.full
	r.text = join(fmt.Sprintf("%s in %s.", plural(r.facts.Results, "ref", "refs"), in.Repo),
		body.b.String(), omitted(r.facts.Truncated))
	return r, nil
}

type compareRevisionsIn struct {
	Repo  string `json:"repo" jsonschema:"Use a repository name from list_repos."`
	Base  string `json:"base" jsonschema:"Set the base revision to a branch, tag, or commit hash."`
	Head  string `json:"head" jsonschema:"Set the head revision to a branch, tag, or commit hash."`
	First int    `json:"first,omitempty" jsonschema:"Limit the result to this many file diffs. The default is 50 and the maximum is 100."`
	After string `json:"after,omitempty" jsonschema:"Use the cursor from the previous page."`
}

func compareRevisions(ctx context.Context, c call, in compareRevisionsIn) (reply, error) {
	first, err := historyCount("first", in.First, c.limits)
	if err != nil {
		return reply{}, err
	}
	if in.Repo == "" || in.Base == "" || in.Head == "" {
		return reply{}, fixable("repo, base, and head are required")
	}
	if len(in.After) > 512 {
		return reply{}, historyError(githistory.ErrCursor)
	}
	repo, err := c.history.Open(ctx, in.Repo)
	if err != nil {
		return reply{}, historyError(err)
	}
	page, err := repo.Compare(ctx, in.Base, in.Head, in.After)
	if err != nil {
		return reply{}, historyError(err)
	}
	body := newBudget(c.limits)
	offset := page.Offset
	patchCut := false
	for _, change := range page.Changes[offset:min(offset+first, len(page.Changes))] {
		label := change.Status + " " + strconv.Quote(sanitizeLine(change.Path, 240))
		room := body.max - body.b.Len() - len(label) - len("\n[diff truncated]\n\n")
		if room < 1 {
			break
		}
		patch, cut, err := page.Patch(ctx, change, min(room, 8<<10))
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && offset > page.Offset {
				break
			}
			return reply{}, historyError(err)
		}
		body.add(label, sanitizePatch(patch))
		if cut {
			body.add("[diff truncated]")
			patchCut = true
		}
		offset++
	}
	cursor := page.Cursor(offset)
	var footer string
	switch {
	case offset == page.Offset && offset < len(page.Changes):
		return reply{}, fixable("output limit is too small for a file diff")
	case cursor != "":
		footer = "Continue with after=" + cursor
	case page.Limited:
		footer = "The changed-file scan reached its limit."
	}
	return reply{
		text: join(fmt.Sprintf("%s %s → %s, %s.", in.Repo, shortCommit(page.Base), shortCommit(page.Head),
			plural(offset-page.Offset, "file", "files")), body.b.String(), footer),
		facts: Facts{
			Repos: []string{in.Repo}, Results: offset - page.Offset,
			Truncated: patchCut || page.Limited || offset < len(page.Changes),
		},
	}, nil
}

func sanitizePatch(p []byte) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return '?'
		}
		return r
	}, string(p))
}

type commitSearchIn struct {
	Repos        []string `json:"repos" jsonschema:"Use repository names from list_repos."`
	MessageTerms []string `json:"messageTerms,omitempty" jsonschema:"Match commits whose messages contain every term as literal text."`
	Authors      []string `json:"authors,omitempty" jsonschema:"Match any of these substrings in the author's name or email address."`
	Files        []string `json:"files,omitempty" jsonschema:"Filter commits by changed paths. Use literal paths relative to the repository root."`
	After        string   `json:"after,omitempty" jsonschema:"Include commits dated after this value. Use YYYY-MM-DD or an RFC3339 timestamp."`
	Before       string   `json:"before,omitempty" jsonschema:"Include commits dated before this value. Use YYYY-MM-DD or an RFC3339 timestamp."`
	Revisions    []string `json:"revisions,omitempty" jsonschema:"Use branch names, tag names, commit hashes, or ref globs. The default is HEAD."`
	Count        int      `json:"count,omitempty" jsonschema:"Limit the result to this many commits. The default is 50 and the maximum is 100."`
}

func commitSearch(ctx context.Context, c call, in commitSearchIn) (reply, error) {
	count, err := historyCount("count", in.Count, c.limits)
	if err != nil {
		return reply{}, err
	}
	if len(in.Repos) == 0 || !historyTerms(in.Repos, 20, 255) {
		return reply{}, fixable("supply 1 to 20 repository names")
	}
	if !historyTerms(in.MessageTerms, 20, 256) || !historyTerms(in.Authors, 20, 256) ||
		!historyTerms(in.Files, 50, 4096) || !historyTerms(in.Revisions, 20, 1024) {
		return reply{}, fixable("too many, too long, or empty search filters")
	}
	after, err := historyDate(in.After)
	if err != nil {
		return reply{}, err
	}
	before, err := historyDate(in.Before)
	if err != nil {
		return reply{}, err
	}
	if !after.IsZero() && !before.IsZero() && !before.After(after) {
		return reply{}, fixable("before must be later than after")
	}
	query := githistory.CommitQuery{
		Messages: in.MessageTerms, Authors: in.Authors, Files: in.Files,
		After: after, Before: before, Revisions: in.Revisions,
	}
	var commits []githistory.Commit
	var searched, unavailable, noRevision int
	partial := false
search:
	for _, name := range slices.Compact(slices.Sorted(slices.Values(in.Repos))) {
		repo, err := c.history.Open(ctx, name)
		switch {
		case errors.Is(err, githistory.ErrNotFound):
			continue
		case errors.Is(err, githistory.ErrUnavailable):
			unavailable++
			continue
		case err != nil:
			if errors.Is(err, context.DeadlineExceeded) && searched > 0 {
				partial = true
				break search
			}
			return reply{}, historyError(err)
		}
		hits, cut, err := repo.Commits(ctx, query)
		if errors.Is(err, githistory.ErrRevision) {
			noRevision++
			continue
		}
		if errors.Is(err, context.DeadlineExceeded) && searched > 0 {
			partial = true
			break
		}
		if err != nil {
			return reply{}, historyError(err)
		}
		searched++
		slices.SortFunc(hits, compareCommits)
		commits = append(commits, hits[:min(len(hits), count+1)]...)
		partial = partial || cut
	}
	if searched == 0 {
		if unavailable > 0 {
			return reply{}, historyError(githistory.ErrUnavailable)
		}
		if noRevision > 0 {
			return reply{}, historyError(githistory.ErrRevision)
		}
	}
	slices.SortFunc(commits, compareCommits)
	body := newBudget(c.limits)
	seen := make(map[string]bool)
	var repos []string
	for _, commit := range commits {
		if seen[commit.OID] {
			continue
		}
		if len(seen) == count || !body.add(fmt.Sprintf("%s %s %s %s",
			commit.Repo, commit.OID, commit.Date.Format(time.RFC3339), sanitizeLine(commit.Author, 128)),
			sanitizeLine(commit.Subject, 512), "") {
			partial = true
			break
		}
		seen[commit.OID] = true
		repos = append(repos, commit.Repo)
	}
	partial = partial || unavailable > 0 || noRevision > 0
	return reply{
		text:  join(plural(len(seen), "commit", "commits")+".", body.b.String(), omitted(partial)),
		facts: Facts{Repos: auditRepos(repos), Results: len(seen), Truncated: partial},
	}, nil
}

func compareCommits(a, b githistory.Commit) int {
	return cmp.Or(b.Date.Compare(a.Date), strings.Compare(a.Repo, b.Repo), strings.Compare(a.OID, b.OID))
}

func historyCount(field string, n int, limits Limits) (int, error) {
	if n < 0 || n > 100 {
		return 0, fixable("%s must be between 1 and 100", field)
	}
	return min(cmp.Or(n, 50), limits.Entries), nil
}

func historyTerms(terms []string, maxCount, maxBytes int) bool {
	if len(terms) > maxCount {
		return false
	}
	for _, term := range terms {
		if strings.TrimSpace(term) == "" || len(term) > maxBytes || strings.ContainsFunc(term, unicode.IsControl) {
			return false
		}
	}
	return true
}

func historyDate(date string) (time.Time, error) {
	if date == "" {
		return time.Time{}, nil
	}
	if ts, err := time.Parse(time.DateOnly, date); err == nil {
		return ts, nil
	}
	if ts, err := time.Parse(time.RFC3339, date); err == nil {
		return ts, nil
	}
	return time.Time{}, fixable("after and before must be YYYY-MM-DD or RFC3339")
}

func historyError(err error) error {
	switch {
	case errors.Is(err, githistory.ErrNotFound):
		return fixable("repository or file unavailable in Git history")
	case errors.Is(err, githistory.ErrUnavailable):
		return fixable("Git history is temporarily unavailable")
	case errors.Is(err, githistory.ErrRevision):
		return fixable("unknown, ambiguous, or invalid revision")
	case errors.Is(err, githistory.ErrPath):
		return fixable("use a repository-relative file path")
	case errors.Is(err, githistory.ErrTooLarge):
		return fixable("Git history work limit reached; narrow the request")
	case errors.Is(err, githistory.ErrCursor):
		return fixable("invalid or expired after cursor; restart the comparison")
	default:
		return err
	}
}

func omitted(partial bool) string {
	if partial {
		return "Some results were omitted. Narrow the request to see more."
	}
	return ""
}
