package tools

import (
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

type sourceAndSCIP struct {
	zoektDoc index.Doc
	scipDoc  *scipstore.Document
	fallback bool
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
		return sourceAndSCIP{}, fixable("no file %s in %s at HEAD; list_files shows the paths and list_repos the repository names", path, repo)
	}
	if zoektErr != nil {
		return sourceAndSCIP{}, zoektErr
	}
	if c.scip == nil || errors.Is(scipErr, scipstore.ErrNotFound) || errors.Is(scipErr, scipstore.ErrUnavailable) || errors.Is(scipErr, scipstore.ErrOutOfScope) {
		return sourceAndSCIP{zoektDoc: zoektDoc, fallback: true}, nil
	}
	if scipErr != nil {
		return sourceAndSCIP{}, scipErr
	}
	return sourceAndSCIP{zoektDoc: zoektDoc, scipDoc: scipDoc}, nil
}

func resolveSymbolsInDocument(scipDoc *scipstore.Document, zoektDoc index.Doc, symbol string) []string {
	lines := splitLines(zoektDoc.Content)
	zoektHash := scipstore.ContentHash(zoektDoc.Content)
	sameHash := scipDoc.ContentHash != 0 && scipDoc.ContentHash == zoektHash
	sameUnhashed := scipDoc.ContentHash == 0 && (scipDoc.Repo.CommitSHA == "" || zoektDoc.Version == "" || strings.EqualFold(scipDoc.Repo.CommitSHA, zoektDoc.Version))
	canSlice := sameHash || sameUnhashed
	enc := scipDoc.Proto.GetPositionEncoding()

	displayNames := make(map[string]string, len(scipDoc.Proto.GetSymbols()))
	for _, si := range scipDoc.Proto.GetSymbols() {
		if si.GetSymbol() != "" && si.GetDisplayName() != "" {
			displayNames[si.GetSymbol()] = si.GetDisplayName()
		}
	}

	seen := make(map[string]bool)
	var matched []string
	for _, occ := range scipDoc.Proto.GetOccurrences() {
		rawSym := occ.GetSymbol()
		if rawSym == "" || seen[rawSym] {
			continue
		}
		if matchesOccurrence(occ, rawSym, symbol, lines, enc, canSlice, displayNames) {
			seen[rawSym] = true
			matched = append(matched, rawSym)
		}
	}
	return matched
}

func matchesOccurrence(
	occ *scippb.Occurrence,
	rawSym, target string,
	lines []string,
	enc scippb.PositionEncoding,
	canSlice bool,
	displayNames map[string]string,
) bool {
	if canSlice {
		if r, ok := occ.SourceRange(); ok && r.Start.Line == r.End.Line && r.Start.Line >= 0 && int(r.Start.Line) < len(lines) {
			if sliced, ok := sliceLineRange(lines[r.Start.Line], r.Start.Character, r.End.Character, enc); ok && sliced == target {
				return true
			}
		}
	}
	if !scippb.IsLocalSymbol(rawSym) && scipDescriptorName(rawSym) == target {
		return true
	}
	if name, ok := displayNames[rawSym]; ok && name == target {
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
		startByte, endByte := -1, -1
		var u16 int32
		for i, r := range line {
			if u16 == startCol {
				startByte = i
			}
			if u16 == endCol {
				endByte = i
				break
			}
			if r > 0xFFFF {
				u16 += 2
			} else {
				u16++
			}
		}
		if startByte < 0 && u16 == startCol {
			startByte = len(line)
		}
		if endByte < 0 && u16 == endCol {
			endByte = len(line)
		}
		if startByte < 0 || endByte < startByte {
			return "", false
		}
		return line[startByte:endByte], true

	case scippb.PositionEncoding_UTF32CodeUnitOffsetFromLineStart:
		startByte, endByte := -1, -1
		var u32 int32
		for i := range line {
			if u32 == startCol {
				startByte = i
			}
			if u32 == endCol {
				endByte = i
				break
			}
			u32++
		}
		if startByte < 0 && u32 == startCol {
			startByte = len(line)
		}
		if endByte < 0 && u32 == endCol {
			endByte = len(line)
		}
		if startByte < 0 || endByte < startByte {
			return "", false
		}
		return line[startByte:endByte], true

	default:
		if int(endCol) > len(line) {
			return "", false
		}
		return line[startCol:endCol], true
	}
}

func scipDescriptorName(rawSym string) string {
	parsed, err := scippb.ParseSymbol(rawSym)
	if err != nil || len(parsed.Descriptors) == 0 {
		return ""
	}
	return parsed.Descriptors[len(parsed.Descriptors)-1].Name
}

