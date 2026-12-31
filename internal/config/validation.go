package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

var domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if c.Version != SupportedVersion {
		add("version: unsupported configuration version %d (supported: %d)", c.Version, SupportedVersion)
	}

	if c.Zoekt.Address == "" {
		add("zoekt.address: required")
	} else if !hostPort(c.Zoekt.Address) {
		add("zoekt.address: must be host:port")
	}

	if h := c.GitHistory; h != nil {
		if h.Path == "" {
			add("gitHistory.path: required")
		}
		if h.PollInterval <= 0 || h.PollInterval > 5*time.Minute {
			add("gitHistory.pollInterval: must be positive and at most 5m")
		}
	}

	if c.SCIP != nil {
		errs = append(errs, validateSCIP(c.SCIP)...)
	}

	l := c.Listen
	switch {
	case l.Stdio != nil && l.HTTP != nil:
		add("listen: only one of stdio or http may be set")
	case l.Stdio == nil && l.HTTP == nil:
		add("listen: one of stdio or http is required, as in stdio: {}")
	case l.HTTP != nil:
		if !hostPort(l.HTTP.Address) {
			add("listen.http.address: must be host:port, as in :8080 or 127.0.0.1:8080")
		}
		if l.HTTP.ShutdownTimeout <= 0 {
			add("listen.http.shutdownTimeout: must be a positive duration")
		}
	}

	a := c.Authentication
	switch n := countSet(a.None != nil, a.Google != nil, a.OIDC != nil); {
	case n > 1:
		add("authentication: only one of none, google or oidc may be set")
	case n == 0:
		add("authentication: one of none, google or oidc is required, as in none: {}")
	case a.None != nil:
		if l.HTTP != nil && !loopback(l.HTTP.Address) {
			add("authentication.none: allowed only with listen.stdio or a loopback listen.http.address such as 127.0.0.1:8080, not %q", l.HTTP.Address)
		}
	default:
		name := "google"
		if a.OIDC != nil {
			name = "oidc"
		}
		if l.HTTP == nil {
			add("authentication.%s: requires listen.http", name)
		} else {
			errs = append(errs, validatePublicURL(l.HTTP.PublicURL, l.HTTP.Address)...)
		}
	}
	if g := a.Google; g != nil {
		if g.ClientID == "" {
			add("authentication.google.clientID: required")
		}
		if len(g.AllowedDomains) == 0 {
			add("authentication.google.allowedDomains: at least one domain is required")
		}
		errs = append(errs, validateDomains("authentication.google.allowedDomains", g.AllowedDomains)...)
		if g.CacheTTL <= 0 || g.CacheTTL > MaxCacheTTL {
			add("authentication.google.cacheTTL: must be a positive duration of at most %s", MaxCacheTTL)
		}
		errs = append(errs, validateTestEndpoint("authentication.google.tokeninfoURL", g.TokeninfoURL, DefaultTokeninfoURL)...)
		errs = append(errs, validateTestEndpoint("authentication.google.discoveryURL", g.DiscoveryURL, DefaultGoogleDiscoveryURL)...)
	}
	if o := a.OIDC; o != nil {
		errs = append(errs, validateEndpoint("authentication.oidc.issuer", o.Issuer)...)
		if o.Audience == "" {
			add("authentication.oidc.audience: required")
		}
		if len(o.AllowedDomains) == 0 {
			add("authentication.oidc.allowedDomains: at least one domain is required")
		}
		errs = append(errs, validateDomains("authentication.oidc.allowedDomains", o.AllowedDomains)...)
		if o.JWKSURL != "" {
			errs = append(errs, validateEndpoint("authentication.oidc.jwksURL", o.JWKSURL)...)
		}
	}

	pluginTools, pluginErrs := validatePlugins(c.Plugins)
	errs = append(errs, pluginErrs...)

	if len(c.Authorization.Tools) > 0 && a.Google == nil && a.OIDC == nil {
		add("authorization.tools: needs google or oidc authentication, which identify callers by email")
	}
	known := append(tools.Tools(), pluginTools...)
	for _, name := range slices.Sorted(maps.Keys(c.Authorization.Tools)) {
		p := "authorization.tools." + name
		if !slices.Contains(known, tools.Tool(name)) {
			why := "unknown tool"
			if now, ok := renamedTools[name]; ok {
				why = name + " is now " + now
			}
			add("%s: %s (known: %s)", p, why, joinTools(known))
			continue
		}
		rule := c.Authorization.Tools[name]
		if len(rule.AllowedEmails) == 0 && len(rule.AllowedDomains) == 0 {
			add("%s: list at least one of allowedEmails or allowedDomains", p)
		}
		for i, e := range rule.AllowedEmails {
			local, domain, ok := strings.Cut(e, "@")
			if !ok || local == "" || strings.ToLower(e) != e || !domainRE.MatchString(domain) {
				add("%s.allowedEmails[%d]: must be a lowercase email address", p, i)
			}
		}
		errs = append(errs, validateDomains(p+".allowedDomains", rule.AllowedDomains)...)
	}

	r := c.Authorization.Repositories
	switch n := countSet(r.None != nil, r.GitHub != nil); {
	case n > 1:
		add("authorization.repositories: only one of none or github may be set")
	case n == 0 && a.None == nil:
		add("authorization.repositories: required with google or oidc authentication, as in none: {} or github: {...}")
	case r.GitHub != nil:
		if a.Google == nil && a.OIDC == nil {
			add("authorization.repositories.github: needs google or oidc authentication, which identify callers by email")
		}
		errs = append(errs, validateGitHub("authorization.repositories.github", r.GitHub)...)
	}

	return errors.Join(errs...)
}

