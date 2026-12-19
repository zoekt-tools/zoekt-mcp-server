package tools

import (
	"context"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

const keywordSearchDescription = `Search the indexed HEAD of every repository you can read for exact text, and show the matching lines of each file with one line of context.
A word matches as literal text and ignores case. Every word must match in the same file. Put OR between words to match either, AND and parentheses to group, and NOT or - before a word to exclude it. A "quoted phrase" matches as written; inside it, write \" for a quote and \\ for a backslash. /pattern/ is an RE2 regular expression.
Filters: repo:PATTERN and file:PATTERN are RE2 regular expressions over repository names and paths, and ignore case. lang:NAME keeps one language. Put - before repo:, file: or lang: to exclude. case:yes makes words and patterns match case. count:N shows up to N matching lines with no context. type:symbol matches the words against symbol definitions from ctags and shows each one's kind, such as [func]. rev:HEAD, rev:BRANCH or rev:COMMIT needs a repo: filter and must name the indexed HEAD, its default branch or its commit, because the index holds no other revision.
Quote a word that has a colon or starts with -, as in "localhost:8080".
The result says how many files and matches there were and what it left out.`

type keywordSearchIn struct {
	Query string `json:"query" jsonschema:"Words and filters, such as repo:^github\\.com/org/api$ file:\\.go$ NewServer"`
}

func keywordSearch(ctx context.Context, c call, in keywordSearchIn) (reply, error) {
	if strings.TrimSpace(in.Query) == "" {
		return reply{}, fixable("query is empty")
	}
	k, suffix, err := index.ParseKeywordWithProvider(in.Query, c.keywordProvider)
	if err != nil {
		return reply{}, err
	}
	w := index.Want{Files: c.limits.Files, ContextLines: contextLines}
	perFile := c.limits.MatchesPerFile
	if n := k.Count(); n > 0 {
		n = min(n, c.limits.Entries)
		w = index.Want{Files: n, Matches: n}
		perFile = n
	}
	var hits index.Hits
	if suffix == nil {
		hits, err = c.index.Search(ctx, k, w)
	} else {
		hits, err = c.index.SearchWithProvider(ctx, k, suffix, c.keywordProvider, w)
	}
	if err != nil {
		return reply{}, err
	}
	if suffix != nil || !k.Symbols() {
		return renderHits(hits, c.limits, perFile), nil
	}
	// Zoekt answers a symbol query with nothing both when no symbol matches
	// and when the repositories were indexed without ctags.
	named, err := c.index.Named(ctx, k)
	if err != nil {
		return reply{}, err
	}
	if len(hits.Files) == 0 && !hits.Partial {
		return renderNoSymbol(named), nil
	}
	return renderHits(hits, c.limits, perFile, withoutSymbols(named)...), nil
}
