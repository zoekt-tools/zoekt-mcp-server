package index

import "github.com/sourcegraph/zoekt/query"

// Scope is a union of repository sets. Each set is immutable once built, so
// a union shares the sets of its members instead of copying them. The zero
// Scope holds no repositories.
type Scope struct {
	all  bool
	sets []map[string]bool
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

	return Scope{sets: []map[string]bool{repos}}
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

// Contains reports whether the scope permits a repository.
func (s Scope) Contains(repo string) bool {
	if s.all {
		return true
	}

	for _, set := range s.sets {
		if set[repo] {
			return true
		}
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
		return query.NewAnd(&query.RepoSet{Set: s.sets[0]}, q)
	}
	// Zoekt skips shards early only for a reposet directly under the root
	// AND, so an OR of sets costs a check per shard but stays exact.
	sets := make([]query.Q, len(s.sets))
	for i, set := range s.sets {
		sets[i] = &query.RepoSet{Set: set}
	}

	return query.NewAnd(query.NewOr(sets...), q)
}
