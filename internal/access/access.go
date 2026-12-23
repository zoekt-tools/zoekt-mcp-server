// Package access applies tool permissions and repository permissions to MCP calls.
package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// GitHub is what authorization.repositories.github reads during a call.
// Neither calls GitHub: Grants is a snapshot, and Identity is cached.
type GitHub struct {
	Identity github.Identity
	Grants   interface {
		Access(u github.UserID, now time.Time) github.Grant
	}
	LinkURL string
}

// The Reasons the model reads instead of results. None names a repository.
const (
	reasonMisconfigured = "Repository permissions are misconfigured on this server, " +
		"so you can read no repositories. Tell the operator of this server."
	reasonUnlinked = "No GitHub account is linked to your email, so you can read no repositories. " +
		"Ask the operator of this server to add your email and numeric GitHub user ID to its identity file."
	reasonUnlinkedLink = "No GitHub account is linked to you, so you can read no repositories. " +
		"Open %s in a browser to link one, then try again."
	reasonLookupFailed = "Your GitHub account could not be looked up, so you can read no repositories for now. " +
		"Try again in a few minutes."
	reasonUnavailable = "Repository permissions from GitHub are unavailable right now, " +
		"so you can read no repositories. Try again in a few minutes."
	reasonNoRepos = "Your GitHub account can read none of the indexed repositories."
)

// New builds the Policy that cfg describes. gh is required for
// repositories.github. Any repository authorizer that is not exactly one
// variant, at every level, grants the zero Scope, so a validation bug fails
// closed.
func New(cfg config.Authorization, gh *GitHub, logger *slog.Logger) tools.Policy {
	rules := make(map[tools.Tool]rule, len(cfg.Tools))
	for name, r := range cfg.Tools {
		rules[tools.Tool(name)] = rule{emails: set(r.AllowedEmails), domains: set(r.AllowedDomains)}
	}

	repos := repositories(cfg.Repositories, gh, logger)

	return func(ctx context.Context, c tools.Caller, t tools.Tool) (tools.Access, error) {
		if r, ok := rules[t]; ok && !r.admits(c) {
			return tools.Access{}, fmt.Errorf("%w: %s admits only listed callers", tools.ErrDenied, t)
		}

		return repos(ctx, c), nil
	}
}

func repositories(
	r config.Repositories,
	gh *GitHub,
	logger *slog.Logger,
) func(context.Context, tools.Caller) tools.Access {
	misconfigured := func(context.Context, tools.Caller) tools.Access { return tools.Access{Reason: reasonMisconfigured} }

	switch {
	case count(r.None != nil, r.GitHub != nil) != 1:
		return misconfigured
	case r.None != nil:
		all := tools.Access{Scope: tools.AllRepos()}

		return func(context.Context, tools.Caller) tools.Access { return all }
	}

	g := r.GitHub
	if gh == nil || gh.Identity == nil || gh.Grants == nil || count(g.App != nil, g.Token != nil) != 1 ||
		count(g.Identity.File != nil, g.Identity.Link != nil) != 1 || (g.Identity.Link != nil && gh.LinkURL == "") {
		return misconfigured
	}

	unlinked := reasonUnlinked
	if g.Identity.Link != nil {
		unlinked = fmt.Sprintf(reasonUnlinkedLink, gh.LinkURL)
	}

	return func(ctx context.Context, c tools.Caller) tools.Access {
		u, err := gh.Identity.User(ctx, c)
		switch {
		case errors.Is(err, github.ErrUnlinked):
			return tools.Access{Reason: unlinked, Audit: []slog.Attr{slog.String("github_user", "unlinked")}}
		case err != nil:
			logger.WarnContext(ctx, "github identity lookup failed", "caller_subject", c.Subject, "error", err)

			return tools.Access{Reason: reasonLookupFailed, Audit: []slog.Attr{slog.String("github_user", "unknown")}}
		}

		const auditAttrs = 2

		audit := append(make([]slog.Attr, 0, auditAttrs), slog.String("github_user", strconv.FormatInt(int64(u), 10)))

		grant := gh.Grants.Access(u, time.Now())
		if grant.Fresh == 0 {
			return tools.Access{Reason: reasonUnavailable, Audit: audit}
		}

		audit = append(audit, slog.Int64("grants_age_s", int64(grant.Age.Seconds())))
		if grant.Scope.Empty() {
			return tools.Access{Reason: reasonNoRepos, Audit: audit}
		}

		return tools.Access{Scope: grant.Scope, Audit: audit}
	}
}

func count(set ...bool) int {
	n := 0

	for _, s := range set {
		if s {
			n++
		}
	}

	return n
}

type rule struct {
	emails  map[string]bool
	domains map[string]bool
}

func (r rule) admits(c tools.Caller) bool {
	domain := c.Domain()

	return domain != "" && (r.emails[strings.ToLower(c.Email)] || r.domains[domain])
}

func set(values []string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}

	return m
}
