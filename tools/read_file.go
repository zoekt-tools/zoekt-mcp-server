package tools

import (
	"context"
	"errors"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const readFileDescription = `Read a file from a repository's indexed HEAD. ` +
	`Each line starts with its number from 1, as in "12: func main() {".` + "\n" +
	`A long file comes in parts: the result says which lines it shows and the startLine of the next part.`

type readFileIn struct {
	Repo      string `json:"repo"                jsonschema:"Repository name exactly as list_repos or keyword_search shows it, such as github.com/org/name."`
	Path      string `json:"path"                jsonschema:"File path in the repository, such as cmd/server/main.go."`
	StartLine int    `json:"startLine,omitempty" jsonschema:"First line to show, from 1. Omit to start at the top."`
	EndLine   int    `json:"endLine,omitempty"   jsonschema:"Last line to show. Omit to show as many as the server allows."`
	Revision  string `json:"revision,omitempty"  jsonschema:"HEAD, the default branch or the indexed commit, as list_repos shows them. The index holds no other revision. Omit for HEAD."`
}

// readFile reads from the index, not from git, so it serves the indexed
// default branch only. A repository outside the caller's Scope looks the same
// as a missing file.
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

	err := c.index.Revision(ctx, in.Repo, in.Revision)
	if err != nil {
		return reply{}, err
	}

	doc, err := c.index.Read(ctx, in.Repo, path)
	if errors.Is(err, index.ErrNotFound) {
		return reply{}, fixable(
			"no file %s in %s at HEAD; list_files shows the paths and list_repos the repository names",
			path,
			in.Repo,
		)
	}

	if err != nil {
		return reply{}, err
	}

	lines := splitLines(doc.Content)

	start := max(in.StartLine, 1)
	if len(lines) > 0 && start > len(lines) {
		return reply{}, fixable("startLine %d is past the end of %s, which has %d lines", start, path, len(lines))
	}

	end := min(start+c.limits.ReadLines-1, len(lines))
	if in.EndLine != 0 {
		end = min(end, in.EndLine)
	}

	return renderDoc(doc, lines, start, end, c.limits), nil
}
