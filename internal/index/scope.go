package index

import (
	"time"

	"github.com/sourcegraph/zoekt/query"
)

// RepoGrant identifies a permitted repository together with optional
// creation-time and repository-ID bounds for out-of-band artifacts.
type RepoGrant struct {
	Name      string
	CreatedAt time.Time
	RepoID    int64
}

type repoSet struct {
	names  map[string]bool
	grants map[string]RepoGrant
}

// Scope is a union of repository sets. Each set is immutable once built, so
// a union shares the sets of its members instead of copying them. The zero
// Scope holds no repositories.
type Scope struct {
	all  bool
	sets []repoSet
}

// All permits every indexed repository.
func All() Scope { return Scope{all: true} }

// Only permits the exact repository names supplied.
func Only(names ...string) Scope {
	if len(names) == 0 {
		return Scope{}
	}
	repos := make(map[string]bool, len(names))
	for _, n := range names {
		repos[n] = true
	}
	return Scope{sets: []repoSet{{names: repos}}}
}

// OnlyGrants permits the supplied repositories along with their optional
// creation-time and repository-ID bounds. Grants with an empty Name are
// skipped.
func OnlyGrants(grants ...RepoGrant) Scope {
	if len(grants) == 0 {
		return Scope{}
	}
	names := make(map[string]bool, len(grants))
	byName := make(map[string]RepoGrant, len(grants))
	for _, g := range grants {
		if g.Name == "" {
			continue
		}
		names[g.Name] = true
		byName[g.Name] = g
	}
	if len(names) == 0 {
		return Scope{}
	}
	return Scope{sets: []repoSet{{names: names, grants: byName}}}
}

// Union combines scopes while sharing their immutable repository sets.
func Union(scopes ...Scope) Scope {
	var u Scope
	for _, s := range scopes {
		if s.all {
			return All()
		}
		u.sets = append(u.sets, s.sets...)
	}
	return u
}

// Subset returns a Scope permitting only the named repositories already
// permitted by s, sharing s's immutable grant metadata without copying it.
func (s Scope) Subset(names ...string) Scope {
	if len(names) == 0 || s.Empty() {
		return Scope{}
	}
	if s.all {
		return Only(names...)
	}
	var out []repoSet
	for _, set := range s.sets {
		var matched map[string]bool
		for _, n := range names {
			if !set.names[n] {
				continue
			}
			if matched == nil {
				hint := 0
				if len(s.sets) == 1 {
					hint = min(len(names), len(set.names))
				}
				matched = make(map[string]bool, hint)
			}
			matched[n] = true
		}
		if len(matched) > 0 {
			out = append(out, repoSet{names: matched, grants: set.grants})
		}
	}
	if len(out) == 0 {
		return Scope{}
	}
	return Scope{sets: out}
}

// Contains reports whether the scope permits a repository.
func (s Scope) Contains(repo string) bool {
	if s.all {
		return true
	}
	for _, set := range s.sets {
		if set.names[repo] {
			return true
		}
	}
	return false
}

// ContainsAt reports whether the scope permits an artifact for repo indexed at
// indexedAt with repository ID repoID. When a matching grant carries a non-zero
// CreatedAt, a zero or earlier indexedAt is rejected. When both grant and
// artifact carry non-zero repository IDs, they must match.
func (s Scope) ContainsAt(repo string, indexedAt time.Time, repoID int64) bool {
	if s.all {
		return true
	}
	for _, set := range s.sets {
		if !set.names[repo] {
			continue
		}
		if set.grants == nil {
			return true
		}
		g, ok := set.grants[repo]
		if !ok {
			return true
		}
		if g.RepoID != 0 && repoID != 0 && g.RepoID != repoID {
			continue
		}
		if !g.CreatedAt.IsZero() && (indexedAt.IsZero() || indexedAt.Before(g.CreatedAt)) {
			continue
		}
		return true
	}
	return false
}

// Empty reports whether the scope permits no repositories.
func (s Scope) Empty() bool { return !s.all && len(s.sets) == 0 }

// restrict puts the scope at the root of q, where the model's "or" and
// "repo:" can only narrow it. Zoekt replaces a nested type:repo with the
// repositories it matches before evaluating the AND, so that cannot widen it
// either.
func (s Scope) restrict(q query.Q) query.Q {
	if s.all {
		return q
	}
	if len(s.sets) == 1 {
		return query.NewAnd(&query.RepoSet{Set: s.sets[0].names}, q)
	}
	// Zoekt skips shards early only for a reposet directly under the root
	// AND, so an OR of sets costs a check per shard but stays exact.
	sets := make([]query.Q, len(s.sets))
	for i, set := range s.sets {
		sets[i] = &query.RepoSet{Set: set.names}
	}
	return query.NewAnd(query.NewOr(sets...), q)
}