func validateSCIP(sc *SCIP) []error {
	var errs []error
	add := func(msg string) {
		errs = append(errs, errors.New(msg))
	}
	switch countSet(sc.Source.Dir != nil, sc.Source.File != nil) {
	case 0:
		add("scip.source: one of dir or file is required, as in dir: {path: /mnt/index/scip}")
	case 2:
		add("scip.source: only one of dir or file may be set")
	}
	if d := sc.Source.Dir; d != nil {
		if d.Path == "" {
			add("scip.source.dir.path: required")
		}
		if d.PollInterval <= 0 {
			add("scip.source.dir.pollInterval: must be a positive duration")
		}
	}
	if f := sc.Source.File; f != nil {
		if f.Path == "" {
			add("scip.source.file.path: required")
		}
	}
	if sc.CacheBytes < 0 {
		add("scip.cacheBytes: must not be negative")
	}
	return errs
}

var (
	pluginNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	pluginToolRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

func validatePlugins(plugins []Plugin) ([]tools.Tool, []error) {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	seenPlugins := make(map[string]bool, len(plugins))
	seenTools := map[string]bool{}
	var declared []tools.Tool
	for i, pl := range plugins {
		p := fmt.Sprintf("plugins[%d]", i)
		switch {
		case pl.Name == "":
			add("%s.name: required", p)
		case !pluginNameRE.MatchString(pl.Name):
			add("%s.name: must match ^[a-z0-9][a-z0-9_-]{0,63}$", p)
		case seenPlugins[pl.Name]:
			add("%s.name: %s is listed twice", p, pl.Name)
		default:
			seenPlugins[pl.Name] = true
		}

		if err := checkPluginEndpoint(pl.Endpoint); err != nil {
			add("%s.endpoint: %w", p, err)
		}

		if len(pl.Tools) == 0 {
			add("%s.tools: at least one tool is required", p)
			continue
		}
		for j, name := range pl.Tools {
			tp := fmt.Sprintf("%s.tools[%d]", p, j)
			switch {
			case !pluginToolRE.MatchString(name):
				add("%s: must match ^[a-z][a-z0-9_]{0,63}$", tp)
			case tools.IsReserved(tools.Tool(name)):
				add("%s: %s is a reserved tool name", tp, name)
			case seenTools[name]:
				add("%s: %s is listed twice", tp, name)
			default:
				seenTools[name] = true
				declared = append(declared, tools.Tool(name))
			}
		}
	}
	return declared, errs
}

func checkPluginEndpoint(raw string) error {
	if err := CheckEndpoint(raw); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must not include a query or fragment")
	}
	return nil
}

// orgRE is GitHub's rule for an organization name, lowercased: letters,
// digits and single hyphens, neither first nor last, at most 39 characters.
var orgRE = regexp.MustCompile(`^[a-z0-9](-?[a-z0-9])*$`)

var googleKMSKeyVersionRE = regexp.MustCompile(`^projects/[a-zA-Z0-9][a-zA-Z0-9_.:-]*/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+/cryptoKeyVersions/[1-9][0-9]*$`)

