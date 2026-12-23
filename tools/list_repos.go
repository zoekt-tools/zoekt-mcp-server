package tools

import (
	"context"

	"github.com/grafana/regexp"
)

const listReposDescription = `List the repositories you can search whose names contain query, ignoring case, ` +
	`with each one's indexed commit, the name of its default branch when the index recorded it, ` +
	`file count, index time, and whether keyword_search with type:symbol has symbol data for it.` + "\n" +
	`query is plain text, not a pattern. An empty query lists every repository.`

type listReposIn struct {
	Query string `json:"query"           jsonschema:"Text that the repository name contains, such as org/api. Empty for every repository."`
	Limit int    `json:"limit,omitempty" jsonschema:"Repositories to show. Default 50. The server caps it."`
}

const defaultRepos = 50

func listRepos(ctx context.Context, c call, in listReposIn) (reply, error) {
	match := ""
	if in.Query != "" {
		match = "(?i)" + regexp.QuoteMeta(in.Query)
	}

	repos, err := c.index.Repos(ctx, match)
	if err != nil {
		return reply{}, err
	}

	limit := min(defaultRepos, c.limits.Entries)
	if in.Limit > 0 {
		limit = min(in.Limit, c.limits.Entries)
	}

	return renderRepos(repos, in.Query, limit, c.limits), nil
}
