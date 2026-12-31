package tools

import (
	"context"
	"errors"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/githistory"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const readFileDescription = `Read a file from a repository. Each line starts with its number, as in "12: func main() {". Line numbers start at 1.
When more lines remain, the result shows the line range and the next startLine.`

type readFileIn struct {
	Repo      string `json:"repo" jsonschema:"Repository name exactly as list_repos or keyword_search shows it, such as github.com/org/name."`
	Path      string `json:"path" jsonschema:"File path in the repository, such as cmd/server/main.go."`
	StartLine int    `json:"startLine,omitempty" jsonschema:"First line to show, from 1. Omit to start at the top."`
	EndLine   int    `json:"endLine,omitempty" jsonschema:"Last line to show. Omit to show as many as the server allows."`
	Revision  string `json:"revision,omitempty" jsonschema:"Use a branch, tag, or commit hash when Git history is available. Omit this field to read the indexed HEAD."`
}

func readFile(ctx context.Context, c call, in readFileIn) (reply, error) {
	path := strings.TrimPrefix(in.Path, "/")
	switch {
	case in.Repo == "" || path == "":
		return reply{}, fixable("repo and path are required")
	case in.StartLine < 0 || in.EndLine < 0:
		return reply{}, fixable("startLine and endLine count from 1")
	case in.EndLine != 0 && in.EndLine < in.StartLine:
		return reply{}, fixable("endLine %d is before startLine %d", in.EndLine, in.StartLine)
	}
	doc, historical, err := readRevision(ctx, c, in.Repo, path, in.Revision)
	if errors.Is(err, index.ErrNotFound) {
		return reply{}, fixable("no file %s in %s at HEAD; list_files shows the paths and list_repos the repository names", path, in.Repo)
	}
	if err != nil {
		return reply{}, err
	}
	lines := splitLines(doc.Content)
	start := max(in.StartLine, 1)
	if len(lines) > 0 && start > len(lines) {
		return reply{}, fixable("startLine %d is past the end of %s, which has %d lines", start, path, len(lines))
	}
	end := min(start-1+min(c.limits.ReadLines, max(len(lines)-start+1, 0)), len(lines))
	if in.EndLine != 0 {
		end = min(end, in.EndLine)
	}
	return renderDoc(doc, lines, start, end, c.limits, historical), nil
}

func readRevision(ctx context.Context, c call, name, path, revision string) (index.Doc, bool, error) {
	if c.history == nil || revision == "" || revision == "HEAD" {
		if err := c.index.Revision(ctx, name, revision); err != nil {
			return index.Doc{}, false, err
		}
		doc, err := c.index.Read(ctx, name, path)
		return doc, false, err
	}
	repo, err := c.history.Open(ctx, name)
	if err != nil {
		doc, err := readIndexedRevision(ctx, c.index, name, path, revision, err)
		return doc, false, err
	}
	commit, err := repo.Resolve(ctx, revision)
	if errors.Is(err, githistory.ErrRevision) {
		doc, err := readIndexedRevision(ctx, c.index, name, path, revision, err)
		return doc, false, err
	}
	if err != nil {
		return index.Doc{}, false, historyError(err)
	}
	if head, err := c.index.HEAD(ctx, name, ""); err == nil && head.Commit == commit {
		doc, err := c.index.Read(ctx, name, path)
		if err != nil || doc.Version == commit {
			return doc, false, err
		}
	}
	data, err := repo.Blob(ctx, commit, path)
	if err != nil {
		return index.Doc{}, true, historyError(err)
	}
	return index.Doc{Repo: name, Path: sanitizeLine(path, 240), Version: commit, Content: data}, true, nil
}

func readIndexedRevision(
	ctx context.Context,
	view index.View,
	name, path, revision string,
	historyErr error,
) (index.Doc, error) {
	if ctx.Err() != nil {
		return index.Doc{}, ctx.Err()
	}
	head, err := view.HEAD(ctx, name, revision)
	if _, wrongRevision := errors.AsType[*index.RevError](err); wrongRevision || errors.Is(err, index.ErrNotFound) {
		return index.Doc{}, historyError(historyErr)
	}
	if err != nil {
		return index.Doc{}, err
	}
	if errors.Is(historyErr, githistory.ErrRevision) && !strings.HasPrefix(head.Commit, strings.ToLower(revision)) {
		return index.Doc{}, historyError(historyErr)
	}
	doc, err := view.Read(ctx, name, path)
	if err == nil && doc.Version != head.Commit {
		return index.Doc{}, fixable("indexed HEAD changed during the read; retry with the same revision")
	}
	return doc, err
}
