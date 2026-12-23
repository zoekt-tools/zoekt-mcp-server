package index_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/fakezoekt"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
)

// sent parses text as keyword_search does, searches an All view, and returns
// what Zoekt received under the default branch.
func sent(t *testing.T, text string) (string, error) {
	t.Helper()

	k, err := index.ParseKeyword(text)
	if err != nil {
		return "", err
	}

	view, fake := newView(t, index.All())

	_, err = view.Search(t.Context(), k, index.Want{Files: 5})
	if err != nil {
		return "", err
	}

	and, ok := fake.Searches()[0].Query.(*query.And)
	if !ok || len(and.Children) != 2 {
		t.Fatalf("%q: Zoekt received %s, want (and branch=\"HEAD\" ...)", text, fake.Searches()[0].Query)
	}

	return and.Children[1].String(), nil
}

func TestKeywordQueries(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ text, want string }{
		{`foo`, `substr:"foo"`},
		{`  foo   bar `, `(and substr:"foo" substr:"bar")`},
		{`foo OR bar`, `(or substr:"foo" substr:"bar")`},
		{`foo or and not bar`, `(and substr:"foo" substr:"or" substr:"and" substr:"not" substr:"bar")`},
		{`a AND b OR c`, `(or (and substr:"a" substr:"b") substr:"c")`},
		{`a OR b c`, `(or substr:"a" (and substr:"b" substr:"c"))`},
		{`a (b OR c)`, `(and substr:"a" (or substr:"b" substr:"c"))`},
		{`((a OR b) c)`, `(and (or substr:"a" substr:"b") substr:"c")`},
		{`NOT foo bar`, `(and (not substr:"foo") substr:"bar")`},
		{`-foo bar`, `(and (not substr:"foo") substr:"bar")`},
		{`-(a OR b)`, `(not (or substr:"a" substr:"b"))`},
		{`NOT (a OR b)`, `(not (or substr:"a" substr:"b"))`},
		{`foo-bar - x`, `(and substr:"foo-bar" substr:"-" substr:"x")`},
		{`"foo bar"`, `substr:"foo bar"`},
		{`"NOT a OR (b"`, `substr:"NOT a OR (b"`},
		{`"say \"hi\" \\ there"`, `substr:"say \"hi\" \\ there"`},
		{`("a b" OR c)`, `(or substr:"a b" substr:"c")`},
		{`-"a b"`, `(not substr:"a b")`},
		{`panic(`, `substr:"panic("`},
		{`foo()`, `substr:"foo()"`},
		{`()`, `substr:"()"`},
		{`(*Server).Close`, `substr:"(*Server).Close"`},
		{`(a OR b())`, `(or substr:"a" substr:"b()")`},
		{`(a OR fn(x))`, `(or substr:"a" substr:"fn(x)")`},
		{`a)`, `substr:"a)"`},
		{`[]byte`, `substr:"[]byte"`},
		{`a.b*c`, `substr:"a.b*c"`},
		{`/func\s+main/`, `regex:"func[\\t-\\n\\f-\\r ]+main"`},
		{`/a b/ c`, `(and substr:"a b" substr:"c")`},
		{`/a+ b/`, `regex:"a+ b"`},
		{`(/x|y/ OR z)`, `(or regex:"[x-y]" substr:"z")`},
		{`/foo/`, `substr:"foo"`},
		{`// TODO`, `(and substr:"//" substr:"TODO")`},
		{`/usr/bin`, `substr:"/usr/bin"`},
		{`case:yes Foo /Ba+r/ "Q x"`, `(and case_substr:"Foo" case_regex:"Ba+r" case_substr:"Q x")`},
		{`Foo case:no`, `substr:"Foo"`},
		{`repo:^github\.com/org/api$ foo`, `(and repo:(?i)^github\.com/org/api$ substr:"foo")`},
		{`(repo:^a$ OR repo:^b$) foo`, `(and (or repo:(?i)^a$ repo:(?i)^b$) substr:"foo")`},
		{`-repo:legacy foo`, `(and (not repo:(?i)legacy) substr:"foo")`},
		{`file:\.go$ foo`, `(and file_regex:"\\.go(?m:$)" substr:"foo")`},
		{`-file:_test\.go$ foo`, `(and (not file_regex:"_test\\.go(?m:$)") substr:"foo")`},
		{`file:"a b" foo`, `(and file_substr:"a b" substr:"foo")`},
		{`file:README`, `file_substr:"README"`},
		{`lang:go foo`, `(and lang:Go substr:"foo")`},
		{`lang:TypeScript foo`, `(and lang:TypeScript substr:"foo")`},
		{`repo:api`, `repo:(?i)api`},
		{`count:5 foo`, `substr:"foo"`},
		{`foo count:all`, `substr:"foo"`},
		{`REPO:api foo`, `(and repo:(?i)api substr:"foo")`},
		{`http://example.com/x`, `substr:"http://example.com/x"`},
		{`std::vector`, `substr:"std::vector"`},
		{`"localhost:8080"`, `substr:"localhost:8080"`},
		{`fmt.Errorf("x:%w"`, `substr:"fmt.Errorf(\"x:%w\""`},
		{`type:file foo`, `substr:"foo"`},
		{`type:symbol NewServer`, `sym:substr:"NewServer"`},
		{`NewServer TYPE:SYMBOL`, `sym:substr:"NewServer"`},
		{`type:symbol case:yes NewServer`, `sym:case_substr:"NewServer"`},
		{`type:symbol /^New.*Server$/`, `sym:regex:"(?m:^)New(?-s:.)*Server(?m:$)"`},
		{`type:symbol "New Server"`, `sym:substr:"New Server"`},
		{`type:symbol a OR b`, `(or sym:substr:"a" sym:substr:"b")`},
		{`type:symbol a AND NOT b`, `(and sym:substr:"a" (not sym:substr:"b"))`},
		{`type:symbol -b (a OR c)`, `(and (not sym:substr:"b") (or sym:substr:"a" sym:substr:"c"))`},
		{`type:symbol repo:api file:\.go$ lang:go -repo:old Run`, `(and repo:(?i)api file_regex:"\\.go(?m:$)" lang:Go (not repo:(?i)old) sym:substr:"Run")`},
		{`type:symbol count:3 Run`, `sym:substr:"Run"`},
		{`type:symbol repo:api`, `repo:(?i)api`},
	} {
		got, err := sent(t, tt.text)
		if err != nil {
			t.Errorf("%q: %v", tt.text, err)

			continue
		}

		if got != tt.want {
			t.Errorf("%q: Zoekt received %s, want %s", tt.text, got, tt.want)
		}
	}
}

