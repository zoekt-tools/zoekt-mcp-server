// Package index is the tools package's only way to reach Zoekt. Every
// request goes through a View, which restricts it to one Scope and checks
// that every repository in the response is inside that Scope.
package index

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"
	"time"

	"github.com/grafana/regexp"
	"github.com/sourcegraph/zoekt"
	webserverv1 "github.com/sourcegraph/zoekt/grpc/protos/zoekt/webserver/v1"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	shardMaxMatchCount = 10_000
	totalMaxMatchCount = 100_000
	maxPaths           = 10_000

	headBranch = "HEAD"

	// Zoekt gets wallTimeNumerator/wallTimeDenominator of the caller's remaining time.
	wallTimeNumerator   = 4
	wallTimeDenominator = 5
)

// ErrNotFound is also the answer for a file in a repository outside the
// Scope, so a caller cannot tell the two apart.
var ErrNotFound = errors.New("not found")

// ErrOutOfScope fails the whole call rather than dropping the item, so a bug
// in the restriction or in Zoekt shows up as a failed call instead of leaked
// code.
var ErrOutOfScope = errors.New("zoekt returned a repository outside the caller's scope")

// QueryError is a query or pattern that a parser or zoekt-webserver
// rejected. Its message is about the model's own input.
type QueryError struct{ Msg string }

func (e *QueryError) Error() string { return e.Msg }

// RevError is a revision that is not the indexed HEAD. Its message names the
// commit that is.
type RevError struct{ Msg string }

func (e *RevError) Error() string { return e.Msg }

// Client connects to the Zoekt gRPC search service.
type Client struct {
	rpc webserverv1.WebserverServiceClient
}

// New creates an index client from a gRPC connection.
func New(conn grpc.ClientConnInterface) *Client {
	return &Client{rpc: webserverv1.NewWebserverServiceClient(conn)}
}

// View restricts index operations to the supplied repository scope.
func (c *Client) View(s Scope) View { return View{rpc: c.rpc, scope: s} }

// Ping checks whether the upstream repository-list endpoint responds.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.rpc.List(ctx, &webserverv1.ListRequest{
		Query: query.QToProto(&query.Const{Value: false}),
		Opts:  (&zoekt.ListOptions{Field: zoekt.RepoListFieldRepos}).ToProto(),
	})
	if err != nil {
		return fmt.Errorf("zoekt: %w", err)
	}

	return nil
}

// View restricts queries and verifies responses against a repository scope.
type View struct {
	rpc   webserverv1.WebserverServiceClient
	scope Scope
}

// Want sets the displayed file, match, and context limits for a search.
type Want struct {
	Files        int
	ContextLines int
	// Matches caps the matching lines of all files together. Zero leaves it
	// to Zoekt.
	Matches int
}

// Hits holds ranked search results, total counts, and partial-result status.
type Hits struct {
	Files      []File
	FileCount  int
	MatchCount int
	Partial    bool
}

// File identifies a matching indexed file and its matching lines.
type File struct {
	Repo      string
	Path      string
	Language  string
	NameMatch bool
	// Matches are best first, as Zoekt ranked them.
	Matches []Match
}

// Match holds one matching line, its context, and any symbol kind.
type Match struct {
	Line   int
	Text   string
	Before []string
	After  []string
	Kind   string
}

// Doc holds indexed file contents and the commit that produced them.
type Doc struct {
	Repo     string
	Path     string
	Language string
	Version  string
	Content  []byte
}

// Paths holds sorted file paths, a total count, and partial-result status.
type Paths struct {
	Paths   []string
	Total   int
	Partial bool
}

// Repo describes an indexed repository and its branch metadata.
type Repo struct {
	Name string
	// DefaultBranch is the name of the branch HEAD pointed to when the
	// repository was indexed, or empty when the indexer did not record it in
	// the git config zoekt.default-branch.
	DefaultBranch string
	Branches      []Branch
	HasSymbols    bool
	IndexedAt     time.Time
	Files         int
}

// Branch identifies an indexed branch and its commit.
type Branch struct {
	Name    string
	Version string
}

// Search checks k's rev: against the repositories its repo: filters name,
// then searches HEAD.
func (v View) Search(ctx context.Context, k Keyword, w Want) (Hits, error) {
	if k.rev != "" {
		repos, err := v.Named(ctx, k)
		if err != nil {
			return Hits{}, err
		}

		err = checkRev(repos, "rev:", k.rev)
		if err != nil {
			return Hits{}, err
		}
	}

	return v.hits(ctx, k.expr, w)
}

