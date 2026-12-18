package index

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/grafana/regexp"
	"github.com/sourcegraph/zoekt/languages"
	"github.com/sourcegraph/zoekt/query"
)

// Keyword is a parsed keyword_search query. Only ParseKeyword makes one, so
// Search sends Zoekt nothing but the node types it builds.
type Keyword struct {
	expr    query.Q
	repos   []query.Q
	rev     string
	count   int
	symbols bool
	suffix  *SuffixRequest
}

// CountAll is the Count of count:all.
const CountAll = 1 << 30

// Count is N of count:N, or 0 without it.
func (k Keyword) Count() int { return k.count }

// Symbols is true for type:symbol, whose terms match ctags definitions.
func (k Keyword) Symbols() bool { return k.symbols }

// filters are every key ParseKeyword accepts, in the order its errors list
// them. global filters apply to the whole query rather than to a node.
var (
	filters = []string{"repo", "file", "lang", "case", "count", "rev", "type"}
	global  = map[string]bool{"case": true, "count": true, "rev": true, "type": true}
)

type tokKind int

const (
	tAtom tokKind = iota
	tOpen
	tClose
	tAnd
	tOr
	tNot
)

type atomKind int

const (
	aLiteral atomKind = iota
	aRegex
	aFilter
	aSuffix
)

type token struct {
	kind  tokKind
	atom  atomKind
	key   string
	value string
}

// ParseKeyword reads Sourcegraph's keyword syntax. Bare words are literal
// substrings, which is the difference from query.Parse, where they are
// regular expressions. Every error is a QueryError.
func ParseKeyword(text string) (Keyword, error) {
	k, _, err := ParseKeywordWithProvider(text, nil)
	return k, err
}

func parseKeywordTokens(toks []token) (Keyword, error) {
	var k Keyword
	caseSensitive := false
	seen := map[string]bool{}
	depth := 0
	kept := toks[:0]
	for i, t := range toks {
		switch t.kind {
		case tOpen:
			depth++
		case tClose:
			depth--
		}
		if t.kind != tAtom || t.atom != aFilter || !global[t.key] {
			kept = append(kept, t)
			continue
		}
		if depth > 0 || (i > 0 && toks[i-1].kind == tNot) {
			return Keyword{}, queryError("%s: applies to the whole query, so it cannot be inside parentheses or negated", t.key)
		}
		if seen[t.key] {
			return Keyword{}, queryError("%s: appears twice", t.key)
		}
		seen[t.key] = true
		switch t.key {
		case "case":
			switch strings.ToLower(t.value) {
			case "yes":
				caseSensitive = true
			case "no":
			default:
				return Keyword{}, queryError("case: takes yes or no, not %q", t.value)
			}
		case "count":
			n, err := strconv.Atoi(t.value)
			switch {
			case strings.EqualFold(t.value, "all"):
				n = CountAll
			case err != nil || n < 1:
				return Keyword{}, queryError("count: takes a positive number or all, not %q", t.value)
			}
			k.count = n
		case "rev":
			k.rev = t.value
		case "type":
			switch strings.ToLower(t.value) {
			case "symbol":
				k.symbols = true
			case "file":
			default:
				return Keyword{}, queryError("type: takes symbol or file, not %s; the index holds no commits or diffs", t.value)
			}
		}
	}
	p := parser{toks: kept, caseSensitive: caseSensitive, symbols: k.symbols}
	expr, err := p.or(false)
	if err != nil {
		return Keyword{}, err
	}
	if p.pos < len(p.toks) {
		return Keyword{}, queryError("unexpected )")
	}
	if expr == nil {
		return Keyword{}, queryError("the query has no search terms or filters")
	}
	if k.rev != "" && len(p.repos) == 0 {
		return Keyword{}, queryError(`rev: needs a repo: filter, as in repo:^github\.com/org/name$ rev:HEAD`)
	}
	k.expr, k.repos = expr, p.repos
	return k, nil
}

