package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	scippb "github.com/scip-code/scip/bindings/go/scip"
	"golang.org/x/sync/errgroup"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

// SCIP is a live-reloading read-only SCIP store handle for Host.SCIP.
type SCIP struct{ s *scipstore.Store }

// SCIPOptions configures OpenSCIPDir and OpenSCIPFile.
type SCIPOptions struct {
	// PollInterval controls how often OpenSCIPDir checks CURRENT.json. Default 1m.
	PollInterval time.Duration
	// CacheBytes caps the SQLite page cache. Default 32 MiB.
	CacheBytes int
	// Logger receives snapshot reload status. Nil uses slog.Default().
	Logger *slog.Logger
}

func (o SCIPOptions) toInternal() scipstore.Options {
	return scipstore.Options{
		PollInterval: o.PollInterval,
		CacheBytes:   o.CacheBytes,
		Logger:       o.Logger,
	}
}

// OpenSCIPDir opens a SCIP snapshot directory managed via CURRENT.json.
// Missing CURRENT.json is tolerated so servers can start before the first
// snapshot is published and pick it up via Run.
func OpenSCIPDir(ctx context.Context, path string, opts SCIPOptions) (*SCIP, error) {
	st, err := scipstore.OpenDir(ctx, path, opts.toInternal())
	if err != nil {
		return nil, err
	}
	return &SCIP{s: st}, nil
}

// OpenSCIPFile opens a single immutable SCIP SQLite file directly.
func OpenSCIPFile(ctx context.Context, path string, opts SCIPOptions) (*SCIP, error) {
	st, err := scipstore.OpenFile(ctx, path, opts.toInternal())
	if err != nil {
		return nil, err
	}
	return &SCIP{s: st}, nil
}

// Run polls CURRENT.json for new snapshots until ctx is canceled.
func (s *SCIP) Run(ctx context.Context) {
	if s == nil || s.s == nil {
		return
	}
	s.s.Run(ctx)
}

// Close retires the active snapshot and releases underlying handles.
func (s *SCIP) Close() error {
	if s == nil || s.s == nil {
		return nil
	}
	return s.s.Close()
}

func isSCIPFallbackErr(err error) bool {
	return errors.Is(err, scipstore.ErrNotFound) ||
		errors.Is(err, scipstore.ErrUnavailable) ||
		errors.Is(err, scipstore.ErrOutOfScope)
}

func commitsCompatible(a, b string) bool {
	return a == "" || b == "" || strings.EqualFold(a, b)
}

func commitsEqual(a, b string) bool {
	return a != "" && b != "" && strings.EqualFold(a, b)
}

type sourceAndSCIP struct {
	zoektDoc   index.Doc
	scipDoc    *scipstore.Document
	lines      []string
	zoektHash  uint64
	isFallback bool
}

func fetchSourceAndSCIP(ctx context.Context, c call, repo, path string) (sourceAndSCIP, error) {
	var (
		zoektDoc index.Doc
		zoektErr error
		scipDoc  *scipstore.Document
		scipErr  error
	)

	var wg sync.WaitGroup
	wg.Go(func() {
		zoektDoc, zoektErr = c.index.Read(ctx, repo, path)
	})
	if c.scip != nil {
		wg.Go(func() {
			scipDoc, scipErr = c.scip.Document(ctx, repo, path)
		})
	}
	wg.Wait()

	if errors.Is(zoektErr, index.ErrNotFound) {
		return sourceAndSCIP{}, fixable(
			"no file %s in %s at HEAD; list_files shows the paths and list_repos the repository names",
			echo(path), echo(repo),
		)
	}
	if zoektErr != nil {
		return sourceAndSCIP{}, zoektErr
	}
	if c.scip == nil || isSCIPFallbackErr(scipErr) {
		return sourceAndSCIP{zoektDoc: zoektDoc, isFallback: true}, nil
	}
	if scipErr != nil {
		return sourceAndSCIP{}, scipErr
	}
	return sourceAndSCIP{zoektDoc: zoektDoc, scipDoc: scipDoc}, nil
}

