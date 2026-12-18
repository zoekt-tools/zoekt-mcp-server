package tools_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

type candidateProvider struct{}

const (
	candidateRepo    = "github.com/example/catalog"
	candidatePath    = "selected.txt"
	candidateContent = "needle\nchecked entry\n"
)

func (candidateProvider) RecognizesKeywordTerm(word string) bool {
	return strings.HasPrefix(word, "candidate:")
}

func (candidateProvider) KeywordHelp() string {
	return "Use candidate:checked to select reviewed files."
}

func (candidateProvider) PrepareKeyword(_ context.Context, head tools.IndexedHEAD, words []string) (tools.KeywordSelection, error) {
	if head.Repo != candidateRepo || head.Revision != strings.Repeat("a", 40) || !slices.Equal(words, []string{"candidate:checked"}) {
		return tools.KeywordSelection{}, fmt.Errorf("unexpected provider input: %v, %q", head, words)
	}
	return tools.KeywordSelection{
		Paths: []string{candidatePath},
		Anchors: func(path string, content []byte) ([]tools.KeywordAnchor, error) {
			if path != candidatePath || string(content) != candidateContent {
				return nil, fmt.Errorf("unexpected indexed source for %q", path)
			}
			return []tools.KeywordAnchor{{Start: 7, End: 14, Kind: "reviewed"}}, nil
		},
	}, nil
}

// Exercise the public registration hook through MCP and the Zoekt gRPC wire.
// The fake ranker picks the decoy unless given the candidate set before limit 1.
func TestKeywordProviderRegistration(t *testing.T) {
	commit := strings.Repeat("a", 40)
	z := &fakezoekt.Server{
		OnList: func(query.Q) (*zoekt.RepoList, error) {
			return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{{Repository: zoekt.Repository{
				Name: candidateRepo, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: commit}},
			}}}}, nil
		},
		OnSearch: func(q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error) {
			path := "decoy.txt"
			query.VisitAtoms(q, func(atom query.Q) {
				if files, ok := atom.(*query.FileNameSet); ok && len(files.Set) == 1 {
					if _, ok := files.Set[candidatePath]; ok {
						path = candidatePath
					}
				}
			})
			if opts.MaxDocDisplayCount != 1 || opts.MaxMatchDisplayCount != 1 || (path == candidatePath && !opts.Whole) {
				return nil, fmt.Errorf("unexpected search options: %v", opts)
			}
			file := zoekt.FileMatch{
				Repository: candidateRepo, Version: commit, FileName: path, Branches: []string{"HEAD"},
				LineMatches: []zoekt.LineMatch{{Line: []byte("needle\n"), LineNumber: 1}},
			}
			if opts.Whole {
				file.Content = []byte(candidateContent)
			}
			return &zoekt.SearchResult{Stats: zoekt.Stats{FileCount: 1, MatchCount: 1}, Files: []zoekt.FileMatch{file}}, nil
		},
	}
	base := newHarness(t, z, nil)
	provided := newHarness(t, z, func(h *tools.Host) { h.KeywordProvider = candidateProvider{} })
	const lexical = `repo:^github\.com/example/catalog$ needle count:1 type:file`
	const extended = lexical + " candidate:checked"
	args := func(q string) map[string]string { return map[string]string{"query": q} }
	if got := base.call(t, tools.KeywordSearch, args(lexical), false); !strings.Contains(got, "decoy.txt") {
		t.Fatalf("legacy query did not return the lexical hit: %q", got)
	}
	base.call(t, tools.KeywordSearch, args(extended), true)
	if got := provided.call(t, tools.KeywordSearch, args(extended), false); !strings.Contains(got, candidatePath) ||
		!strings.Contains(got, "2: checked entry  [reviewed]") || strings.Contains(got, "decoy.txt") {
		t.Fatalf("provider restriction or host-rendered anchor missing: %q", got)
	}
	if got := len(z.Searches()); got != 2 {
		t.Fatalf("got %d search requests, want one legacy and one constrained search", got)
	}
}