func queryError(format string, args ...any) *QueryError {
	return &QueryError{Msg: fmt.Sprintf(format, args...)}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// lex splits text into words at spaces, except inside a quoted string or a
// /regex/, and splits each word into tokens. Its depth counts the groups
// open so far, so that a ")" with no group open stays literal text.
func lex(text string, provider KeywordProvider) ([]token, error) {
	var toks []token
	depth := 0
	for i := 0; i < len(text); {
		if isSpace(text[i]) {
			i++
			continue
		}
		end, delimited, err := wordEnd(text, i)
		if err != nil {
			return nil, err
		}
		word, err := lexWord(text[i:end], delimited, &depth, provider)
		if err != nil {
			return nil, err
		}
		toks = append(toks, word...)
		i = end
	}
	return toks, nil
}

// wordEnd finds the end of the word at i. delimited is true when the word's
// atom is a quoted string or a /regex/, whose parentheses do not count.
func wordEnd(s string, i int) (end int, delimited bool, err error) {
	j := i
	if negates(s[j:]) {
		j++
	}
	for j < len(s) && s[j] == '(' {
		j++
	}
	atom := j
	j += len(filterPrefix(s[atom:]))
	switch {
	case j < len(s) && s[j] == '"':
		j, err = quoteEnd(s, j)
		if err != nil {
			return 0, false, err
		}
		delimited = true
	case j == atom && j < len(s) && s[j] == '/':
		if e, ok := slashEnd(s, j); ok {
			j, delimited = e, true
		}
	}
	for j < len(s) && !isSpace(s[j]) {
		j++
	}
	return j, delimited, nil
}

// filterPrefix is "key:" when s starts with letters and a colon.
func filterPrefix(s string) string {
	n := 0
	for n < len(s) && (s[n] >= 'a' && s[n] <= 'z' || s[n] >= 'A' && s[n] <= 'Z') {
		n++
	}
	if n == 0 || n >= len(s) || s[n] != ':' {
		return ""
	}
	return s[:n+1]
}

// quoteEnd returns the index after the quote that closes the one at i.
func quoteEnd(s string, i int) (int, error) {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		}
	}
	return 0, queryError(`unterminated quote; end the phrase with ", and write \" for a quote inside it`)
}

// slashEnd finds the slash that closes a regex at i: the next unescaped one
// followed by a space, a ")" or the end. "//" alone is a literal word.
func slashEnd(s string, i int) (int, bool) {
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\':
			j++
		case s[j] == '/' && j > i+1 && (j+1 == len(s) || isSpace(s[j+1]) || s[j+1] == ')'):
			return j + 1, true
		}
	}
	return 0, false
}

