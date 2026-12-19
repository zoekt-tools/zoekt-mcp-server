package index

import (
	"bytes"
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/grafana/regexp"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

const (
	maxProviderTerms        = 64
	maxProviderTermsBytes   = 8192
	maxProviderPaths        = 2048
	maxProviderPathsBytes   = 1 << 20
	maxProviderHits         = 100
	maxProviderBlob         = 1 << 20
	maxProviderBlobs        = 16 << 20
	maxProviderAnchors      = 64
	maxProviderSnippetBytes = 2048
)

// KeywordProvider supplies candidate paths and source offsets only. It does
// not get an index client, caller-selected repository metadata, or ranking
// options. RecognizesKeywordTerm must be pure and must not read repository data.
type KeywordProvider interface {
	RecognizesKeywordTerm(word string) bool
	PrepareKeyword(context.Context, IndexedHEAD, []string) (KeywordSelection, error)
	KeywordHelp() string
}

// IndexedHEAD identifies one authorized repository and its full indexed commit.
type IndexedHEAD struct{ Repo, Revision string }

// KeywordAnchor marks a half-open byte range on one line of verified content.
type KeywordAnchor struct {
	Start, End int
	Kind       string
}

// KeywordSelection provides candidate paths and evidence for one authorized search.
type KeywordSelection struct {
	Paths   []string
	Partial bool
	// Anchors verifies the indexed content digest before returning offsets.
	// It cannot supply snippet text, a backend query, or ranking metadata.
	Anchors func(path string, content []byte) ([]KeywordAnchor, error)
}

// SuffixRequest binds parsed provider terms to an exact repository.
type SuffixRequest struct {
	Repo  string
	Terms []string
}

// ParseKeywordWithProvider recognizes only a terminal suffix of unquoted
// provider atoms. No explicit boolean syntax is accepted for provider queries;
// with no provider atoms, the ordinary keyword syntax remains unchanged.
func ParseKeywordWithProvider(text string, p KeywordProvider) (Keyword, *SuffixRequest, error) {
	if !utf8.ValidString(text) {
		return Keyword{}, nil, queryError("query is not valid UTF-8")
	}
	toks, err := lex(text, p)
	if err != nil {
		return Keyword{}, nil, err
	}
	start := slices.IndexFunc(toks, func(t token) bool { return t.kind == tAtom && t.atom == aSuffix })
	if start < 0 {
		k, err := parseKeywordTokens(toks)
		return k, nil, err
	}
	if len(toks)-start > maxProviderTerms {
		return Keyword{}, nil, queryError("too many keyword suffix terms")
	}
	terms := make([]string, 0, len(toks)-start)
	total := 0
	for _, t := range toks[start:] {
		if t.kind != tAtom || t.atom != aSuffix {
			return Keyword{}, nil, queryError("keyword suffix terms must be positive, unquoted, and last")
		}
		total += len(t.value)
		if total > maxProviderTermsBytes || strings.ContainsAny(t.value, "()\x00") {
			return Keyword{}, nil, queryError("invalid keyword suffix term")
		}
		terms = append(terms, t.value)
	}
	repo := ""
	for _, t := range toks[:start] {
		if t.kind != tAtom {
			return Keyword{}, nil, queryError("keyword suffix terms do not support boolean operators or groups")
		}
		if t.atom == aFilter && t.key == "repo" {
			if repo != "" {
				return Keyword{}, nil, queryError("keyword suffix terms require one exact repo: filter")
			}
			repo = exactKeywordRepo(t.value)
			if repo == "" {
				return Keyword{}, nil, queryError("keyword suffix terms require a canonical exact repo: filter")
			}
		}
	}
	if repo == "" {
		return Keyword{}, nil, queryError("keyword suffix terms require one exact repo: filter")
	}
	k, err := parseKeywordTokens(toks[:start])
	if err != nil {
		return Keyword{}, nil, err
	}
	if k.Symbols() {
		return Keyword{}, nil, queryError("keyword suffix terms do not support type:symbol")
	}
	k.suffix = &SuffixRequest{Repo: repo, Terms: terms}
	return k, &SuffixRequest{Repo: repo, Terms: slices.Clone(terms)}, nil
}

func exactKeywordRepo(expr string) string {
	if len(expr) < 3 || expr[0] != '^' || expr[len(expr)-1] != '$' {
		return ""
	}
	inner := expr[1 : len(expr)-1]
	var lit strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' {
			i++
			if i == len(inner) {
				return ""
			}
		}
		lit.WriteByte(inner[i])
	}
	s := lit.String()
	if len(s) > 1024 || s == "" || regexp.QuoteMeta(s) != inner || strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return ""
	}
	return s
}

