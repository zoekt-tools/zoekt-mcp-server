package index

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

const (
	maxPluginPaths          = 2048
	maxPluginPathBytes      = 1 << 20
	maxPluginHits           = 100
	maxAnnotationFileBytes  = 1 << 20
	maxAnnotationTotalBytes = 16 << 20
	maxAnnotationsPerFile   = 64
	maxAnnotationKindBytes  = 32
	maxAnnotationLineBytes  = 2048
)

var (
	errBadRequest    = errors.New("invalid request")
	errBadResult     = errors.New("unexpected zoekt result")
	errBadAnnotation = errors.New("invalid annotation")
)

// IndexedHEAD identifies a repository and the exact commit indexed at HEAD.
type IndexedHEAD struct {
	Repo   string
	Commit string
}

// FileDigest identifies an indexed file by path, SHA-256 hex digest, and byte
// size without exposing raw file contents.
type FileDigest struct {
	Path   string
	SHA256 string
	Size   int
}

// Annotation marks a single-line byte range [Start, End) within a file.
type Annotation struct {
	Start int
	End   int
	Kind  string
}

// FileSearchRequest scopes a search to an explicit set of paths at one indexed
// repository HEAD.
type FileSearchRequest struct {
	HEAD     IndexedHEAD
	Paths    []string
	Query    string
	MaxFiles int
	Annotate func(context.Context, []FileDigest) (map[string][]Annotation, error)
}

// HEAD resolves the indexed HEAD commit for repo inside the View's scope. A
// repository outside the scope returns ErrNotFound without contacting Zoekt.
func (v View) HEAD(ctx context.Context, repo, revision string) (IndexedHEAD, error) {
	if repo == "" || !v.scope.Contains(repo) {
		return IndexedHEAD{}, ErrNotFound
	}

	repos, err := v.list(ctx, query.NewRepoSet(repo))
	if err != nil {
		return IndexedHEAD{}, err
	}

	commit, ok := resolveHEAD(repos, repo)
	if !ok {
		return IndexedHEAD{}, ErrNotFound
	}

	if revision != "" {
		err := checkRev(repos, "revision ", revision)
		if err != nil {
			return IndexedHEAD{}, err
		}
	}

	return IndexedHEAD{Repo: repo, Commit: commit}, nil
}

// ParseFileSearchQuery parses a keyword query for SearchFiles and rejects
// filters that could alter repository, revision, symbol mode, or match count.
func ParseFileSearchQuery(text string) (Keyword, error) {
	k, err := ParseKeyword(text)
	if err != nil {
		return Keyword{}, err
	}

	switch {
	case k.rev != "":
		return Keyword{}, queryError("rev: is not supported in file search")
	case hasRepoAtom(k.expr):
		return Keyword{}, queryError("repo: is not supported in file search")
	case k.Symbols():
		return Keyword{}, queryError("type:symbol is not supported in file search")
	case k.Count() > 0:
		return Keyword{}, queryError("count: is not supported in file search")
	}

	return k, nil
}

func hasRepoAtom(q query.Q) bool {
	found := false

	query.VisitAtoms(q, func(atom query.Q) {
		if _, ok := atom.(*query.Repo); ok {
			found = true
		}
	})

	return found
}

