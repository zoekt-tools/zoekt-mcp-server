// Package tools serves code search over a Zoekt index as MCP tools.
//
// Register adds keyword_search, read_file, list_files and list_repos to any
// *mcp.Server, and adds go_to_definition and find_references when Host.SCIP
// is configured. Host.GitHistory enables list_refs, compare_revisions, and
// commit_search. The host keeps the transport and authentication, and answers
// three questions for every call: who is calling
// (Host.Identify), which repositories that caller may read (Host.Policy), and
// where the call's audit record goes (Host.Audit).
//
// Every query a tool sends to Zoekt is restricted to the Scope of the Access
// that Host.Policy returned for that call. The restriction is a typed node at
// the root of the query, never text, so the model's query can narrow it but
// not widen it. The zero Scope holds no repositories. A call with an empty
// Scope sends nothing to Zoekt and shows the Access's Reason instead.
//
// Host.Audit receives exactly one Record per call of these tools, including
// denied calls and calls with invalid arguments. A Record holds identifiers
// and counts only. It has no field for arguments, results or error text.
package tools

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

// Tool names a tool in MCP, in the audit record and in configuration.
type Tool string

// Tool identifiers appear in MCP requests, audit records, and configuration.
const (
	KeywordSearch    Tool = "keyword_search"
	ReadFile         Tool = "read_file"
	ListFiles        Tool = "list_files"
	ListRepos        Tool = "list_repos"
	GoToDefinition   Tool = "go_to_definition"
	FindReferences   Tool = "find_references"
	ListRefs         Tool = "list_refs"
	CompareRevisions Tool = "compare_revisions"
	CommitSearch     Tool = "commit_search"
)

// Tools returns every tool Register adds, in registration order.
func Tools() []Tool {
	out := make([]Tool, len(catalog))
	for i, t := range catalog {
		out[i] = t.name
	}
	return out
}

// Caller is who is calling, as the host authenticated them.
type Caller struct {
	// Subject is the identity provider's stable user ID, such as Google's
	// "sub".
	Subject string
	// Email is the verified email address, or empty when the host has none.
	Email string
}

// Domain is the lowercase part of Email after its last "@", or empty when
// Email has no local part or no "@".
func (c Caller) Domain() string {
	at := strings.LastIndexByte(c.Email, '@')
	if at <= 0 {
		return ""
	}
	return strings.ToLower(c.Email[at+1:])
}

// RepoGrant identifies a permitted repository together with optional
// creation-time and repository-ID bounds used by Scope.ContainsAt.
type RepoGrant struct {
	Name      string
	CreatedAt time.Time
	RepoID    int64
}

// Scope is the set of repositories one call may read. The zero Scope holds
// none, so a call with it never reaches Zoekt.
type Scope struct{ s index.Scope }

// AllRepos permits every indexed repository.
func AllRepos() Scope { return Scope{index.All()} }

// OnlyRepos is the named repositories, matched exactly against Zoekt's
// repository names, such as "github.com/org/name". Empty names are skipped.
func OnlyRepos(names ...string) Scope { return Scope{index.Only(names...)} }

// OnlyRepoGrants is the supplied repositories, matched exactly against Zoekt's
// repository names, with optional creation-time and repository-ID bounds for
// Scope.ContainsAt. Grants with an empty Name are skipped.
func OnlyRepoGrants(grants ...RepoGrant) Scope {
	if len(grants) == 0 {
		return Scope{}
	}
	ig := make([]index.RepoGrant, len(grants))
	for i, g := range grants {
		ig[i] = index.RepoGrant{
			Name:      g.Name,
			CreatedAt: g.CreatedAt,
			RepoID:    g.RepoID,
		}
	}
	return Scope{index.OnlyGrants(ig...)}
}

// Union holds every repository of its arguments. It shares their sets and
// copies nothing, so a caller may build one per call from large Scopes.
func Union(scopes ...Scope) Scope {
	s := make([]index.Scope, len(scopes))
	for i, sc := range scopes {
		s[i] = sc.s
	}
	return Scope{index.Union(s...)}
}

// Subset returns a Scope permitting only the named repositories already
// permitted by s, sharing s's immutable grant metadata without copying it.
func (s Scope) Subset(names ...string) Scope { return Scope{s.s.Subset(names...)} }

// Empty reports whether the scope permits no repositories.
func (s Scope) Empty() bool { return s.s.Empty() }

// Contains reports whether the scope permits a repository.
func (s Scope) Contains(repo string) bool { return s.s.Contains(repo) }

