package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

const goToDefinitionDescription = `Find the definition of a symbol used in a file at the indexed HEAD using SCIP code intelligence across accessible repositories.
Falls back to approximate Zoekt ctags symbol search when no SCIP index is available for the repository.`

type goToDefinitionIn struct {
	Repo     string `json:"repo" jsonschema:"Repository name exactly as list_repos or keyword_search shows it, such as github.com/org/name."`
	Path     string `json:"path" jsonschema:"File path in the repository containing the symbol usage, such as internal/server/server.go."`
	Symbol   string `json:"symbol" jsonschema:"Exact symbol name in the file to find the definition for, such as NewRefresher."`
	Revision string `json:"revision,omitempty" jsonschema:"HEAD, the default branch, or the indexed commit. Omit for HEAD."`
}

const maxDefSnippetLines = 20

type defGroup struct {
	rawSymbol          string
	defs               []scipstore.Definition
	hasVersionFallback bool
	externalDoc        *scipstore.SymbolDoc
}

func goToDefinition(ctx context.Context, c call, in goToDefinitionIn) (reply, error) {
	path := strings.TrimPrefix(in.Path, "/")
	if in.Repo == "" || path == "" || in.Symbol == "" {
		return reply{}, fixable("repo, path and symbol are required")
	}
	if err := c.index.Revision(ctx, in.Repo, in.Revision); err != nil {
		return reply{}, err
	}

	loaded, err := fetchSourceAndSCIP(ctx, c, in.Repo, path)
	if err != nil {
		return reply{}, err
	}
	if loaded.isFallback {
		return goToDefinitionFallback(ctx, c, in)
	}

	matched := resolveSymbolsInDocument(&loaded, in.Symbol)
	if len(matched) == 0 {
		return reply{
			text: fmt.Sprintf("No symbol %q found in %s:%s.", echo(in.Symbol), echo(in.Repo), echo(path)),
		}, nil
	}

	groups := make([]defGroup, 0, len(matched))
	var totalDefs int
	var truncated bool
	for _, rawSym := range matched {
		remaining := c.limits.Definitions - totalDefs
		if remaining <= 0 {
			if truncated {
				break
			}
			res, err := c.scip.Definitions(ctx, in.Repo, path, rawSym, 1)
			if err != nil {
				if isSCIPFallbackErr(err) {
					return goToDefinitionFallback(ctx, c, in)
				}
				return reply{}, err
			}
			if len(res.Definitions) > 0 {
				truncated = true
				break
			}
			continue
		}
		res, err := c.scip.Definitions(ctx, in.Repo, path, rawSym, remaining+1)
		if err != nil {
			if isSCIPFallbackErr(err) {
				return goToDefinitionFallback(ctx, c, in)
			}
			return reply{}, err
		}
		defs := res.Definitions
		if len(defs) > remaining {
			defs = defs[:remaining]
			truncated = true
		}
		totalDefs += len(defs)
		groups = append(groups, defGroup{
			rawSymbol:          rawSym,
			defs:               defs,
			hasVersionFallback: res.VersionFallback,
			externalDoc:        res.ExternalDoc,
		})
	}

	if totalDefs == 0 {
		return renderNoDefinition(in.Symbol, groups, c.limits), nil
	}

	targets := make([]snippetTarget, 0, totalDefs)
	for _, g := range groups {
		for _, d := range g.defs {
			targets = append(targets, snippetTarget{
				repo:       d.Repo.Name,
				path:       d.Path,
				scipCommit: d.Repo.CommitSHA,
			})
		}
	}
	snippets, omittedSnippets, err := fetchSnippetFiles(ctx, c, targets, loaded)
	if err != nil {
		return reply{}, err
	}

	return renderDefinitions(defRenderInput{
		symbol:             in.Symbol,
		groups:             groups,
		snippets:           snippets,
		isTruncated:        truncated,
		hasOmittedSnippets: omittedSnippets,
		limits:             c.limits,
	}), nil
}

func goToDefinitionFallback(ctx context.Context, c call, in goToDefinitionIn) (reply, error) {
	note := ctagsFallbackNote(in.Repo)
	k, err := index.ParseKeyword("case:yes type:symbol " + quoteKeywordLiteral(in.Symbol))
	if err != nil {
		return reply{}, err
	}
	hits, err := c.index.Search(ctx, k, index.Want{Files: c.limits.Definitions, ContextLines: contextLines})
	if err != nil {
		return reply{}, err
	}
	if len(hits.Files) == 0 {
		msg := fmt.Sprintf(
			"No definition found in accessible indexed repositories for %s (external or unindexed dependency).",
			echo(in.Symbol),
		)
		return reply{text: join(note, msg), facts: Facts{Truncated: hits.Partial}}, nil
	}
	out := renderHits(hits, c.limits, c.limits.MatchesPerFile)
	out.text = join(note, out.text)
	return out, nil
}