func expectedSymbolToken(querySymbol, rawSym string) string {
	if name := scipDescriptorName(rawSym); name != "" {
		return name
	}
	return querySymbol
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

type snippetFile struct {
	doc       index.Doc
	lines     []string
	zoektHash uint64
	scipHash  uint64
	fetched   bool
	notFound  bool
}

const maxConcurrentSnippetFetches = 8

func fetchSnippetFiles(
	ctx context.Context,
	c call,
	targets []snippetTarget,
	preload index.Doc,
	preloadSCIPHash uint64,
) (map[fileKey]snippetFile, bool, error) {
	out := make(map[fileKey]snippetFile, min(len(targets)+1, c.limits.SnippetFiles+1))
	preloadKey := fileKey{repo: preload.Repo, path: preload.Path}
	if preload.Repo != "" && preload.Path != "" {
		out[preloadKey] = snippetFile{
			doc:       preload,
			lines:     splitLines(preload.Content),
			zoektHash: scipstore.ContentHash(preload.Content),
			scipHash:  preloadSCIPHash,
			fetched:   true,
		}
	}

	seen := map[fileKey]bool{preloadKey: true}
	var toFetch []snippetTarget
	omitted := false
	for _, t := range targets {
		k := fileKey{repo: t.repo, path: t.path}
		if seen[k] {
			continue
		}
		seen[k] = true
		if len(toFetch) >= c.limits.SnippetFiles {
			omitted = true
			continue
		}
		toFetch = append(toFetch, t)
	}
	if len(toFetch) == 0 {
		return out, omitted, nil
	}

	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentSnippetFetches)
	for _, t := range toFetch {
		g.Go(func() error {
			doc, err := c.index.Read(gctx, t.repo, t.path)
			if errors.Is(err, index.ErrNotFound) {
				mu.Lock()
				out[fileKey{repo: t.repo, path: t.path}] = snippetFile{notFound: true}
				mu.Unlock()
				return nil
			}
			if err != nil {
				return err
			}
			sf := snippetFile{
				doc:       doc,
				lines:     splitLines(doc.Content),
				zoektHash: scipstore.ContentHash(doc.Content),
				fetched:   true,
			}
			if c.scip != nil && (t.scipCommit == "" || doc.Version == "" || !strings.EqualFold(t.scipCommit, doc.Version)) {
				if sdoc, serr := c.scip.Document(gctx, t.repo, t.path); serr == nil {
					sf.scipHash = sdoc.ContentHash
				}
			}
			mu.Lock()
			out[fileKey{repo: t.repo, path: t.path}] = sf
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	return out, omitted, nil
}

func checkSnippetDrift(sf snippetFile, scipCommit string, lineIdx int, expectedToken string) (show bool, note string) {
	if !sf.fetched {
		if sf.notFound {
			return false, fmt.Sprintf("file not found in Zoekt HEAD; SCIP index at %s; source snippet omitted", commitLabel(scipCommit))
		}
		return false, ""
	}
	inBounds := lineIdx >= 0 && lineIdx < len(sf.lines)
	hashMismatch := sf.scipHash != 0 && sf.scipHash != sf.zoektHash
	sameHash := sf.scipHash != 0 && sf.scipHash == sf.zoektHash
	sameCommit := scipCommit != "" && sf.doc.Version != "" && strings.EqualFold(scipCommit, sf.doc.Version)
	verified := !hashMismatch && (sameHash || sameCommit)

	if verified {
		if inBounds {
			return true, ""
		}
		return false, fmt.Sprintf("line %d out of range in Zoekt HEAD; source snippet omitted", lineIdx+1)
	}

	if !inBounds || !lineHasSymbolToken(sf.lines[lineIdx], expectedToken) {
		return false, fmt.Sprintf("file changed since SCIP index at %s; source snippet omitted", commitLabel(scipCommit))
	}
	if hashMismatch || (scipCommit != "" && sf.doc.Version != "" && !sameCommit) {
		return true, fmt.Sprintf("SCIP index at %s, Zoekt HEAD at %s", commitLabel(scipCommit), commitLabel(sf.doc.Version))
	}
	return true, ""
}

func commitLabel(sha string) string {
	if sha == "" {
		return "unknown"
	}
	return shortCommit(sha)
}

func quoteKeywordLiteral(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}

func ctagsFallbackNote(repo string) string {
	return fmt.Sprintf("Note: approximate result from Zoekt ctags (no SCIP index for %s).", echo(repo))
}
