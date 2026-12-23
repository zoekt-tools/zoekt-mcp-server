package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

// IndexedHEAD identifies a repository and the exact commit indexed at HEAD.
type IndexedHEAD = index.IndexedHEAD

// FileDigest identifies an indexed file by path, SHA-256 hex digest, and byte
// size without exposing raw file contents.
type FileDigest = index.FileDigest

// Annotation marks a single-line byte range within an indexed file.
type Annotation = index.Annotation

// ExtensionPoint names a phase in the host's fixed search cycle.
type ExtensionPoint string

const (
	// PreSearch narrows candidate files before Zoekt applies display limits.
	PreSearch ExtensionPoint = "pre_search"
	// Annotate attaches verified single-line annotations to matched files from digests.
	Annotate ExtensionPoint = "annotate"
)

// reservedTools lists core Sourcegraph MCP tools, planned SCIP core tools, and
// deprecated tool names that plugins may never register.
func reservedTools() []Tool {
	return []Tool{
		KeywordSearch,
		ReadFile,
		ListFiles,
		ListRepos,
		"go_to_definition",
		"find_references",
		"search_code",
		"find_symbol",
	}
}

// ReservedTools returns tool names reserved for core, planned, or deprecated tools.
func ReservedTools() []Tool {
	return reservedTools()
}

// IsReserved reports whether name is reserved and unavailable to plugins.
func IsReserved(name Tool) bool {
	return slices.Contains(reservedTools(), name)
}

// PreSearcher narrows candidate files before Zoekt searches at a verified HEAD.
type PreSearcher interface {
	PreSearch(ctx context.Context, req PreSearchRequest) (PreSearchResult, error)
}

// Annotator attaches single-line annotations to matched files from their digests.
type Annotator interface {
	Annotate(ctx context.Context, req AnnotateRequest) (map[string][]Annotation, error)
}

// PreSearchRequest carries validated tool arguments and the resolved HEAD.
type PreSearchRequest struct {
	Tool      Tool
	HEAD      IndexedHEAD
	Arguments json.RawMessage
}

// PreSearchResult narrows candidate files for Zoekt to search at the resolved HEAD.
type PreSearchResult struct {
	Paths    []string
	Query    string
	MaxFiles int
	Partial  bool
	Notes    []string
}

// AnnotateRequest supplies digests of matched files for annotation resolution.
type AnnotateRequest struct {
	Tool      Tool
	HEAD      IndexedHEAD
	Arguments json.RawMessage
	Files     []FileDigest
}

// PluginTool describes one transport-neutral plugin tool registered via Host.Plugins.
type PluginTool struct {
	Name        Tool
	Title       string
	Description string
	InputSchema *jsonschema.Schema
	RepoArg     string
	RevisionArg string
	PreSearch   PreSearcher
	Annotate    Annotator // optional; nil skips Whole fetch and Annotate phase
}

// Validate checks that pt has a valid non-reserved tool name, a PreSearcher,
// and an object InputSchema whose RepoArg and optional RevisionArg properties
// are strings.
func (pt PluginTool) Validate() error {
	_, err := resolvePluginTool(pt)

	return err
}

var pluginToolNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const (
	maxPluginNotes     = 4
	maxPluginNoteBytes = 200
)

func buildPluginTools(plugins []PluginTool) ([]tool, error) {
	if len(plugins) == 0 {
		return nil, nil
	}

	var errs []error

	seen := make(map[Tool]bool, len(plugins))

	out := make([]tool, 0, len(plugins))
	for i, pt := range plugins {
		label := fmt.Sprintf("tools: plugin[%d]", i)
		if pt.Name != "" {
			label = fmt.Sprintf("tools: plugin %q", pt.Name)
		}

		resolved, err := resolvePluginTool(pt)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", label, err))

			continue
		}

		if seen[pt.Name] {
			errs = append(errs, fmt.Errorf("%s: %w: duplicate tool name", label, errInvalidPluginTool))

			continue
		}

		seen[pt.Name] = true
		out = append(out, makePluginTool(pt, resolved))
	}

	err := errors.Join(errs...)
	if err != nil {
		return nil, err
	}

	return out, nil
}

var errInvalidPluginTool = errors.New("invalid plugin tool")

