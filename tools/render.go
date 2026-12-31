package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

// headerFooterBytes is kept free inside OutputBytes, because the header and
// footer are written after the body is fitted.
const headerFooterBytes = 512

type budget struct {
	b    strings.Builder
	max  int
	full bool
}

func newBudget(l Limits) *budget { return &budget{max: max(l.OutputBytes-headerFooterBytes, 0)} }

func (b *budget) add(lines ...string) bool {
	if b.full {
		return false
	}
	n := 0
	for _, l := range lines {
		n += len(l) + 1
	}
	if b.b.Len()+n > b.max {
		b.full = true
		return false
	}
	for _, l := range lines {
		b.b.WriteString(l)
		b.b.WriteByte('\n')
	}
	return true
}

func cutLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s [cut %d bytes]", s[:cut], len(s)-cut)
}

// echoBytes bounds a model-supplied string quoted in a reply, so two quotes
// and the fixed text still fit in headerFooterBytes.
const echoBytes = 160

func echo(s string) string { return cutLine(s, echoBytes) }

func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, strings.TrimRight(p, "\n"))
		}
	}
	return strings.Join(out, "\n\n")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func auditRepos(repos []string) []string {
	if len(repos) == 0 {
		return nil
	}
	out := slices.Compact(slices.Sorted(slices.Values(repos)))
	return out[:min(len(out), maxAuditRepos)]
}