func TestKeywordQueryErrors(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ text, want string }{
		{`"foo`, "unterminated quote"},
		{`foo "bar`, "unterminated quote"},
		{`"a\`, "unterminated quote"},
		{`"foo"bar`, `after the closing quote`},
		{`""`, "empty quotes"},
		{`(foo`, "missing )"},
		{`(a OR (b)`, "missing )"},
		{`( )`, "empty parentheses"},
		{`(a OR ( ))`, "empty parentheses"},
		{`foo OR`, "OR needs a term on each side"},
		{`OR foo`, "OR needs a term on each side"},
		{`foo AND OR bar`, "AND needs a term on each side"},
		{`AND`, "AND needs a term on each side"},
		{`foo NOT`, "NOT needs a term after it"},
		{`/a(/`, "invalid regular expression /a(/"},
		{`repo:(`, "invalid repo:"},
		{`file:[`, "invalid file:"},
		{`repo:`, "repo: needs a value"},
		{`lang:klingon foo`, "unknown language klingon"},
		{`localhost:8080`, "unknown filter localhost: (supported: repo:, file:, lang:, case:, count:, rev:, type:)"},
		{`select:repo foo`, "unknown filter select:"},
		{`case:maybe foo`, "case: takes yes or no"},
		{`count:0 foo`, "count: takes a positive number or all"},
		{`count:x foo`, "count: takes a positive number or all"},
		{`count:1 count:2 foo`, "count: appears twice"},
		{`(count:5 foo)`, "count: applies to the whole query"},
		{`-case:yes foo`, "case: applies to the whole query"},
		{`NOT rev:HEAD repo:a foo`, "rev: applies to the whole query"},
		{`count:5`, "no search terms or filters"},
		{`rev:HEAD foo`, "rev: needs a repo: filter"},
		{"foo \xff", "not valid UTF-8"},
		{`type:commit foo`, "type: takes symbol or file, not commit"},
		{`type:diff foo`, "type: takes symbol or file"},
		{`type:repo foo`, "type: takes symbol or file"},
		{`type:path foo`, "type: takes symbol or file"},
		{`(type:symbol foo)`, "type: applies to the whole query"},
		{`-type:symbol foo`, "type: applies to the whole query"},
		{`type:symbol type:file foo`, "type: appears twice"},
	} {
		_, err := index.ParseKeyword(tt.text)
		if !isQueryError(err) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: got %v, want a QueryError with %q", tt.text, err, tt.want)
		}
	}

	_, err := index.ParseKeyword("localhost:8080")
	if err == nil || !strings.Contains(err.Error(), `"localhost:8080"`) {
		t.Errorf("an unknown filter does not say how to search for it literally: %v", err)
	}
}

func TestKeywordCount(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]int{"foo": 0, "count:7 foo": 7, "count:all foo": index.CountAll} {
		k, err := index.ParseKeyword(text)
		if err != nil || k.Count() != want {
			t.Errorf("%q: Count() = %d, %v, want %d", text, k.Count(), err, want)
		}
	}
}

func headRepo(name, version string) *zoekt.RepoListEntry {
	return &zoekt.RepoListEntry{
		Repository: zoekt.Repository{Name: name, Branches: []zoekt.RepositoryBranch{{Name: "HEAD", Version: version}}},
	}
}

func TestKeywordRevMustNameTheIndexedHEAD(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{headRepo(allowed, "5d7595b526e3fe79")}}, nil
	}}

	view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
	for _, tt := range []struct{ rev, err string }{
		{rev: "HEAD"},
		{rev: "5d7595b"},
		{rev: "5D7595B526E3FE79"},
		{rev: "5d7595", err: "the index holds only HEAD, at commit 5d7595b"},
		{rev: "abcdef0", err: "the index holds only HEAD, at commit 5d7595b"},
		{rev: "main", err: "the index holds only HEAD, at commit 5d7595b"},
	} {
		before := len(fake.Searches())

		k, err := index.ParseKeyword("repo:allowed rev:" + tt.rev + " foo")
		if err != nil {
			t.Fatal(err)
		}

		_, err = view.Search(t.Context(), k, index.Want{Files: 5})

		searched := len(fake.Searches()) > before
		switch {
		case tt.err == "" && (err != nil || !searched):
			t.Errorf("rev:%s: got %v, searched %v, want a search", tt.rev, err, searched)
		case tt.err != "" && (!isRevError(err) || !strings.Contains(err.Error(), tt.err) || searched):
			t.Errorf("rev:%s: got %v, searched %v, want a RevError with %q and no search", tt.rev, err, searched, tt.err)
		}
	}

	lists := fake.Lists()
	if len(lists) == 0 {
		t.Fatal("rev: was checked without listing the repositories")
	}

	inner := requireRestricted(t, lists[0])
	if inner.String() != "repo:(?i)allowed" {
		t.Errorf("rev: listed %s, want the query's repo: filter", inner)
	}
}

func TestRevisionOfOneRepository(t *testing.T) {
	t.Parallel()

	fake := &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{headRepo(allowed, "5d7595b526e3fe79")}}, nil
	}}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.Only(allowed))
	ctx := t.Context()

	err := view.Revision(ctx, allowed, "")
	if err != nil || len(fake.Lists()) != 0 {
		t.Errorf("no revision: got %v after %d lists, want nil after none", err, len(fake.Lists()))
	}

	for _, rev := range []string{"HEAD", "5d7595b", "5d7595b526e3fe79"} {
		err := view.Revision(ctx, allowed, rev)
		if err != nil {
			t.Errorf("revision %s: %v", rev, err)
		}
	}

	err = view.Revision(ctx, allowed, "main")
	if !isRevError(err) ||
		!strings.Contains(
			err.Error(),
			"revision main does not name the indexed commit of "+allowed+": the index holds only HEAD, at commit 5d7595b. Omit revision",
		) {
		t.Errorf("revision main: got %v", err)
	}

	for _, l := range fake.Lists() {
		if inner := requireRestricted(t, l); inner.String() != query.NewRepoSet(allowed).String() {
			t.Errorf("revision listed %s, want only %s", inner, allowed)
		}
	}
}

func isRevError(err error) bool {
	_, ok := errors.AsType[*index.RevError](err)

	return ok
}

func TestRevisionAcceptsTheRecordedDefaultBranch(t *testing.T) {
	t.Parallel()

	repo := headRepo(allowed, "5d7595b526e3fe79")
	repo.Repository.RawConfig = map[string]string{"default-branch": "main"}
	fake := &fakezoekt.Server{OnList: func(query.Q) (*zoekt.RepoList, error) {
		return &zoekt.RepoList{Repos: []*zoekt.RepoListEntry{repo}}, nil
	}}
	view := index.New(fakezoekt.Dial(t, fake)).View(index.All())

	err := view.Revision(t.Context(), allowed, "main")
	if err != nil {
		t.Errorf("revision main, the recorded default branch: %v", err)
	}

	_, err = view.Search(t.Context(), keyword(t, "repo:allowed rev:main x"), index.Want{Files: 1})
	if err != nil {
		t.Errorf("rev:main, the recorded default branch: %v", err)
	}

	err = view.Revision(t.Context(), allowed, "dev")
	if !isRevError(err) || !strings.Contains(err.Error(), "the index holds only HEAD, branch main at commit 5d7595b") {
		t.Errorf("revision dev: got %v, want a RevError that names the default branch", err)
	}
}