// negates is true for a word that starts with - and then a letter, a digit,
// a quote, a slash or a parenthesis, so that -> and --flag stay literal.
func negates(w string) bool {
	if len(w) < 2 || w[0] != '-' {
		return false
	}
	c := w[1]
	return c == '_' || c == '"' || c == '/' || c == '(' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func lexWord(w string, delimited bool, depth *int, provider KeywordProvider) ([]token, error) {
	var toks []token
	if negates(w) {
		toks = append(toks, token{kind: tNot})
		w = w[1:]
	}
	lead := len(w) - len(strings.TrimLeft(w, "("))
	trail := len(w) - len(strings.TrimRight(w, ")"))
	// The ordinary lexer retains balanced parentheses on bare words.
	// If they wrap a recognized suffix instead, reject the opt-in syntax
	// rather than silently converting it into an ordinary literal.
	if provider != nil && !delimited && lead > 0 && trail > 0 && lead+trail < len(w) &&
		provider.RecognizesKeywordTerm(w[lead:len(w)-trail]) {
		return nil, queryError("keyword suffix terms do not support groups")
	}
	opens, closes := lead, trail
	if !delimited {
		// A bare word's parentheses are its own text when they balance, so
		// that panic(, foo() and (*T).M stay literal.
		n := strings.Count(w, "(") - strings.Count(w, ")")
		opens, closes = min(lead, max(n, 0)), min(trail, max(-n, 0))
	}
	if opens+closes > len(w) {
		closes = len(w) - opens
	}
	for range opens {
		toks = append(toks, token{kind: tOpen})
		*depth++
	}
	closes = min(closes, *depth)
	core := w[opens : len(w)-closes]
	if core != "" {
		t, err := atom(core, delimited, provider)
		if err != nil {
			return nil, err
		}
		toks = append(toks, t)
	}
	for range closes {
		toks = append(toks, token{kind: tClose})
		*depth--
	}
	return toks, nil
}

func atom(core string, delimited bool, provider KeywordProvider) (token, error) {
	switch core {
	case "AND":
		return token{kind: tAnd}, nil
	case "OR":
		return token{kind: tOr}, nil
	case "NOT":
		return token{kind: tNot}, nil
	}
	if prefix := filterPrefix(core); prefix != "" {
		key, value := strings.ToLower(prefix[:len(prefix)-1]), core[len(prefix):]
		known := false
		for _, f := range filters {
			known = known || f == key
		}
		if !known && !delimited && provider != nil && provider.RecognizesKeywordTerm(core) {
			return token{kind: tAtom, atom: aSuffix, value: core}, nil
		}
		switch {
		case known:
			if strings.HasPrefix(value, `"`) {
				v, err := unquote(value)
				if err != nil {
					return token{}, err
				}
				value = v
			}
			if value == "" {
				return token{}, queryError("%s: needs a value", key)
			}
			return token{kind: tAtom, atom: aFilter, key: key, value: value}, nil
		case !strings.HasPrefix(value, ":") && !strings.HasPrefix(value, "/"):
			return token{}, queryError(`unknown filter %s: (supported: %s:). To search for the text, quote it, as in "%s"`,
				key, strings.Join(filters, ":, "), strings.ReplaceAll(core, `"`, `\"`))
		}
	}
	if !delimited && provider != nil && filterPrefix(core) == "" && provider.RecognizesKeywordTerm(core) {
		return token{kind: tAtom, atom: aSuffix, value: core}, nil
	}
	if delimited && core[0] == '"' {
		v, err := unquote(core)
		if err != nil {
			return token{}, err
		}
		if v == "" {
			return token{}, queryError("empty quotes")
		}
		return token{kind: tAtom, atom: aLiteral, value: v}, nil
	}
	if delimited && core[0] == '/' {
		return token{kind: tAtom, atom: aRegex, value: core[1 : len(core)-1]}, nil
	}
	return token{kind: tAtom, atom: aLiteral, value: core}, nil
}

// unquote reads a whole quoted string, where a backslash takes the next
// character as it is.
func unquote(s string) (string, error) {
	end, err := quoteEnd(s, 0)
	if err != nil {
		return "", err
	}
	if end != len(s) {
		return "", queryError("unexpected %q after the closing quote; put a space between the two", s[end:])
	}
	var b strings.Builder
	for i := 1; i < end-1; i++ {
		if s[i] == '\\' {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

type parser struct {
	toks          []token
	pos           int
	caseSensitive bool
	symbols       bool
	// repos are the repo: filters outside any NOT, which rev: applies to.
	repos []query.Q
}

func (p *parser) peek() tokKind {
	if p.pos >= len(p.toks) {
		return -1
	}
	return p.toks[p.pos].kind
}

func (p *parser) or(negated bool) (query.Q, error) {
	first, err := p.and(negated)
	if err != nil {
		return nil, err
	}
	qs := []query.Q{first}
	for p.peek() == tOr {
		p.pos++
		next, err := p.and(negated)
		if err != nil {
			return nil, err
		}
		if first == nil || next == nil {
			return nil, queryError("OR needs a term on each side")
		}
		qs = append(qs, next)
	}
	if len(qs) == 1 {
		return first, nil
	}
	return query.NewOr(qs...), nil
}

func (p *parser) and(negated bool) (query.Q, error) {
	var qs []query.Q
	for {
		switch p.peek() {
		case tOr, tClose, -1:
			switch len(qs) {
			case 0:
				return nil, nil
			case 1:
				return qs[0], nil
			}
			return query.NewAnd(qs...), nil
		case tAnd:
			p.pos++
			if len(qs) == 0 || p.peek() == tOr || p.peek() == tClose || p.peek() == tAnd || p.peek() == -1 {
				return nil, queryError("AND needs a term on each side")
			}
			continue
		}
		q, err := p.unary(negated)
		if err != nil {
			return nil, err
		}
		qs = append(qs, q)
	}
}

func (p *parser) unary(negated bool) (query.Q, error) {
	if p.peek() == tNot {
		p.pos++
		switch p.peek() {
		case tOr, tAnd, tClose, -1:
			return nil, queryError("NOT needs a term after it")
		}
		q, err := p.unary(!negated)
		if err != nil {
			return nil, err
		}
		return &query.Not{Child: q}, nil
	}
	t := p.toks[p.pos]
	p.pos++
	if t.kind == tOpen {
		q, err := p.or(negated)
		if err != nil {
			return nil, err
		}
		if p.peek() != tClose {
			return nil, queryError("missing ) to close a (; quote a word to search for a parenthesis, as in \"(\"")
		}
		p.pos++
		if q == nil {
			return nil, queryError("empty parentheses")
		}
		return q, nil
	}
	return p.build(t, negated)
}

func (p *parser) build(t token, negated bool) (query.Q, error) {
	switch t.atom {
	case aLiteral:
		return p.term(&query.Substring{Pattern: t.value, CaseSensitive: p.caseSensitive}), nil
	case aRegex:
		q, err := query.RegexpQuery(t.value, false, false)
		if err != nil {
			return nil, queryError("invalid regular expression /%s/: %v", t.value, err)
		}
		setCase(q, p.caseSensitive)
		return p.term(q), nil
	}
	switch t.key {
	case "repo":
		re, err := regexp.Compile("(?i)" + t.value)
		if err != nil {
			return nil, queryError("invalid repo: %v", err)
		}
		q := &query.Repo{Regexp: re}
		if !negated {
			p.repos = append(p.repos, q)
		}
		return q, nil
	case "file":
		q, err := query.RegexpQuery(t.value, false, true)
		if err != nil {
			return nil, queryError("invalid file: %v", err)
		}
		return q, nil
	default:
		lang, ok := languages.GetLanguageByNameOrAlias(t.value)
		if !ok {
			return nil, queryError("unknown language %s in lang:", t.value)
		}
		return &query.Language{Language: lang}, nil
	}
}

func (p *parser) term(q query.Q) query.Q {
	if p.symbols {
		return &query.Symbol{Expr: q}
	}
	return q
}

func setCase(q query.Q, caseSensitive bool) {
	switch q := q.(type) {
	case *query.Substring:
		q.CaseSensitive = caseSensitive
	case *query.Regexp:
		q.CaseSensitive = caseSensitive
	}
}
