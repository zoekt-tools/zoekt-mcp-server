package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// Index lists what Zoekt has indexed, as index.View.Repos does.
type Index interface {
	Repos(ctx context.Context, match string) ([]index.Repo, error)
}

const requestTimeout = 30 * time.Second

// Refresher builds Grants from GitHub and Zoekt. Only Refresh and Run call
// GitHub. Access reads the last snapshot and nothing else.
type Refresher struct {
	orgs    []string
	every   time.Duration
	api     *client
	creds   credentials
	index   Index
	logger  *slog.Logger
	now     func() time.Time
	refresh sync.Mutex
	grants  atomic.Pointer[Grants]
}

// NewRefresher reads the credentials that cfg names. hc may be nil.
func NewRefresher(ctx context.Context, cfg *config.GitHub, idx Index, hc *http.Client, logger *slog.Logger) (*Refresher, error) {
	base, err := url.Parse(cfg.APIURL)
	if err != nil {
		return nil, fmt.Errorf("github apiURL: %w", err)
	}
	if hc == nil {
		hc = &http.Client{Timeout: requestTimeout}
	}
	api := &client{base: base, hc: &http.Client{
		Transport:     hc.Transport,
		Timeout:       hc.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	r := &Refresher{orgs: cfg.Orgs, every: cfg.Refresh, api: api, index: idx, logger: logger, now: time.Now}
	switch {
	case cfg.App != nil && cfg.Token != nil:
		return nil, errors.New("github: only one of app or token may be set")
	case cfg.App != nil:
		if r.creds, err = newApp(ctx, cfg.App, api); err != nil {
			return nil, err
		}
	case cfg.Token != nil:
		t, err := cfg.Token.Load()
		if err != nil {
			return nil, err
		}
		r.creds = token(t)
	default:
		return nil, errors.New("github: one of app or token is required")
	}
	r.grants.Store(&Grants{maxStale: cfg.MaxStale})
	return r, nil
}

// Access returns the repositories granted by the current snapshot at the supplied time.
func (r *Refresher) Access(u UserID, now time.Time) Grant { return r.grants.Load().Access(u, now) }

// Run refreshes at once and then every refresh interval until ctx ends.
func (r *Refresher) Run(ctx context.Context) {
	t := time.NewTicker(r.every)
	defer t.Stop()
	for {
		_ = r.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Refresh rebuilds every org. An org replaces its snapshot only if every
// call for it succeeded. Otherwise it keeps the old one, and the error names
// the org.
func (r *Refresher) Refresh(ctx context.Context) error {
	r.refresh.Lock()
	defer r.refresh.Unlock()
	old := r.grants.Load()
	next := &Grants{maxStale: old.maxStale, orgs: maps.Clone(old.orgs)}
	if next.orgs == nil {
		next.orgs = map[string]orgGrants{}
	}
	var errs []error
	for _, org := range r.orgs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		og, err := r.refreshOrg(ctx, org)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", org, err))
			attrs := []any{"org", org, "error", err}
			if prev, ok := old.orgs[org]; ok {
				attrs = append(attrs, "age_s", int64(r.now().Sub(prev.started).Seconds()))
			}
			r.logger.WarnContext(ctx, "github refresh failed; keeping the last snapshot until maxStale", attrs...)
			continue
		}
		next.orgs[org] = og
		r.logger.InfoContext(ctx, "github refreshed", "org", org, "every_member", og.everyMember, "duration_ms", r.now().Sub(og.started).Milliseconds())
	}
	r.grants.Store(next)
	return errors.Join(errs...)
}

type ghRepo struct {
	ID       int64     `json:"id"`
	FullName string    `json:"full_name"`
	Created  time.Time `json:"created_at"`
}

type readableRepo struct {
	grant    tools.RepoGrant
	fullName string
}

type ghUser struct {
	ID    UserID `json:"id"`
	Login string `json:"login"`
}

func (r *Refresher) refreshOrg(ctx context.Context, org string) (orgGrants, error) {
	og := orgGrants{started: r.now()}
	auth, err := r.creds.auth(ctx, org)
	if err != nil {
		return og, err
	}
	repos, err := r.readable(ctx, org, auth)
	if err != nil {
		return og, err
	}
	allGrants := make([]tools.RepoGrant, len(repos))
	for i, repo := range repos {
		allGrants[i] = repo.grant
	}
	og.all = tools.OnlyRepoGrants(allGrants...)

	var details struct {
		Base *string `json:"default_repository_permission"`
	}
	if _, err := r.api.do(ctx, http.MethodGet, r.api.url("/orgs/"+org, nil), auth, &details); err != nil {
		return og, err
	}
	if b := details.Base; b != nil && (*b == "read" || *b == "write" || *b == "admin") {
		members, err := list(ctx, r.api, auth, "/orgs/"+org+"/members", nil, array[ghUser])
		if err != nil {
			return og, err
		}
		og.everyMember, og.members = true, make(map[UserID]bool, len(members))
		for _, m := range members {
			og.members[m.ID] = true
		}
		return og, nil
	}

	byUser := map[UserID][]string{}
	for _, repo := range repos {
		type collaborator struct {
			ghUser
			Permissions struct {
				Pull bool `json:"pull"`
			} `json:"permissions"`
		}
		cs, err := list(ctx, r.api, auth, "/repos/"+repo.fullName+"/collaborators", url.Values{"affiliation": {"all"}}, array[collaborator])
		if err != nil {
			return og, err
		}
		for _, c := range cs {
			if c.Permissions.Pull {
				byUser[c.ID] = append(byUser[c.ID], repo.grant.Name)
			}
		}
	}
	og.byUser = make(map[UserID]tools.Scope, len(byUser))
	for u, names := range byUser {
		og.byUser[u] = og.all.Subset(names...)
	}
	return og, nil
}

// readable returns the indexed repositories of org that GitHub lists, with
// Zoekt's exact name, GitHub's creation timestamp and repository ID, and
// GitHub's full name of each. A repository that GitHub created after Zoekt
// indexed one of that name is left out, because the index holds an older
// repository's code.
func (r *Refresher) readable(ctx context.Context, org, auth string) ([]readableRepo, error) {
	var listed []ghRepo
	var err error
	if r.creds.installation() {
		listed, err = list(ctx, r.api, auth, "/installation/repositories", nil, func(raw json.RawMessage) ([]ghRepo, error) {
			var page struct {
				Repositories []ghRepo `json:"repositories"`
			}
			err := json.Unmarshal(raw, &page)
			return page.Repositories, err
		})
	} else {
		listed, err = list(ctx, r.api, auth, "/orgs/"+org+"/repos", url.Values{"type": {"all"}}, array[ghRepo])
	}
	if err != nil {
		return nil, err
	}
	onGitHub := make(map[string]ghRepo, len(listed))
	for _, g := range listed {
		owner, _, _ := strings.Cut(g.FullName, "/")
		if strings.EqualFold(owner, org) {
			onGitHub[strings.ToLower(g.FullName)] = g
		}
	}

	prefix := "github.com/" + org + "/"
	indexed, err := r.index.Repos(ctx, "(?i)^"+regexp.QuoteMeta(prefix))
	if err != nil {
		return nil, err
	}
	repos := make([]readableRepo, 0, min(len(indexed), len(onGitHub)))
	for _, ir := range indexed {
		if len(ir.Name) <= len(prefix) || !strings.EqualFold(ir.Name[:len(prefix)], prefix) || strings.Contains(ir.Name[len(prefix):], "/") {
			continue
		}
		g, ok := onGitHub[strings.ToLower(ir.Name[len("github.com/"):])]
		if !ok || ir.IndexedAt.Before(g.Created) {
			continue
		}
		repos = append(repos, readableRepo{
			grant: tools.RepoGrant{
				Name:      ir.Name,
				CreatedAt: g.Created,
				RepoID:    g.ID,
			},
			fullName: g.FullName,
		})
	}
	return repos, nil
}