func renderNoDefinition(symbol string, groups []defGroup, l Limits) reply {
	header := fmt.Sprintf(
		"No definition found in accessible indexed repositories for %s (external or unindexed dependency).",
		echo(symbol),
	)
	var extDoc *scipstore.SymbolDoc
	for _, g := range groups {
		if g.externalDoc != nil {
			extDoc = g.externalDoc
			break
		}
	}
	if extDoc == nil {
		return reply{text: header}
	}
	body := newBudget(l)
	if sig := strings.TrimSpace(extDoc.Signature); sig != "" {
		body.add("Signature:")
		for line := range strings.SplitSeq(sig, "\n") {
			if !body.add(cutLine(line, l.LineBytes)) {
				break
			}
		}
	}
	if doc := strings.TrimSpace(extDoc.Documentation); doc != "" && !body.full {
		if body.b.Len() > 0 {
			body.add("")
		}
		body.add("Documentation:")
		for line := range strings.SplitSeq(doc, "\n") {
			if !body.add(cutLine(line, l.LineBytes)) {
				break
			}
		}
	}
	return reply{
		text:  join(header, body.b.String()),
		facts: Facts{Truncated: body.full},
	}
}

type defRenderInput struct {
	symbol             string
	groups             []defGroup
	snippets           map[fileKey]snippetFile
	isTruncated        bool
	hasOmittedSnippets bool
	limits             Limits
}

func renderDefinitions(in defRenderInput) reply {
	body := newBudget(in.limits)
	var shownRepos []string
	var shownDefs int
	multiGroup := len(in.groups) > 1
	var anyFallback bool

	for _, g := range in.groups {
		if len(g.defs) == 0 {
			continue
		}
		if g.hasVersionFallback {
			anyFallback = true
		}
		if multiGroup {
			headerLine := "Symbol: " + cutLine(g.rawSymbol, in.limits.LineBytes)
			if g.hasVersionFallback {
				headerLine += " [version fallback]"
			}
			if !body.add(headerLine) {
				break
			}
		}
		for _, d := range g.defs {
			block := formatDefinitionBlock(defBlockInput{
				symbol:            in.symbol,
				def:               d,
				isVersionFallback: g.hasVersionFallback && !multiGroup,
				snippet:           in.snippets[fileKey{repo: d.Repo.Name, path: d.Path}],
				limits:            in.limits,
			})
			if !body.add(block...) {
				break
			}
			body.add("")
			shownDefs++
			shownRepos = append(shownRepos, d.Repo.Name)
		}
		if body.full {
			break
		}
	}

	header := fmt.Sprintf("%s for %s.", plural(shownDefs, "definition", "definitions"), echo(in.symbol))
	var footer []string
	if anyFallback {
		footer = append(footer, "Note: exact package version was not indexed; resolved via version fallback.")
	}
	if in.isTruncated {
		footer = append(footer, fmt.Sprintf("Showing at most %d definitions; more exist.", in.limits.Definitions))
	}
	if in.hasOmittedSnippets {
		footer = append(footer, fmt.Sprintf("Source snippets were omitted after %d unique files.", in.limits.SnippetFiles))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	return reply{
		text: join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{
			Results:   shownDefs,
			Repos:     auditRepos(shownRepos),
			Truncated: in.isTruncated || body.full,
		},
	}
}

type defBlockInput struct {
	symbol            string
	def               scipstore.Definition
	isVersionFallback bool
	snippet           snippetFile
	limits            Limits
}

func formatDefinitionBlock(in defBlockInput) []string {
	d := in.def
	loc := fmt.Sprintf("%s %s:%d:%d", d.Repo.Name, d.Path, int(d.Range.StartLine)+1, int(d.Range.StartCol)+1)
	if in.isVersionFallback {
		if d.Version != "" {
			loc += fmt.Sprintf(" [version fallback: %s]", d.Version)
		} else {
			loc += " [version fallback]"
		}
	}

	block := []string{loc}
	token := expectedSymbolToken(in.symbol, d.Symbol)
	showSnippet, driftNote := checkSnippetDrift(in.snippet, d.Repo.CommitSHA, int(d.Range.StartLine), token)
	if driftNote != "" {
		block = append(block, "("+driftNote+")")
	}
	if showSnippet {
		startLine, endLine := defSnippetWindow(d, len(in.snippet.lines))
		for n := startLine; n <= endLine; n++ {
			mark := "-"
			if n == int(d.Range.StartLine) {
				mark = ":"
			}
			text := strconv.Itoa(n+1) + mark
			if in.snippet.lines[n] != "" {
				text += " " + cutLine(in.snippet.lines[n], in.limits.LineBytes)
			}
			block = append(block, text)
		}
	}
	if !showSnippet && d.Doc != nil {
		if sig := strings.TrimSpace(d.Doc.Signature); sig != "" {
			for line := range strings.SplitSeq(sig, "\n") {
				block = append(block, "signature: "+cutLine(line, in.limits.LineBytes))
			}
		}
	}
	return block
}

func defSnippetWindow(d scipstore.Definition, totalLines int) (start, end int) {
	if totalLines <= 0 {
		return 0, -1
	}
	defLine := int(d.Range.StartLine)
	if d.EnclosingStart >= 0 && d.EnclosingEnd >= d.EnclosingStart {
		start = max(int(d.EnclosingStart), 0)
		end = min(int(d.EnclosingEnd), totalLines-1)
		if end-start+1 > maxDefSnippetLines {
			end = min(start+maxDefSnippetLines-1, totalLines-1)
		}
		if defLine < start || defLine > end {
			start = max(defLine-1, 0)
			end = min(defLine+2, totalLines-1)
		}
		return start, end
	}
	return max(defLine-1, 0), min(defLine+2, totalLines-1)
}