// ContainsAt reports whether the scope permits an artifact for repo indexed at
// indexedAt with repository ID repoID. When a matching grant carries a non-zero
// CreatedAt, a zero or earlier indexedAt is rejected. When both grant and
// artifact carry non-zero repository IDs, they must match.
func (s Scope) ContainsAt(repo string, indexedAt time.Time, repoID int64) bool {
	return s.s.ContainsAt(repo, indexedAt, repoID)
}

// Access is what a Policy grants one call.
type Access struct {
	Scope Scope
	// Reason is shown to the model instead of any result when Scope is
	// empty, so that it tells the user why rather than retrying. It must not
	// name a repository the caller may not read.
	Reason string
	// Audit is added to the call's Record. Identifiers and counts only.
	Audit []slog.Attr
}

// Policy decides whether caller may use tool, and which repositories the
// call sees. It runs before the arguments are read. An error wrapping
// ErrDenied refuses the call. Any other error fails it.
type Policy func(ctx context.Context, caller Caller, tool Tool) (Access, error)

// AllowAll lets every caller use every tool on every repository.
func AllowAll(context.Context, Caller, Tool) (Access, error) { return Access{Scope: AllRepos()}, nil }

// ErrDenied marks a policy decision that refuses a tool call.
var ErrDenied = errors.New("access denied")

// Host is what the embedding server supplies. Identify, Policy and Audit are
// required.
type Host struct {
	// Identify returns the caller of req, wherever the host's authentication
	// left it: in req.Extra.TokenInfo behind go-sdk's auth.RequireBearerToken,
	// in a value on ctx, or fixed over stdio. An error denies the call.
	Identify func(ctx context.Context, req *mcp.CallToolRequest) (Caller, error)

	Policy Policy

	// Audit receives exactly one Record per call, including denied calls and
	// calls with invalid arguments, after the result is built and before it
	// is returned.
	Audit func(ctx context.Context, r Record)

	// Logger receives the cause of every call with outcome Error, keyed by
	// call_id. Nil discards it.
	Logger *slog.Logger

	// Limits caps what one call returns. Zero fields take their defaults, and a
	// negative field makes Register fail.
	Limits Limits

	// Plugins are additional read-only tools extending the host's scoped search
	// cycle via PreSearch and optional Annotate extension points.
	Plugins []PluginTool

	// SCIP is an optional live-reloading read-only SCIP store. When non-nil,
	// Register adds go_to_definition and find_references, and list_repos
	// appends SCIP status to each repository line.
	SCIP *SCIP

	// GitHistory enables the Git history tools and historical file reads.
	GitHistory *GitHistory
}

// Register adds every tool to s. zoekt is a connection to zoekt-webserver's
// gRPC API, which it serves on its HTTP port. Replies can pass gRPC's default
// 4 MiB receive limit, so dial it with a higher one.
func Register(s *mcp.Server, zoekt grpc.ClientConnInterface, h Host) error {
	var missing []error
	if zoekt == nil {
		missing = append(missing, errors.New("tools: zoekt connection is nil"))
	}
	if h.Identify == nil {
		missing = append(missing, errors.New("tools: Host.Identify is required"))
	}
	if h.Policy == nil {
		missing = append(missing, errors.New("tools: Host.Policy is required"))
	}
	if h.Audit == nil {
		missing = append(missing, errors.New("tools: Host.Audit is required"))
	}
	if h.SCIP != nil && h.SCIP.s == nil {
		missing = append(missing, errors.New("tools: Host.SCIP is uninitialized"))
	}
	if h.GitHistory != nil && h.GitHistory.store == nil {
		missing = append(missing, errors.New("tools: Host.GitHistory is uninitialized"))
	}
	limits, err := h.Limits.resolve()
	if err != nil {
		missing = append(missing, err)
	}
	plugins, err := buildPluginTools(h.Plugins)
	if err != nil {
		missing = append(missing, err)
	}
	if err := errors.Join(missing...); err != nil {
		return err
	}
	logger := h.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	e := &env{host: h, logger: logger, limits: limits, index: index.New(zoekt)}
	if h.SCIP != nil {
		e.scip = h.SCIP.s
	}
	if h.GitHistory != nil {
		e.history = h.GitHistory.store
	}
	for _, t := range catalog {
		if (t.needsSCIP && e.scip == nil) || (t.needsHistory && e.history == nil) {
			continue
		}
		def := *t.def
		s.AddTool(&def, e.handler(t))
	}
	for _, t := range plugins {
		def := *t.def
		s.AddTool(&def, e.handler(t))
	}
	return nil
}
