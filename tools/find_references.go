package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

const findReferencesDescription = `Find references to a symbol across accessible repositories at the indexed HEAD using SCIP code intelligence.
Falls back to approximate Zoekt literal search when no SCIP index is available for the repository.`

type findReferencesIn struct {
	Repo     string `json:"repo" jsonschema:"Repository name containing the symbol, such as github.com/org/name."`
	Path     string `json:"path" jsonschema:"File path in the repository containing the symbol definition or usage."`
	Symbol   string `json:"symbol" jsonschema:"Exact symbol name to find references for, such as NewRefresher."`
	Revision string `json:"revision,omitempty" jsonschema:"HEAD, the default branch, or the indexed commit. Omit for HEAD."`
	Limit    int    `json:"limit,omitempty" jsonschema:"Maximum references to return. Default 10; server caps at Limits.References (200)."`
}

const defaultReferences = 10

type refGroup struct {
	rawSymbol string
	refs      []scipstore.Reference
}

func findReferences(ctx context.Context, c call, in findReferencesIn) (reply, error) {
	path := strings.TrimPrefix(in.Path, "/")
	switch {
	case in.Repo == "" || path == "" || in.Symbol == "":
		return reply{}, fixable("repo, path and symbol are required")
	case in.Limit < 0:
		return reply{}, fixable("limit must not be negative")
	}
	if err := c.index.Revision(ctx, in.Repo, in.Revision); err != nil {
		return reply{}, err
	}

	limit := defaultReferences
	if in.Limit > 0 {
		limit = in.Limit
	}
	limit = min(limit, c.limits.References)

	loaded, err := fetchSourceAndSCIP(ctx, c, in.Repo, path)
	if err != nil {
		return reply{}, err
	}
	if loaded.fallback {
		return findReferencesFallback(ctx, c, in, limit)
	}

	matched := resolveSymbolsInDocument(loaded.scipDoc, loaded.zoektDoc, in.Symbol)
	if len(matched) == 0 {
		return reply{text: fmt.Sprintf("No symbol %q found in %s:%s.", echo(in.Symbol), echo(in.Repo), echo(path))}, nil
	}

	var groups []refGroup
	totalRefs := 0
	truncated := false
	for _, rawSym := range matched {
		remaining := limit - totalRefs
		if remaining <= 0 {
			res, err := c.scip.References(ctx, in.Repo, path, rawSym, 1)
			if err != nil {
				return reply{}, err
			}
			if len(res.References) > 0 {
				truncated = true
				break
			}
			continue
		}
		res, err := c.scip.References(ctx, in.Repo, path, rawSym, remaining)
		if err != nil {
			return reply{}, err
		}
		if res.Truncated {
			truncated = true
		}
		totalRefs += len(res.References)
		groups = append(groups, refGroup{
			rawSymbol: rawSym,
			refs:      res.References,
		})
	}

	if totalRefs == 0 {
		return reply{text: fmt.Sprintf("No references found for %s.", echo(in.Symbol))}, nil
	}

	var targets []snippetTarget
	for _, g := range groups {
		for _, r := range g.refs {
			targets = append(targets, snippetTarget{
				repo:       r.Repo.Name,
				path:       r.Path,
				scipCommit: r.Repo.CommitSHA,
			})
		}
	}
	snippets, omittedSnippets, err := fetchSnippetFiles(ctx, c, targets, loaded.zoektDoc, loaded.scipDoc.ContentHash)
	if err != nil {
		return reply{}, err
	}

	return renderReferences(in.Symbol, groups, snippets, limit, truncated, omittedSnippets, c.limits), nil
}

func findReferencesFallback(ctx context.Context, c call, in findReferencesIn, limit int) (reply, error) {
	note := ctagsFallbackNote(in.Repo)
	k, err := index.ParseKeyword(fmt.Sprintf("case:yes count:%d %s", limit, quoteKeywordLiteral(in.Symbol)))
	if err != nil {
		return reply{}, err
	}
	hits, err := c.index.Search(ctx, k, index.Want{Files: limit, Matches: limit})
	if err != nil {
		return reply{}, err
	}
	if len(hits.Files) == 0 {
		return reply{
			text:  join(note, fmt.Sprintf("No references found for %s.", echo(in.Symbol))),
			facts: Facts{Truncated: hits.Partial},
		}, nil
	}
	out := renderHits(hits, c.limits, limit)
	out.text = join(note, out.text)
	return out, nil
}

func renderReferences(
	symbol string,
	groups []refGroup,
	snippets map[fileKey]snippetFile,
	limit int,
	truncated, omittedSnippets bool,
	l Limits,
) reply {
	body := newBudget(l)
	var shownRepos []string
	shownRefs := 0
	multiGroup := len(groups) > 1

	for _, g := range groups {
		if len(g.refs) == 0 {
			continue
		}
		if multiGroup {
			if !body.add("Symbol: " + cutLine(g.rawSymbol, l.LineBytes)) {
				break
			}
		}

		var curFile fileKey
		for _, r := range g.refs {
			fk := fileKey{repo: r.Repo.Name, path: r.Path}
			var linesToAdd []string
			if fk != curFile {
				if curFile.repo != "" {
					linesToAdd = append(linesToAdd, "")
				}
				linesToAdd = append(linesToAdd, r.Repo.Name+" "+r.Path)
			}
			linesToAdd = append(linesToAdd, formatReferenceLine(symbol, r, snippets[fk], l))
			if !body.add(linesToAdd...) {
				break
			}
			curFile = fk
			shownRefs++
			shownRepos = append(shownRepos, r.Repo.Name)
		}
		if body.full {
			break
		}
		if multiGroup {
			body.add("")
		}
	}

	header := fmt.Sprintf("%s for %s.", plural(shownRefs, "reference", "references"), echo(symbol))
	var footer []string
	if truncated {
		footer = append(footer, fmt.Sprintf("Showing at most %d references; more exist. Raise limit (up to %d) to see more.", limit, l.References))
	}
	if omittedSnippets {
		footer = append(footer, fmt.Sprintf("Source snippets were omitted after %d unique files.", l.SnippetFiles))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	return reply{
		text: join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{
			Results:   shownRefs,
			Repos:     auditRepos(shownRepos),
			Truncated: truncated || body.full,
		},
	}
}

func formatReferenceLine(symbol string, r scipstore.Reference, sf snippetFile, l Limits) string {
	token := expectedSymbolToken(symbol, r.Symbol)
	showSnippet, driftNote := checkSnippetDrift(sf, r.Repo.CommitSHA, int(r.Range.StartLine), token)

	var line string
	switch {
	case showSnippet:
		line = fmt.Sprintf("%d:", r.Range.StartLine+1)
		if text := sf.lines[r.Range.StartLine]; text != "" {
			line += " " + cutLine(text, l.LineBytes)
		}
		if driftNote != "" {
			line += "  (" + driftNote + ")"
		}
	case driftNote != "":
		line = fmt.Sprintf("%d:%d (%s)", r.Range.StartLine+1, r.Range.StartCol+1, driftNote)
	default:
		line = fmt.Sprintf("%d:%d", r.Range.StartLine+1, r.Range.StartCol+1)
	}
	if !r.ExactVersion && r.Version != "" {
		line += " [" + r.Version + "]"
	}
	return line
}