func resolvePluginTool(pt PluginTool) (*jsonschema.Resolved, error) {
	if !pluginToolNameRE.MatchString(string(pt.Name)) {
		return nil, fmt.Errorf("%w: name must match ^[a-z][a-z0-9_]{0,63}$", errInvalidPluginTool)
	}

	if IsReserved(pt.Name) {
		return nil, fmt.Errorf("%w: name is reserved", errInvalidPluginTool)
	}

	if pt.PreSearch == nil {
		return nil, fmt.Errorf("%w: pre-search is required", errInvalidPluginTool)
	}

	if pt.InputSchema == nil {
		return nil, fmt.Errorf("%w: input schema is required", errInvalidPluginTool)
	}

	if pt.InputSchema.Type != "object" {
		return nil, fmt.Errorf("%w: input schema must have type \"object\"", errInvalidPluginTool)
	}

	resolved, err := pt.InputSchema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid input schema: %w", errInvalidPluginTool, err)
	}

	if pt.RepoArg == "" {
		return nil, fmt.Errorf("%w: repo arg is required", errInvalidPluginTool)
	}

	repoProp := pt.InputSchema.Properties[pt.RepoArg]
	isStringRepo := repoProp != nil && repoProp.Type == "string"

	isRequiredRepo := slices.Contains(pt.InputSchema.Required, pt.RepoArg)
	if !isStringRepo || !isRequiredRepo {
		return nil, fmt.Errorf(
			"%w: repo arg %q must name a required string property in input schema",
			errInvalidPluginTool,
			pt.RepoArg,
		)
	}

	if pt.RevisionArg != "" {
		if pt.RevisionArg == pt.RepoArg {
			return nil, fmt.Errorf("%w: revision arg must differ from repo arg", errInvalidPluginTool)
		}

		revProp := pt.InputSchema.Properties[pt.RevisionArg]
		if revProp == nil || revProp.Type != "string" {
			return nil, fmt.Errorf(
				"%w: revision arg %q must name a string property in input schema",
				errInvalidPluginTool,
				pt.RevisionArg,
			)
		}
	}

	return resolved, nil
}

type pluginRunner struct {
	tool     PluginTool
	resolved *jsonschema.Resolved
}

func makePluginTool(pt PluginTool, resolved *jsonschema.Resolved) tool {
	openWorld := false
	runner := pluginRunner{tool: pt, resolved: resolved}

	return tool{
		name: pt.Name,
		def: &mcp.Tool{
			Name:        string(pt.Name),
			Title:       pt.Title,
			Description: pt.Description,
			InputSchema: pt.InputSchema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &openWorld},
		},
		run: runner.run,
	}
}

func (p pluginRunner) run(ctx context.Context, c call, args json.RawMessage) (reply, error) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		args = json.RawMessage("{}")
	}

	repo, revision, err := p.repoArgs(args)
	if err != nil {
		return reply{}, err
	}

	head, err := c.index.HEAD(ctx, repo, revision)
	if errors.Is(err, index.ErrNotFound) {
		return reply{}, fixable("no indexed repository %s at HEAD; list_repos shows the repository names", echo(repo))
	}

	if err != nil {
		return reply{}, err
	}

	res, err := p.tool.PreSearch.PreSearch(ctx, PreSearchRequest{
		Tool:      p.tool.Name,
		HEAD:      head,
		Arguments: args,
	})
	if err != nil {
		return reply{}, err
	}

	req := p.fileSearchRequest(head, args, res)

	hits, err := c.index.SearchFiles(ctx, req, index.Want{Files: c.limits.Files, ContextLines: contextLines})
	if errors.Is(err, index.ErrNotFound) {
		return reply{}, fixable("the indexed HEAD of %s changed during the search; retry the call", echo(head.Repo))
	}

	if err != nil {
		return reply{}, err
	}

	notes := pluginNotes(res.Partial, res.Notes)

	out := renderHits(hits, c.limits, c.limits.MatchesPerFile, notes...)
	if res.Partial {
		out.facts.Truncated = true
	}

	return out, nil
}

// repoArgs validates args against the tool's schema and returns its
// repository and revision arguments.
func (p pluginRunner) repoArgs(args json.RawMessage) (string, string, error) {
	var m map[string]any

	err := json.Unmarshal(args, &m)
	if err != nil {
		return "", "", fixable("invalid arguments: want a JSON object")
	}

	err = p.resolved.Validate(m)
	if err != nil {
		return "", "", fixable("invalid arguments: %v", err)
	}

	repo, _ := m[p.tool.RepoArg].(string)
	if strings.TrimSpace(repo) == "" {
		return "", "", fixable("%s is required", p.tool.RepoArg)
	}

	var revision string
	if p.tool.RevisionArg != "" {
		revision, _ = m[p.tool.RevisionArg].(string)
	}

	return repo, revision, nil
}

func (p pluginRunner) fileSearchRequest(
	head index.IndexedHEAD,
	args json.RawMessage,
	res PreSearchResult,
) index.FileSearchRequest {
	req := index.FileSearchRequest{
		HEAD:     head,
		Paths:    res.Paths,
		Query:    res.Query,
		MaxFiles: res.MaxFiles,
	}
	if p.tool.Annotate != nil {
		req.Annotate = func(ctx context.Context, files []FileDigest) (map[string][]Annotation, error) {
			return p.tool.Annotate.Annotate(ctx, AnnotateRequest{
				Tool:      p.tool.Name,
				HEAD:      head,
				Arguments: args,
				Files:     files,
			})
		}
	}

	return req
}

func pluginNotes(partial bool, raw []string) []string {
	var notes []string
	if partial {
		notes = append(notes, "The plugin returned partial results, so matches may be incomplete.")
	}

	added := 0
	for _, n := range raw {
		if added >= maxPluginNotes {
			break
		}

		clean := sanitizeLine(n, maxPluginNoteBytes)
		if clean == "" {
			continue
		}

		notes = append(notes, clean)
		added++
	}

	return notes
}

func sanitizeLine(s string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))

	for _, r := range s {
		switch {
		case r == '\r':
			continue
		case unicode.IsControl(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}

	clean := strings.TrimSpace(b.String())
	if clean == "" {
		return ""
	}

	return cutLine(clean, maxBytes)
}