// Named lists the repositories that k's repo: filters outside any NOT name,
// or every repository when it has none. rev: applies to these.
func (v View) Named(ctx context.Context, k Keyword) ([]Repo, error) {
	var named query.Q = &query.Const{Value: true}

	switch len(k.repos) {
	case 0:
	case 1:
		named = k.repos[0]
	default:
		named = query.NewOr(k.repos...)
	}

	return v.list(ctx, named)
}

// Revision checks that rev names HEAD of repo, as checkRev does. A repository
// that is not indexed or not in the Scope passes, and the call that follows
// finds nothing in it, so the two look the same.
func (v View) Revision(ctx context.Context, repo, rev string) error {
	if rev == "" {
		return nil
	}

	repos, err := v.list(ctx, query.NewRepoSet(repo))
	if err != nil {
		return err
	}

	return checkRev(repos, "revision ", rev)
}

// checkRev accepts a rev that names HEAD's indexed commit in every repository,
// because the index holds no other. label names the argument in the error.
func checkRev(repos []Repo, label, rev string) error {
	var wrong []Repo

	for _, r := range repos {
		if !r.isHEAD(rev) {
			wrong = append(wrong, r)
		}
	}

	if len(wrong) == 0 {
		return nil
	}

	more := ""
	if len(wrong) > 1 {
		more = fmt.Sprintf(" (and %d more repositories)", len(wrong)-1)
	}

	held := "HEAD, at commit " + wrong[0].head()
	if b := wrong[0].DefaultBranch; b != "" {
		held = fmt.Sprintf("HEAD, branch %s at commit %s", b, wrong[0].head())
	}

	return &RevError{
		Msg: fmt.Sprintf("%s%s does not name the indexed commit of %s%s: the index holds only %s. Omit %s to use it",
			label, cutRev(rev), wrong[0].Name, more, held, strings.TrimSpace(label)),
	}
}

const (
	maxRevDisplay = 64
	shortSHALen   = 7
)

func cutRev(rev string) string {
	if len(rev) > maxRevDisplay {
		return rev[:maxRevDisplay] + "..."
	}

	return rev
}

func (r Repo) head() string {
	for _, b := range r.Branches {
		if b.Name == headBranch {
			return b.Version[:min(len(b.Version), shortSHALen)]
		}
	}

	return "unknown"
}

func (r Repo) isHEAD(rev string) bool {
	if rev == headBranch || (rev != "" && rev == r.DefaultBranch) {
		return true
	}

	if len(rev) < 7 || strings.Trim(strings.ToLower(rev), "0123456789abcdef") != "" {
		return false
	}

	for _, b := range r.Branches {
		if b.Name == headBranch && strings.HasPrefix(b.Version, strings.ToLower(rev)) {
			return true
		}
	}

	return false
}

func (v View) Read(ctx context.Context, repo, path string) (Doc, error) {
	q := query.NewAnd(query.NewRepoSet(repo), defaultBranch(), query.NewFileNameSet(path))

	res, err := v.search(ctx, q, zoekt.SearchOptions{Whole: true, MaxDocDisplayCount: 1})
	if err != nil {
		return Doc{}, err
	}

	if len(res.Files) == 0 {
		return Doc{}, ErrNotFound
	}

	f := res.Files[0]

	return Doc{Repo: f.Repository, Path: f.FileName, Language: f.Language, Version: f.Version, Content: f.Content}, nil
}

// Paths lists the paths in repo's default branch that start with prefix,
// sorted. Past maxPaths matches, Zoekt returns an arbitrary subset, and Total
// says how many there were.
func (v View) Paths(ctx context.Context, repo, prefix string) (Paths, error) {
	re, err := syntax.Parse("^"+regexp.QuoteMeta(prefix), syntax.Perl)
	if err != nil {
		return Paths{}, fmt.Errorf("prefix pattern: %w", err)
	}

	file := &query.Regexp{Regexp: re, FileName: true, CaseSensitive: true}
	q := query.NewAnd(query.NewRepoSet(repo), defaultBranch(), file)

	res, err := v.search(ctx, q, zoekt.SearchOptions{MaxDocDisplayCount: maxPaths})
	if err != nil {
		return Paths{}, err
	}

	p := Paths{Total: res.FileCount, Partial: partial(res.Stats)}
	for _, f := range res.Files {
		p.Paths = append(p.Paths, f.FileName)
	}

	slices.Sort(p.Paths)

	return p, nil
}

// Repos lists accessible repositories whose names match a regular expression.
func (v View) Repos(ctx context.Context, match string) ([]Repo, error) {
	var q query.Q = &query.Const{Value: true}

	if match != "" {
		re, err := regexp.Compile(match)
		if err != nil {
			return nil, &QueryError{Msg: err.Error()}
		}

		q = &query.Repo{Regexp: re}
	}

	return v.list(ctx, q)
}