// SearchFiles searches a fixed set of paths at a verified indexed HEAD and
// optionally merges single-line annotations resolved from file digests.
func (v View) SearchFiles(ctx context.Context, req FileSearchRequest, w Want) (Hits, error) {
	hasRepo := req.HEAD.Repo != "" && v.scope.Contains(req.HEAD.Repo)
	if !hasRepo || !validCommitHex(req.HEAD.Commit) {
		return Hits{}, ErrNotFound
	}

	if req.MaxFiles < 0 {
		return Hits{}, fmt.Errorf("file search: %w: max files must not be negative", errBadRequest)
	}

	pathSet, err := validatePaths(req.Paths)
	if err != nil {
		return Hits{}, err
	}

	var kw Keyword
	if req.Query != "" {
		kw, err = ParseFileSearchQuery(req.Query)
		if err != nil {
			return Hits{}, err
		}
	}

	if len(pathSet) == 0 {
		return Hits{}, nil
	}

	limit := fileSearchLimit(w.Files, req.MaxFiles)

	res, err := v.search(ctx, fileSearchQuery(req.HEAD.Repo, pathSet, kw), zoekt.SearchOptions{
		Whole:                req.Annotate != nil,
		MaxDocDisplayCount:   limit,
		MaxMatchDisplayCount: w.Matches,
		NumContextLines:      w.ContextLines,
	})
	if err != nil {
		return Hits{}, err
	}

	err = v.stillHEAD(ctx, req.HEAD)
	if err != nil {
		return Hits{}, err
	}

	err = verifyFileSearchResult(
		res,
		req,
		pathSet,
		limit,
	)
	if err != nil {
		return Hits{}, err
	}

	h := resultHits(res)
	if req.Annotate != nil && len(res.Files) > 0 {
		batch := annotationBatch{
			annotate:     req.Annotate,
			files:        res.Files,
			contextLines: w.ContextLines,
		}

		err := applyAnnotations(ctx, batch, &h)
		if err != nil {
			return Hits{}, err
		}
	}

	return h, nil
}

// fileSearchQuery restricts kw, which is empty without a query, to paths at
// the indexed HEAD of repo.
func fileSearchQuery(repo string, paths map[string]struct{}, kw Keyword) query.Q {
	parts := []query.Q{
		query.NewRepoSet(repo),
		defaultBranch(),
		&query.FileNameSet{Set: paths},
	}
	if kw.expr != nil {
		parts = append(parts, kw.expr)
	}

	return query.NewAnd(parts...)
}

func fileSearchLimit(wantFiles, maxFiles int) int {
	limit := wantFiles
	if limit <= 0 {
		limit = maxPluginHits
	}

	if maxFiles > 0 {
		limit = min(limit, maxFiles)
	}

	return min(limit, maxPluginHits)
}

// stillHEAD checks after a search that head is still the indexed HEAD, so the
// results cannot come from a newer commit.
func (v View) stillHEAD(ctx context.Context, head IndexedHEAD) error {
	repos, err := v.list(ctx, query.NewRepoSet(head.Repo))
	if err != nil {
		return err
	}

	if commit, ok := resolveHEAD(repos, head.Repo); !ok || commit != head.Commit {
		return ErrNotFound
	}

	return nil
}

func resolveHEAD(repos []Repo, repo string) (string, bool) {
	if len(repos) != 1 || repos[0].Name != repo {
		return "", false
	}

	var commit string

	count := 0

	for _, b := range repos[0].Branches {
		if b.Name == headBranch {
			commit = b.Version
			count++
		}
	}

	if count != 1 || !validCommitHex(commit) {
		return "", false
	}

	return commit, true
}

func validCommitHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}

	for i := range len(s) {
		c := s[i]
		isDigit := c >= '0' && c <= '9'

		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}

	return true
}

func validatePaths(paths []string) (map[string]struct{}, error) {
	if len(paths) > maxPluginPaths {
		return nil, fmt.Errorf("file search: %w: too many paths (%d > %d)", errBadRequest, len(paths), maxPluginPaths)
	}

	totalBytes := 0

	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		totalBytes += len(p)
		if totalBytes > maxPluginPathBytes {
			return nil, fmt.Errorf("file search: %w: total path bytes exceed %d", errBadRequest, maxPluginPathBytes)
		}

		if !validRelPath(p) {
			return nil, fmt.Errorf("file search: %w: invalid path %q", errBadRequest, p)
		}

		set[p] = struct{}{}
	}

	return set, nil
}

func validRelPath(p string) bool {
	if p == "" || !utf8.ValidString(p) {
		return false
	}

	hasForbiddenChars := strings.HasPrefix(p, "/") ||
		strings.ContainsRune(p, '\\') ||
		strings.ContainsFunc(p, unicode.IsControl)
	if hasForbiddenChars {
		return false
	}

	if path.Clean(p) != p {
		return false
	}

	escapesRoot := p == "." || p == ".." || strings.HasPrefix(p, "../")

	return !escapesRoot
}