func resolveSymbolsInDocument(loaded *sourceAndSCIP, symbol string) []string {
	scipDoc := loaded.scipDoc
	loaded.zoektHash = scipstore.ContentHash(loaded.zoektDoc.Content)
	sameHash := scipDoc.ContentHash != 0 && scipDoc.ContentHash == loaded.zoektHash
	sameUnhashed := scipDoc.ContentHash == 0 && commitsCompatible(scipDoc.Repo.CommitSHA, loaded.zoektDoc.Version)
	canSlice := sameHash || sameUnhashed
	if canSlice {
		loaded.lines = splitLines(loaded.zoektDoc.Content)
	}

	displayNames := make(map[string]string, len(scipDoc.Proto.GetSymbols()))
	for _, si := range scipDoc.Proto.GetSymbols() {
		if si.GetSymbol() != "" && si.GetDisplayName() != "" {
			displayNames[si.GetSymbol()] = si.GetDisplayName()
		}
	}

	matcher := docSymbolMatcher{
		lines:        loaded.lines,
		enc:          scipDoc.Proto.GetPositionEncoding(),
		canSlice:     canSlice,
		displayNames: displayNames,
	}

	seen := make(map[string]struct{})
	var matched []string
	for _, occ := range scipDoc.Proto.GetOccurrences() {
		rawSym := occ.GetSymbol()
		if _, dup := seen[rawSym]; rawSym == "" || dup {
			continue
		}
		if matcher.matches(occ, rawSym, symbol) {
			seen[rawSym] = struct{}{}
			matched = append(matched, rawSym)
		}
	}
	return matched
}

type docSymbolMatcher struct {
	lines        []string
	enc          scippb.PositionEncoding
	canSlice     bool
	displayNames map[string]string
}

func (m *docSymbolMatcher) matches(occ *scippb.Occurrence, rawSym, target string) bool {
	if m.canSlice {
		if r, ok := occ.SourceRange(); ok &&
			r.Start.Line == r.End.Line &&
			r.Start.Line >= 0 &&
			int(r.Start.Line) < len(m.lines) {
			sliced, ok := sliceLineRange(m.lines[r.Start.Line], r.Start.Character, r.End.Character, m.enc)
			if ok && sliced == target {
				return true
			}
		}
	}
	if !scippb.IsLocalSymbol(rawSym) && scipDescriptorName(rawSym) == target {
		return true
	}
	if name, ok := m.displayNames[rawSym]; ok && name == target {
		return true
	}
	return false
}

func sliceLineRange(line string, startCol, endCol int32, enc scippb.PositionEncoding) (string, bool) {
	if startCol < 0 || endCol < startCol {
		return "", false
	}
	switch enc {
	case scippb.PositionEncoding_UTF16CodeUnitOffsetFromLineStart:
		return sliceByCodeUnits(line, startCol, endCol, func(r rune) int32 {
			if r > 0xFFFF {
				return 2
			}
			return 1
		})
	case scippb.PositionEncoding_UTF32CodeUnitOffsetFromLineStart:
		return sliceByCodeUnits(line, startCol, endCol, func(rune) int32 { return 1 })
	default:
		if int(endCol) > len(line) {
			return "", false
		}
		return line[startCol:endCol], true
	}
}

func sliceByCodeUnits(line string, startCol, endCol int32, width func(rune) int32) (string, bool) {
	startByte, endByte := -1, -1
	var units int32
	for i, r := range line {
		if units == startCol {
			startByte = i
		}
		if units == endCol {
			endByte = i
			break
		}
		units += width(r)
	}
	if startByte < 0 && units == startCol {
		startByte = len(line)
	}
	if endByte < 0 && units == endCol {
		endByte = len(line)
	}
	if startByte < 0 || endByte < startByte {
		return "", false
	}
	return line[startByte:endByte], true
}

func scipDescriptorName(rawSym string) string {
	parsed, err := scippb.ParseSymbol(rawSym)
	if err != nil || len(parsed.Descriptors) == 0 {
		return ""
	}
	return parsed.Descriptors[len(parsed.Descriptors)-1].Name
}

func expectedSymbolToken(querySymbol, rawSym string) string {
	return cmp.Or(scipDescriptorName(rawSym), querySymbol)
}

func lineHasSymbolToken(line, token string) bool {
	if token == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(token)
	lastRune, _ := utf8.DecodeLastRuneInString(token)
	checkBefore := isIdentRune(firstRune)
	checkAfter := isIdentRune(lastRune)

	for offset := 0; offset <= len(line)-len(token); {
		idx := strings.Index(line[offset:], token)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		beforeOK := !checkBefore || pos == 0
		if !beforeOK {
			prev, _ := utf8.DecodeLastRuneInString(line[:pos])
			beforeOK = !isIdentRune(prev)
		}
		end := pos + len(token)
		afterOK := !checkAfter || end == len(line)
		if !afterOK {
			next, _ := utf8.DecodeRuneInString(line[end:])
			afterOK = !isIdentRune(next)
		}
		if beforeOK && afterOK {
			return true
		}
		offset = pos + 1
	}
	return false
}