func validateGitHub(p string, g *GitHub) []error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	if len(g.Orgs) == 0 {
		add("%s.orgs: at least one organization is required", p)
	}
	for i, org := range g.Orgs {
		switch {
		case len(org) > 39 || !orgRE.MatchString(org):
			add("%s.orgs[%d]: must be a lowercase GitHub organization name such as example-org", p, i)
		case slices.Index(g.Orgs, org) < i:
			add("%s.orgs[%d]: %s is listed twice", p, i, org)
		}
	}
	switch countSet(g.App != nil, g.Token != nil) {
	case 0:
		add("%s: one of app or token is required", p)
	case 2:
		add("%s: only one of app or token may be set", p)
	}
	if g.App != nil {
		if g.App.ID <= 0 {
			add("%s.app.id: must be the GitHub App's numeric ID", p)
		}
		switch countSet(g.App.PrivateKey != nil, g.App.GoogleKMSKeyVersion != "") {
		case 0:
			add("%s.app: one of privateKey or googleKMSKeyVersion is required", p)
		case 2:
			add("%s.app: only one of privateKey or googleKMSKeyVersion may be set", p)
		}
		if g.App.PrivateKey != nil {
			errs = append(errs, validateSecret(p+".app.privateKey", *g.App.PrivateKey)...)
		}
		if v := g.App.GoogleKMSKeyVersion; v != "" && !googleKMSKeyVersionRE.MatchString(v) {
			add("%s.app.googleKMSKeyVersion: must be a Cloud KMS resource name with a numeric cryptoKeyVersions segment", p)
		}
	}
	if g.Token != nil {
		errs = append(errs, validateSecret(p+".token", *g.Token)...)
	}
	errs = append(errs, validateEndpoint(p+".apiURL", g.APIURL)...)
	if g.Refresh < MinRefresh || g.Refresh > MaxRefresh {
		add("%s.refresh: must be between %s and %s", p, MinRefresh, MaxRefresh)
	}
	switch {
	case g.MaxStale <= 0 || g.MaxStale > MaxMaxStale:
		add("%s.maxStale: must be a positive duration of at most %s", p, MaxMaxStale)
	case g.MaxStale < 2*g.Refresh:
		add("%s.maxStale: must be at least twice refresh (%s), so that one failed refresh does not hide every repository", p, g.Refresh)
	}
	if g.IdentityTTL <= 0 || g.IdentityTTL > MaxIdentityTTL {
		add("%s.identityTTL: must be a positive duration of at most %s", p, MaxIdentityTTL)
	}
	switch id := g.Identity; countSet(id.File != nil, id.Link != nil) {
	case 0:
		add("%s.identity: one of file or link is required, as in file: {path: /etc/zoekt-mcp-server/github-users.yaml}", p)
	case 2:
		add("%s.identity: only one of file or link may be set", p)
	default:
		if id.File != nil && id.File.Path == "" {
			add("%s.identity.file.path: required", p)
		}
		if id.Link != nil {
			errs = append(errs, validateLink(p+".identity.link", id.Link)...)
		}
	}
	return errs
}

