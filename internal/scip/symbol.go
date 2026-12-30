package scip

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	scippb "github.com/scip-code/scip/bindings/go/scip"
)

// CanonicalizeSymbol normalizes a SCIP symbol string for storage and lookup.
//
// Local symbols ("local <id>") return isLocal=true with empty normKey and
// version and must never enter the global SQLite tables.
//
// Global symbols with an anonymous package name ("" or ".") are namespaced
// with "repo:<repoName>" so anonymous packages in different repositories do not
// collide. normKey replaces the package version with "*" while preserving
// scheme, manager, package name, and descriptors.
func CanonicalizeSymbol(sym, repoName string) (canonical, normKey, version string, isLocal bool) {
	if scippb.IsLocalSymbol(sym) {
		return sym, "", "", true
	}
	parsed, err := scippb.ParseSymbol(sym)
	if err != nil {
		return sym, sym, "", false
	}

	pkg := parsed.GetPackage()
	if pkg == nil {
		pkg = &scippb.Package{}
	}
	pkgName := pkg.Name
	anonymous := pkgName == "" || pkgName == "."
	if anonymous && repoName != "" {
		pkgName = "repo:" + repoName
	}

	version = pkg.Version
	if version == "." {
		version = ""
	}

	canonSym := &scippb.Symbol{
		Scheme: parsed.Scheme,
		Package: &scippb.Package{
			Manager: pkg.Manager,
			Name:    pkgName,
			Version: pkg.Version,
		},
		Descriptors: parsed.Descriptors,
	}
	canonical = scippb.VerboseSymbolFormatter.FormatSymbol(canonSym)

	normSym := &scippb.Symbol{
		Scheme: parsed.Scheme,
		Package: &scippb.Package{
			Manager: pkg.Manager,
			Name:    pkgName,
			Version: "*",
		},
		Descriptors: parsed.Descriptors,
	}
	normKey = scippb.VerboseSymbolFormatter.FormatSymbol(normSym)
	return canonical, normKey, version, false
}

// TruncateUTF8 returns s truncated to at most maxBytes bytes without splitting
// a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ValidateRelativePath rejects empty, absolute, non-UTF-8, NUL-containing,
// backslash-containing, or parent-traversal relative paths.
func ValidateRelativePath(p string) (string, error) {
	if p == "" {
		return "", errors.New("empty document path")
	}
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("invalid UTF-8 document path %q", p)
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("document path contains NUL byte %q", p)
	}
	if strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("non-relative document path %q", p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid path segment in %q", p)
		}
	}
	return p, nil
}