func renderHits(h index.Hits, l Limits, perFile int, notes ...string) reply {
	if len(h.Files) == 0 {
		if h.Partial {
			return reply{
				text:  join("No matches before Zoekt stopped early at a time or match limit. Narrow the query.", strings.Join(notes, "\n")),
				facts: Facts{Truncated: true},
			}
		}
		return reply{text: join("No matches.", strings.Join(notes, "\n"))}
	}
	body := newBudget(l)
	var shown []string
	clipped := false
	for _, f := range h.Files {
		block, hidden := fileBlock(f, l, perFile)
		if !body.add(block...) {
			break
		}
		body.add("")
		shown = append(shown, f.Repo)
		clipped = clipped || hidden
	}

	header := fmt.Sprintf("%s in %s.", plural(h.MatchCount, "match", "matches"), plural(h.FileCount, "file", "files"))
	var footer []string
	if len(shown) < h.FileCount {
		footer = append(footer, fmt.Sprintf("Showing %d of %d files. Narrow the query, for example with repo: or file:, to see the rest.", len(shown), h.FileCount))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	if h.Partial {
		footer = append(footer, "Zoekt stopped early at a time or match limit, so the counts are lower bounds.")
	}
	footer = append(footer, notes...)
	return reply{
		text: join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{
			Results:   len(shown),
			Repos:     auditRepos(shown),
			Truncated: len(shown) < h.FileCount || body.full || h.Partial || clipped,
		},
	}
}

type shownLine struct {
	text  string
	match bool
	kind  string
}

func fileBlock(f index.File, l Limits, perFile int) (block []string, hidden bool) {
	block = []string{f.Repo + " " + f.Path}
	if len(f.Matches) == 0 {
		if f.NameMatch {
			block = append(block, "(the path matches)")
		}
		return block, false
	}
	picked := f.Matches[:min(len(f.Matches), perFile)]
	lines := map[int]shownLine{}
	context := func(n int, text string) {
		if _, ok := lines[n]; !ok {
			lines[n] = shownLine{text: text}
		}
	}
	for _, m := range picked {
		for i, text := range m.Before {
			context(m.Line-len(m.Before)+i, text)
		}
		lines[m.Line] = shownLine{text: m.Text, match: true, kind: m.Kind}
		for i, text := range m.After {
			context(m.Line+1+i, text)
		}
	}
	prev := 0
	for _, n := range slices.Sorted(maps.Keys(lines)) {
		if n < 1 {
			continue
		}
		if prev != 0 && n > prev+1 {
			block = append(block, "--")
		}
		line := lines[n]
		mark := "-"
		if line.match {
			mark = ":"
		}
		text := fmt.Sprintf("%d%s", n, mark)
		if line.text != "" {
			text += " " + cutLine(line.text, l.LineBytes)
		}
		if line.kind != "" {
			text += "  [" + line.kind + "]"
		}
		block = append(block, text)
		prev = n
	}
	if rest := len(f.Matches) - len(picked); rest > 0 {
		block = append(block, fmt.Sprintf("... %s in this file", plural(rest, "more matching line", "more matching lines")))
		return block, true
	}
	return block, false
}

func splitLines(content []byte) []string {
	s := strings.TrimSuffix(string(content), "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

func shortCommit(v string) string { return v[:min(len(v), 7)] }

func renderDoc(doc index.Doc, lines []string, start, end int, l Limits, historical bool) reply {
	revision := "HEAD " + shortCommit(doc.Version)
	if historical {
		revision = doc.Version
	}
	header := fmt.Sprintf("%s %s at %s, %s.", doc.Repo, doc.Path, revision, plural(len(lines), "line", "lines"))
	facts := Facts{Repos: []string{doc.Repo}}
	if len(lines) == 0 {
		return reply{text: header, facts: facts}
	}
	body := newBudget(l)
	last := start - 1
	for n := start; n <= end; n++ {
		if !body.add(fmt.Sprintf("%d: %s", n, cutLine(lines[n-1], l.LineBytes))) {
			break
		}
		last = n
	}
	facts.Results = last - start + 1
	footer := ""
	switch {
	case last < len(lines):
		footer = fmt.Sprintf("Showing lines %d-%d of %d. Continue with startLine=%d.", start, last, len(lines), last+1)
	case start > 1:
		footer = fmt.Sprintf("Showing lines %d-%d of %d.", start, last, len(lines))
	}
	facts.Truncated = start > 1 || last < len(lines)
	return reply{text: join(header, body.b.String(), footer), facts: facts}
}

func where(repo, prefix string) string {
	if prefix == "" {
		return echo(repo)
	}
	return fmt.Sprintf("%s under %s", echo(repo), echo(prefix))
}

func noPaths(repo, prefix string) reply {
	if prefix == "" {
		return reply{text: fmt.Sprintf("No indexed files in %s. Check the repository name with list_repos.", echo(repo))}
	}
	return reply{text: fmt.Sprintf("No indexed files in %s. Check the path with list_files on its parent directory.", where(repo, prefix))}
}

func renderPaths(repo, prefix string, p index.Paths, l Limits) reply {
	if len(p.Paths) == 0 {
		return noPaths(repo, prefix)
	}
	body := newBudget(l)
	shown := 0
	for _, path := range p.Paths[:min(len(p.Paths), l.Entries)] {
		if !body.add(path) {
			break
		}
		shown++
	}
	header := fmt.Sprintf("%s in %s at HEAD.", plural(p.Total, "file", "files"), where(repo, prefix))
	var footer []string
	switch {
	case len(p.Paths) < p.Total:
		footer = append(footer, fmt.Sprintf("Showing %d of %d paths. The repository has too many to sort, so these are not the first ones; list a subdirectory.", shown, p.Total))
	case shown < p.Total:
		footer = append(footer, fmt.Sprintf("Showing the first %d of %d paths. List a subdirectory to see the rest.", shown, p.Total))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	if p.Partial {
		footer = append(footer, "Zoekt stopped early at a time or match limit, so the count is a lower bound.")
	}
	return reply{
		text:  join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{Results: shown, Repos: []string{repo}, Truncated: shown < p.Total || p.Partial},
	}
}

func renderDir(repo, prefix string, dirs, files []string, p index.Paths, l Limits) reply {
	entries := slices.Concat(dirs, files)
	if len(entries) == 0 {
		return noPaths(repo, prefix)
	}
	body := newBudget(l)
	shown := 0
	for _, e := range entries[:min(len(entries), l.Entries)] {
		if !body.add(e) {
			break
		}
		shown++
	}
	var counts []string
	if len(dirs) > 0 {
		counts = append(counts, plural(len(dirs), "directory", "directories"))
	}
	if len(files) > 0 {
		counts = append(counts, plural(len(files), "file", "files"))
	}
	header := fmt.Sprintf("%s in %s at HEAD.", strings.Join(counts, " and "), where(repo, prefix))
	var footer []string
	if shown < len(entries) {
		footer = append(footer, fmt.Sprintf("Showing the first %d of %d entries. List a subdirectory to see the rest.", shown, len(entries)))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	incomplete := len(p.Paths) < p.Total || p.Partial
	if incomplete {
		footer = append(footer, fmt.Sprintf("%d files are under this path, more than Zoekt returns at once, so this listing may miss entries. List a subdirectory.", p.Total))
	}
	return reply{
		text:  join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{Results: shown, Repos: []string{repo}, Truncated: shown < len(entries) || incomplete},
	}
}

type scipRepoStatus struct {
	isEnabled bool
	repos     map[string]scipstore.RepoInfo
}

type repoRenderInput struct {
	repos  []index.Repo
	scip   scipRepoStatus
	match  string
	limit  int
	limits Limits
}

func renderRepos(in repoRenderInput) reply {
	if len(in.repos) == 0 {
		if in.match != "" {
			return reply{text: fmt.Sprintf("No repositories contain %s.", echo(in.match))}
		}
		return reply{text: "No repositories."}
	}
	body := newBudget(in.limits)
	var shown []string
	for _, r := range in.repos[:min(len(in.repos), in.limit)] {
		branches := make([]string, len(r.Branches))
		var headCommit string
		for i, b := range r.Branches {
			branches[i] = b.Name + "@" + shortCommit(b.Version)
			if b.Name == "HEAD" {
				headCommit = b.Version
			}
		}
		line := r.Name + "  " + strings.Join(branches, ",")
		if r.DefaultBranch != "" {
			line += "  branch " + r.DefaultBranch
		}
		line += fmt.Sprintf("  %s  indexed %s", plural(r.Files, "file", "files"), r.IndexedAt.UTC().Format("2006-01-02 15:04 UTC"))
		if !r.HasSymbols {
			line += "  no symbols"
		}
		if in.scip.isEnabled {
			line += "  " + in.scip.format(r.Name, headCommit)
		}
		if !body.add(line) {
			break
		}
		shown = append(shown, r.Name)
	}
	header := plural(len(in.repos), "repository", "repositories") + "."
	if in.match != "" {
		header = fmt.Sprintf("%s %s.", plural(len(in.repos), "repository contains", "repositories contain"), echo(in.match))
	}
	var footer []string
	if len(shown) < len(in.repos) {
		footer = append(footer, fmt.Sprintf("Showing %d of %d. Raise limit, up to %d, or pass a longer query.", len(shown), len(in.repos), in.limits.Entries))
	}
	if body.full {
		footer = append(footer, "The output limit was reached.")
	}
	return reply{
		text:  join(header, body.b.String(), strings.Join(footer, "\n")),
		facts: Facts{Results: len(shown), Repos: auditRepos(shown), Truncated: len(shown) < len(in.repos)},
	}
}

func (s scipRepoStatus) format(repoName, headCommit string) string {
	sr, ok := s.repos[repoName]
	if !ok {
		return "no scip"
	}
	tag := "scip"
	if sr.CommitSHA != "" {
		tag = "scip@" + shortCommit(sr.CommitSHA)
	}
	if !commitsCompatible(headCommit, sr.CommitSHA) {
		tag += " (behind HEAD)"
	}
	return tag
}

func renderNoSymbol(searched []index.Repo) reply {
	without := reposWithoutSymbols(searched)
	var text string
	switch {
	case len(searched) == 0:
		text = "No repositories to search."
	case len(without) == len(searched):
		text = "No symbol data: the searched repositories were indexed without ctags, so type:symbol finds nothing in them. Search without type:symbol instead."
	case len(without) > 0:
		text = fmt.Sprintf("No matching symbol in the %s with symbol data. %s",
			plural(len(searched)-len(without), "repository", "repositories"), withoutSymbols(searched)[0])
	default:
		text = fmt.Sprintf("No matching symbol in %s.", plural(len(searched), "repository", "repositories"))
	}
	return reply{text: text}
}

func reposWithoutSymbols(repos []index.Repo) []string {
	var without []string
	for _, r := range repos {
		if !r.HasSymbols {
			without = append(without, r.Name)
		}
	}
	return without
}

// withoutSymbols is a note naming the repositories that type:symbol cannot
// search, or nothing.
func withoutSymbols(repos []index.Repo) []string {
	without := reposWithoutSymbols(repos)
	if len(without) == 0 {
		return nil
	}
	names := without[:min(len(without), 10)]
	more := ""
	if len(without) > len(names) {
		more = fmt.Sprintf(" and %d more", len(without)-len(names))
	}
	return []string{fmt.Sprintf("%s no symbol data, so a search without type:symbol may still find it there: %s%s.",
		plural(len(without), "repository has", "repositories have"), strings.Join(names, ", "), more)}
}