func exactIndexedHead(repos []Repo, repo string) (IndexedHEAD, error) {
	if len(repos) != 1 || repos[0].Name != repo {
		return IndexedHEAD{}, ErrNotFound
	}
	rev := ""
	for _, b := range repos[0].Branches {
		if b.Name != "HEAD" {
			continue
		}
		if rev != "" || (len(b.Version) != 40 && len(b.Version) != 64) || strings.Trim(b.Version, "0123456789abcdef") != "" {
			return IndexedHEAD{}, ErrNotFound
		}
		rev = b.Version
	}
	if rev == "" {
		return IndexedHEAD{}, ErrNotFound
	}
	return IndexedHEAD{Repo: repo, Revision: rev}, nil
}

func validatedPaths(paths []string) (map[string]struct{}, error) {
	if len(paths) > maxProviderPaths {
		return nil, errors.New("keyword provider returned too many paths")
	}
	s := make(map[string]struct{}, len(paths))
	total := 0
	for _, p := range paths {
		total += len(p)
		if total > maxProviderPathsBytes || p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") ||
			path.IsAbs(p) || path.Clean(p) != p || !utf8.ValidString(p) ||
			strings.ContainsRune(p, '\\') || strings.IndexFunc(p, unicode.IsControl) >= 0 {
			return nil, errors.New("keyword provider returned an invalid path set")
		}
		s[p] = struct{}{}
	}
	return s, nil
}