func verifyFileSearchResult(
	res *zoekt.SearchResult,
	req FileSearchRequest,
	pathSet map[string]struct{},
	limit int,
) error {
	if len(res.Files) > limit {
		return fmt.Errorf("file search: %w: zoekt returned %d files, exceeding limit %d", errBadResult, len(res.Files), limit)
	}

	totalContent := 0

	for _, f := range res.Files {
		if f.Repository != req.HEAD.Repo {
			return fmt.Errorf("file search: %w: unexpected repository %q", errBadResult, f.Repository)
		}

		if f.Version != req.HEAD.Commit {
			return fmt.Errorf("file search: %w: file %q version mismatch", errBadResult, f.FileName)
		}

		if _, ok := pathSet[f.FileName]; !ok {
			return fmt.Errorf("file search: %w: unexpected path %q", errBadResult, f.FileName)
		}

		if f.SubRepositoryName != "" || f.SubRepositoryPath != "" {
			return fmt.Errorf("file search: %w: subrepository file %q is not supported", errBadResult, f.FileName)
		}

		if len(f.Branches) > 0 && f.Branches[0] != headBranch {
			return fmt.Errorf("file search: %w: file %q returned non-head branch %q", errBadResult, f.FileName, f.Branches[0])
		}

		if req.Annotate != nil {
			if len(f.Content) > maxAnnotationFileBytes {
				return fmt.Errorf("file search: %w: file %q exceeds %d bytes", errBadResult, f.FileName, maxAnnotationFileBytes)
			}

			totalContent += len(f.Content)
			if totalContent > maxAnnotationTotalBytes {
				return fmt.Errorf("file search: %w: total content exceeds %d bytes", errBadResult, maxAnnotationTotalBytes)
			}
		}
	}

	return nil
}

type annotationBatch struct {
	annotate     func(context.Context, []FileDigest) (map[string][]Annotation, error)
	files        []zoekt.FileMatch
	contextLines int
}

func applyAnnotations(ctx context.Context, batch annotationBatch, h *Hits) error {
	digests := make([]FileDigest, len(batch.files))

	returned := make(map[string]bool, len(batch.files))
	for i, f := range batch.files {
		sum := sha256.Sum256(f.Content)
		digests[i] = FileDigest{
			Path:   f.FileName,
			SHA256: hex.EncodeToString(sum[:]),
			Size:   len(f.Content),
		}
		returned[f.FileName] = true
	}

	annotationsByFile, err := batch.annotate(ctx, digests)
	if err != nil {
		return err
	}

	for p := range annotationsByFile {
		if !returned[p] {
			return fmt.Errorf("file search: %w: unrequested path %q", errBadAnnotation, p)
		}
	}

	for i, f := range batch.files {
		annotations := annotationsByFile[f.FileName]
		if len(annotations) == 0 {
			continue
		}

		if len(annotations) > maxAnnotationsPerFile {
			return fmt.Errorf(
				"file search: %w: too many for %q (%d > %d)",
				errBadAnnotation,
				f.FileName,
				len(annotations),
				maxAnnotationsPerFile,
			)
		}

		added, err := mergeFileAnnotations(
			&h.Files[i],
			f.Content,
			annotations,
			batch.contextLines,
		)
		if err != nil {
			return err
		}

		h.MatchCount += added
	}

	return nil
}