func validateLink(p string, l *IdentityLink) []error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	if l.OIDC.ClientID == "" {
		add("%s.oidc.clientID: required", p)
	}
	errs = append(errs, validateSecret(p+".oidc.clientSecret", l.OIDC.ClientSecret)...)
	if l.GitHub.ClientID == "" {
		add("%s.github.clientID: required", p)
	}
	errs = append(errs, validateSecret(p+".github.clientSecret", l.GitHub.ClientSecret)...)
	errs = append(errs, validateEndpoint(p+".github.webURL", l.GitHub.WebURL)...)
	switch st := l.Store; {
	case st.File == nil && st.GCS == nil:
		add("%s.store: one of file or gcs is required, as in gcs: {bucket: zoekt-mcp-links}", p)
	case st.File != nil && st.GCS != nil:
		add("%s.store: only one of file or gcs may be set", p)
	case st.File != nil:
		if st.File.Path == "" {
			add("%s.store.file.path: required", p)
		}
	default:
		if !bucketName(st.GCS.Bucket) {
			add("%s.store.gcs.bucket: must be a Cloud Storage bucket name: lowercase letters, digits, dashes, underscores and dots, 3 to 63 characters between dots, starting and ending with a letter or digit, not an IP address, and without goog", p)
		}
		if !objectName(st.GCS.Object) {
			add("%s.store.gcs.object: must be a Cloud Storage object name: 1 to 1024 bytes of UTF-8 without control characters, other than . or .. or a name under .well-known/acme-challenge/", p)
		}
		errs = append(errs, validateTestEndpoint(p+".store.gcs.endpoint", st.GCS.Endpoint, DefaultGCSEndpoint)...)
	}
	return errs
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*[a-z0-9]$`)

// bucketName follows Cloud Storage's bucket naming rules, so a typo fails
// here rather than on the first link.
func bucketName(b string) bool {
	if !bucketRE.MatchString(b) || len(b) < 3 || len(b) > 222 || !strings.Contains(b, ".") && len(b) > 63 ||
		strings.HasPrefix(b, "goog") || strings.Contains(b, "google") || strings.Contains(b, "..") {
		return false
	}
	for c := range strings.SplitSeq(b, ".") {
		if len(c) > 63 {
			return false
		}
	}
	_, err := netip.ParseAddr(b)
	return err != nil
}

func objectName(o string) bool {
	return o != "" && len(o) <= 1024 && utf8.ValidString(o) && o != "." && o != ".." &&
		!strings.HasPrefix(o, ".well-known/acme-challenge/") && !strings.ContainsFunc(o, unicode.IsControl)
}

// validateSecret checks the shape of a reference without reading the
// secret, which the server does once at start.
func validateSecret(p string, r SecretRef) []error {
	switch {
	case r.File != "" && r.Env != "":
		return []error{fmt.Errorf("%s: only one of file or env may be set", p)}
	case r.File == "" && r.Env == "":
		return []error{fmt.Errorf("%s: one of file or env is required", p)}
	}
	return nil
}

// validatePublicURL allows http only on a loopback listener, because a
// bearer token sent over http to any other listener crosses a network in
// clear text.
func validatePublicURL(raw, listener string) []error {
	const p = "listen.http.publicURL"
	if raw == "" {
		return []error{fmt.Errorf("%s: required with google or oidc authentication", p)}
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.User != nil:
		return []error{fmt.Errorf("%s: must be an absolute URL such as https://zoekt-mcp.example.com", p)}
	case u.Scheme != "https" && (u.Scheme != "http" || !loopback(listener)):
		return []error{fmt.Errorf("%s: must use https unless listen.http.address is a loopback address", p)}
	case u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "":
		return []error{fmt.Errorf("%s: must be an origin with no path, query or fragment", p)}
	}
	return nil
}

// CheckEndpoint is the one rule for a URL that the server sends tokens to or
// trusts keys from, whether configured or learned from an identity provider.
// http is allowed on a loopback host for a local identity provider or a test
// fake.
func CheckEndpoint(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.User != nil:
		return errors.New("must be an absolute https URL")
	case u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname())):
		return errors.New("must use https, or http on a loopback host")
	}
	return nil
}

func validateEndpoint(p, raw string) []error {
	if err := CheckEndpoint(raw); err != nil {
		return []error{fmt.Errorf("%s: %w", p, err)}
	}
	return nil
}

// validateTestEndpoint is for a field that only a test changes. Any other
// host there would decide which tokens are valid or receive the server's
// credentials, so a typo or a tampered file must not reach production.
func validateTestEndpoint(p, raw, def string) []error {
	if raw == def {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || CheckEndpoint(raw) != nil || !loopbackHost(u.Hostname()) {
		return []error{fmt.Errorf("%s: only a test sets this, so it must be %s or a URL on a loopback host", p, def)}
	}
	return nil
}

func validateDomains(p string, domains []string) []error {
	var errs []error
	for i, d := range domains {
		if !domainRE.MatchString(d) {
			errs = append(errs, fmt.Errorf("%s[%d]: must be a lowercase domain such as example.com", p, i))
		}
	}
	return errs
}

func hostPort(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	return err == nil && port != ""
}

// An empty host, as in ":8080", listens on every interface.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && loopbackHost(host)
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func countSet(set ...bool) int {
	n := 0
	for _, s := range set {
		if s {
			n++
		}
	}
	return n
}

// renamedTools are the tools that took Sourcegraph's names, so that a rule
// for an old name fails with its replacement instead of guarding nothing.
var renamedTools = map[string]string{
	"search_code": "keyword_search",
	"find_symbol": "keyword_search with type:symbol",
}

func joinTools(ts []tools.Tool) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = string(t)
	}
	return strings.Join(names, ", ")
}