func isIdentRune(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

type fileKey struct {
	repo string
	path string
}

type snippetTarget struct {
	repo       string
	path       string
	scipCommit string
}

type snippetState uint8

const (
	snippetOmitted snippetState = iota
	snippetNotFound
	snippetFetched
)

type snippetFile struct {
	version   string
	lines     []string
	zoektHash uint64
	scipHash  uint64
	state     snippetState
}

const maxConcurrentSnippetFetches = 8

func fetchSnippetFiles(
	ctx context.Context,
	c call,
	targets []snippetTarget,
	loaded sourceAndSCIP,
) (map[fileKey]snippetFile, bool, error) {
	capHint := min(len(targets)+1, c.limits.SnippetFiles+1)
	out := make(map[fileKey]snippetFile, capHint)
	seen := make(map[fileKey]struct{}, capHint)
	if loaded.zoektDoc.Repo != "" && loaded.zoektDoc.Path != "" {
		preloadKey := fileKey{repo: loaded.zoektDoc.Repo, path: loaded.zoektDoc.Path}
		lines := loaded.lines
		if lines == nil {
			lines = splitLines(loaded.zoektDoc.Content)
		}
		zoektHash := loaded.zoektHash
		if zoektHash == 0 {
			zoektHash = scipstore.ContentHash(loaded.zoektDoc.Content)
		}
		var scipHash uint64
		if loaded.scipDoc != nil {
			scipHash = loaded.scipDoc.ContentHash
		}
		out[preloadKey] = snippetFile{
			version:   loaded.zoektDoc.Version,
			lines:     lines,
			zoektHash: zoektHash,
			scipHash:  scipHash,
			state:     snippetFetched,
		}
		seen[preloadKey] = struct{}{}
	}

	toFetch := make([]snippetTarget, 0, min(len(targets), c.limits.SnippetFiles))
	var omitted bool
	for _, t := range targets {
		k := fileKey{repo: t.repo, path: t.path}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		if len(toFetch) >= c.limits.SnippetFiles {
			omitted = true
			continue
		}
		toFetch = append(toFetch, t)
	}
	if len(toFetch) == 0 {
		return out, omitted, nil
	}

	results := make([]snippetFile, len(toFetch))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentSnippetFetches)
	for i, t := range toFetch {
		g.Go(func() error {
			doc, err := c.index.Read(gctx, t.repo, t.path)
			if errors.Is(err, index.ErrNotFound) {
				results[i] = snippetFile{state: snippetNotFound}
				return nil
			}
			if err != nil {
				return err
			}
			sf := snippetFile{
				version:   doc.Version,
				lines:     splitLines(doc.Content),
				zoektHash: scipstore.ContentHash(doc.Content),
				state:     snippetFetched,
			}
			if c.scip != nil && !commitsEqual(t.scipCommit, doc.Version) {
				sdoc, serr := c.scip.Document(gctx, t.repo, t.path)
				switch {
				case serr == nil:
					sf.scipHash = sdoc.ContentHash
				case !isSCIPFallbackErr(serr):
					return serr
				}
			}
			results[i] = sf
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	for i, t := range toFetch {
		out[fileKey{repo: t.repo, path: t.path}] = results[i]
	}
	return out, omitted, nil
}

func checkSnippetDrift(sf snippetFile, scipCommit string, lineIdx int, expectedToken string) (show bool, note string) {
	switch sf.state {
	case snippetOmitted:
		return false, ""
	case snippetNotFound:
		return false, fmt.Sprintf(
			"file not found in Zoekt HEAD; SCIP index at %s; source snippet omitted",
			commitLabel(scipCommit),
		)
	case snippetFetched:
	}
	inBounds := lineIdx >= 0 && lineIdx < len(sf.lines)
	hashMismatch := sf.scipHash != 0 && sf.scipHash != sf.zoektHash
	sameHash := sf.scipHash != 0 && sf.scipHash == sf.zoektHash
	sameCommit := commitsEqual(scipCommit, sf.version)
	verified := !hashMismatch && (sameHash || sameCommit)

	if verified {
		if inBounds {
			return true, ""
		}
		return false, fmt.Sprintf("line %d out of range in Zoekt HEAD; source snippet omitted", lineIdx+1)
	}

	if !inBounds || !lineHasSymbolToken(sf.lines[lineIdx], expectedToken) {
		return false, fmt.Sprintf(
			"file changed since SCIP index at %s; source snippet omitted",
			commitLabel(scipCommit),
		)
	}
	if hashMismatch || !commitsCompatible(scipCommit, sf.version) {
		return true, fmt.Sprintf("SCIP index at %s, Zoekt HEAD at %s", commitLabel(scipCommit), commitLabel(sf.version))
	}
	return true, ""
}

func commitLabel(sha string) string {
	return cmp.Or(shortCommit(sha), "unknown")
}

var keywordLiteralReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quoteKeywordLiteral(s string) string {
	return `"` + keywordLiteralReplacer.Replace(s) + `"`
}

func ctagsFallbackNote(repo string) string {
	return fmt.Sprintf("Note: approximate result from Zoekt ctags (no SCIP index for %s).", echo(repo))
}