func mergeFileAnnotations(file *File, content []byte, annotations []Annotation, contextLines int) (int, error) {
	lexicalByLine := make(map[int]Match, len(file.Matches))
	for _, m := range file.Matches {
		lexicalByLine[m.Line] = m
	}

	merged := make([]Match, 0, len(annotations)+len(file.Matches))
	annotatedLineIdx := make(map[int]int, len(annotations))
	seenAnnotation := make(map[Annotation]bool, len(annotations))
	added := 0

	for _, a := range annotations {
		err := validateAnnotation(a, content)
		if err != nil {
			return 0, fmt.Errorf("file search: %s: %w", file.Path, err)
		}

		if seenAnnotation[a] {
			continue
		}

		seenAnnotation[a] = true

		lineNum, text, before, after := extractLineWithContext(content, a.Start, contextLines)
		if idx, exists := annotatedLineIdx[lineNum]; exists {
			if merged[idx].Kind == "" && a.Kind != "" {
				merged[idx].Kind = a.Kind
			}

			continue
		}

		annotatedLineIdx[lineNum] = len(merged)

		if existing, exists := lexicalByLine[lineNum]; exists {
			if existing.Kind == "" && a.Kind != "" {
				existing.Kind = a.Kind
			}

			merged = append(merged, existing)

			continue
		}

		merged = append(merged, Match{
			Line:   lineNum,
			Text:   text,
			Before: before,
			After:  after,
			Kind:   a.Kind,
		})
		added++
	}

	for _, m := range file.Matches {
		if _, annotated := annotatedLineIdx[m.Line]; !annotated {
			merged = append(merged, m)
		}
	}

	file.Matches = merged

	return added, nil
}

func validateAnnotation(a Annotation, content []byte) error {
	isValidRange := a.Start >= 0 && a.Start < a.End && a.End <= len(content)
	if !isValidRange {
		return fmt.Errorf("%w: range [%d,%d) out of bounds for %d bytes", errBadAnnotation, a.Start, a.End, len(content))
	}

	if bytes.ContainsAny(content[a.Start:a.End], "\r\n") {
		return fmt.Errorf("%w: range [%d,%d) must be single-line", errBadAnnotation, a.Start, a.End)
	}

	if len(a.Kind) > maxAnnotationKindBytes {
		return fmt.Errorf("%w: kind exceeds %d bytes", errBadAnnotation, maxAnnotationKindBytes)
	}

	for i := range len(a.Kind) {
		if !validAnnotationKindByte(a.Kind[i]) {
			return fmt.Errorf("%w: kind %q contains invalid character", errBadAnnotation, a.Kind)
		}
	}

	return nil
}

func validAnnotationKindByte(c byte) bool {
	isLower := c >= 'a' && c <= 'z'
	isUpper := c >= 'A' && c <= 'Z'
	isDigit := c >= '0' && c <= '9'
	isPunct := c == '_' || c == '.' || c == '-'

	return isLower || isUpper || isDigit || isPunct
}

func extractLineWithContext(content []byte, offset, contextLines int) (int, string, []string, []string) {
	nl := []byte{'\n'}
	prefix := content[:offset]
	lineNum := 1 + bytes.Count(prefix, nl)

	prevLines, _, hasPrev := bytes.CutLast(prefix, nl)

	lineStart := 0
	if hasPrev {
		lineStart = len(prevLines) + 1
	}

	lineSuffix, rest, _ := bytes.Cut(content[offset:], nl)
	lineEnd := offset + len(lineSuffix)

	text := annotationLineText(content[lineStart:lineEnd])
	if contextLines <= 0 {
		return lineNum, text, nil, nil
	}

	var before, after []string

	for range contextLines {
		if !hasPrev {
			break
		}

		var line []byte

		prevLines, line, hasPrev = bytes.CutLast(prevLines, nl)
		if !hasPrev {
			line = prevLines
		}

		before = append(before, annotationLineText(line))
	}

	slices.Reverse(before)

	for range contextLines {
		if len(rest) == 0 {
			break
		}

		line, tail, _ := bytes.Cut(rest, nl)
		after = append(after, annotationLineText(line))
		rest = tail
	}

	return lineNum, text, before, after
}

func annotationLineText(b []byte) string {
	b = bytes.TrimSuffix(b, []byte{'\r'})
	if len(b) > maxAnnotationLineBytes {
		cut := maxAnnotationLineBytes
		for cut > 0 && !utf8.RuneStart(b[cut]) {
			cut--
		}

		b = b[:cut]
	}

	if !utf8.Valid(b) {
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}

	return string(b)
}