// list is the only place a List request is built and sent.
func (v View) list(ctx context.Context, q query.Q) ([]Repo, error) {
	if v.scope.Empty() {
		return nil, nil
	}

	resp, err := v.rpc.List(ctx, &webserverv1.ListRequest{
		Query: query.QToProto(v.scope.restrict(q)),
		Opts:  (&zoekt.ListOptions{Field: zoekt.RepoListFieldRepos}).ToProto(),
	})
	if err != nil {
		return nil, rpcError(ctx, err)
	}

	var repos []Repo

	for _, e := range zoekt.RepoListFromProto(resp).Repos {
		r := e.Repository
		if !v.scope.Contains(r.Name) {
			return nil, ErrOutOfScope
		}

		repo := Repo{
			Name:          r.Name,
			DefaultBranch: r.RawConfig["default-branch"],
			HasSymbols:    r.HasSymbols,
			IndexedAt:     e.IndexMetadata.IndexTime,
			Files:         e.Stats.Documents,
		}
		for _, b := range r.Branches {
			repo.Branches = append(repo.Branches, Branch{Name: b.Name, Version: b.Version})
		}

		repos = append(repos, repo)
	}

	slices.SortFunc(repos, func(a, b Repo) int { return cmp.Compare(a.Name, b.Name) })

	return repos, nil
}

func (v View) hits(ctx context.Context, q query.Q, w Want) (Hits, error) {
	res, err := v.search(
		ctx,
		query.NewAnd(defaultBranch(), q),
		zoekt.SearchOptions{MaxDocDisplayCount: w.Files, MaxMatchDisplayCount: w.Matches, NumContextLines: w.ContextLines},
	)
	if err != nil {
		return Hits{}, err
	}

	return resultHits(res), nil
}

func resultHits(res *zoekt.SearchResult) Hits {
	h := Hits{FileCount: res.FileCount, MatchCount: res.MatchCount, Partial: partial(res.Stats)}
	for _, f := range res.Files {
		file := File{Repo: f.Repository, Path: f.FileName, Language: f.Language}
		for _, lm := range f.LineMatches {
			if lm.FileName {
				file.NameMatch = true

				continue
			}

			file.Matches = append(file.Matches, Match{
				Line:   lm.LineNumber,
				Text:   strings.TrimRight(string(lm.Line), "\r\n"),
				Before: lines(lm.Before),
				After:  lines(lm.After),
				Kind:   kind(lm),
			})
		}

		h.Files = append(h.Files, file)
	}

	return h
}

// search is the only place a Search request is built and sent.
func (v View) search(ctx context.Context, q query.Q, opts zoekt.SearchOptions) (*zoekt.SearchResult, error) {
	if v.scope.Empty() {
		return &zoekt.SearchResult{}, nil
	}

	opts.ShardMaxMatchCount = shardMaxMatchCount

	opts.TotalMaxMatchCount = totalMaxMatchCount
	if deadline, ok := ctx.Deadline(); ok {
		// Zoekt answers with partial results at MaxWallTime, so stopping it
		// before our own deadline turns a timeout into a truncated answer.
		opts.MaxWallTime = time.Until(deadline) * wallTimeNumerator / wallTimeDenominator
	}

	resp, err := v.rpc.Search(ctx, &webserverv1.SearchRequest{
		Query: query.QToProto(v.scope.restrict(q)),
		Opts:  opts.ToProto(),
	})
	if err != nil {
		return nil, rpcError(ctx, err)
	}

	res := zoekt.SearchResultFromProto(resp, nil, nil)
	for _, f := range res.Files {
		if !v.scope.Contains(f.Repository) {
			return nil, ErrOutOfScope
		}
	}

	return res, nil
}

func rpcError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("zoekt: %w", context.Cause(ctx))
	}

	switch status.Code(err) {
	case codes.InvalidArgument:
		return &QueryError{Msg: status.Convert(err).Message()}
	case codes.DeadlineExceeded:
		return fmt.Errorf("zoekt: %w: %w", context.DeadlineExceeded, err)
	default:
		return fmt.Errorf("zoekt: %w", err)
	}
}

func defaultBranch() query.Q { return &query.Branch{Pattern: headBranch, Exact: true} }

func partial(s zoekt.Stats) bool {
	return s.FilesSkipped > 0 || s.ShardsSkipped > 0 || s.Crashes > 0
}

func lines(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" && len(b) == 0 {
		return nil
	}

	out := strings.Split(s, "\n")
	for i, l := range out {
		out[i] = strings.TrimSuffix(l, "\r")
	}

	return out
}

func kind(lm zoekt.LineMatch) string {
	for _, f := range lm.LineFragments {
		if f.SymbolInfo != nil {
			return f.SymbolInfo.Kind
		}
	}

	return ""
}