// SearchWithProvider applies file and repository constraints before the
// backend's display limit. A deployment must serve a single, consistent HEAD
// generation per repository during a query; mixed generations fail closed if
// reflected in List or returned search results. Zoekt cannot version-filter
// by arbitrary commit hash inside a search request.
func (v View) SearchWithProvider(ctx context.Context, k Keyword, req *SuffixRequest, p KeywordProvider, w Want) (Hits, error) {
	if req == nil {
		return v.Search(ctx, k, w)
	}
	if !v.scope.Contains(req.Repo) {
		return Hits{}, nil
	}
	if p == nil || k.suffix == nil || req.Repo != k.suffix.Repo || !slices.Equal(req.Terms, k.suffix.Terms) {
		return Hits{}, queryError("keyword suffix request does not match parsed query")
	}
	repoQ := query.NewRepoSet(req.Repo)
	repos, err := v.list(ctx, repoQ)
	if err != nil {
		return Hits{}, err
	}
	if len(repos) == 0 {
		return Hits{}, nil
	}
	head, err := exactIndexedHead(repos, req.Repo)
	if err != nil {
		return Hits{}, err
	}
	if k.rev != "" {
		if err := checkRev(repos, "rev:", k.rev); err != nil {
			return Hits{}, err
		}
	}
	selection, err := p.PrepareKeyword(ctx, head, slices.Clone(k.suffix.Terms))
	if err != nil {
		return Hits{}, err
	}
	paths, err := validatedPaths(selection.Paths)
	if err != nil {
		return Hits{}, err
	}
	if len(paths) == 0 {
		return Hits{ProviderPartial: selection.Partial}, nil
	}
	if selection.Anchors == nil {
		return Hits{}, errors.New("keyword provider did not supply source validation")
	}
	limit := w.Files
	if limit <= 0 || limit > maxProviderHits {
		limit = maxProviderHits
	}
	q := query.NewAnd(repoQ, defaultBranch(), &query.FileNameSet{Set: paths}, k.expr)
	res, err := v.search(ctx, q, zoekt.SearchOptions{Whole: true, MaxDocDisplayCount: limit, MaxMatchDisplayCount: w.Matches, NumContextLines: w.ContextLines})
	if err != nil {
		return Hits{}, err
	}
	if len(res.Files) > limit {
		return Hits{}, errors.New("zoekt returned too many files")
	}
	total := 0
	for _, f := range res.Files {
		_, permitted := paths[f.FileName]
		if !permitted || f.Repository != head.Repo || f.Version != head.Revision ||
			f.SubRepositoryName != "" || f.SubRepositoryPath != "" ||
			len(f.Branches) > 0 && f.Branches[0] != "HEAD" {
			return Hits{}, errors.New("zoekt returned a file outside the selected indexed HEAD")
		}
		total += len(f.Content)
		if len(f.Content) > maxProviderBlob || total > maxProviderBlobs {
			return Hits{}, errors.New("zoekt source exceeds provider evidence limits")
		}
	}
	// A refresh observed between List and Search must not masquerade as an
	// exact semantic zero, even if the search returned no files to validate.
	after, err := v.list(ctx, repoQ)
	if err != nil {
		return Hits{}, err
	}
	if fresh, err := exactIndexedHead(after, req.Repo); err != nil || head != fresh {
		return Hits{}, ErrNotFound
	}
	h := resultHits(res)
	h.ProviderPartial = selection.Partial
	h.Partial = h.Partial || w.Files > maxProviderHits && res.FileCount > limit
	for i, f := range res.Files {
		anchors, err := selection.Anchors(f.FileName, bytes.Clone(f.Content))
		if err != nil {
			return Hits{}, err
		}
		if len(anchors) > maxProviderAnchors {
			return Hits{}, errors.New("keyword provider returned too many anchors")
		}
		matches := make([]Match, 0, len(anchors)+len(h.Files[i].Matches))
		anchoredLines := make(map[int]bool, len(anchors))
		seen := make(map[KeywordAnchor]bool, len(anchors))
		for _, a := range anchors {
			if seen[a] {
				continue
			}
			seen[a] = true
			m, err := providerMatch(f.Content, a)
			if err != nil {
				return Hits{}, err
			}
			anchoredLines[m.Line] = true
			matches = append(matches, m)
		}
		for _, m := range h.Files[i].Matches {
			if !anchoredLines[m.Line] {
				matches = append(matches, m)
			}
		}
		h.Files[i].Matches = matches
	}
	return h, nil
}

func providerMatch(content []byte, a KeywordAnchor) (Match, error) {
	if a.Start < 0 || a.End <= a.Start || a.End > len(content) || len(a.Kind) > 32 ||
		strings.IndexFunc(a.Kind, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.'
		}) >= 0 {
		return Match{}, errors.New("invalid keyword provider anchor")
	}
	start := bytes.LastIndexByte(content[:a.Start], '\n') + 1
	end := len(content)
	if at := bytes.IndexByte(content[a.Start:], '\n'); at >= 0 {
		end = a.Start + at
	}
	if a.End > end {
		return Match{}, errors.New("keyword provider anchor crosses source lines")
	}
	line := 1 + bytes.Count(content[:start], []byte{'\n'})
	if end-start > maxProviderSnippetBytes {
		start = max(start, a.Start-maxProviderSnippetBytes/2)
		end = min(end, start+maxProviderSnippetBytes)
	}
	// Truncation or malformed source may split an encoded character.
	text := strings.ToValidUTF8(strings.TrimSuffix(string(content[start:end]), "\r"), "�")
	return Match{Line: line, Text: text, Kind: a.Kind}, nil
}
