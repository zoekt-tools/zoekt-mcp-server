package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const stdio = `
version: 1
zoekt:
  address: 127.0.0.1:6070
listen:
  stdio: {}
authentication:
  none: {}
`

const google = `
version: 1
zoekt:
  address: zoekt-webserver:6070
listen:
  http:
    address: :8080
    publicURL: https://zoekt-mcp.example.com
authentication:
  google:
    clientID: 1234567890-abc.apps.googleusercontent.com
    allowedDomains: [example.com]
authorization:
  repositories:
    none: {}
  tools:
    read_file:
      allowedDomains: [example.com]
      allowedEmails: [alice@partner.example]
`

const githubRepositories = `
authorization:
  repositories:
    github:
      orgs: [example-org, example-private]
      app:
        id: 12345
        privateKey: {file: /secrets/github-app.pem}
      identity:
        file: {path: /etc/zoekt-mcp-server/github-users.yaml}
`

const githubKMSKeyVersion = "projects/example-project/locations/global/keyRings/github/cryptoKeys/app/cryptoKeyVersions/1"

func TestGitHubAppWithGoogleKMS(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(withGitHub("privateKey: {file: /secrets/github-app.pem}", "googleKMSKeyVersion: "+githubKMSKeyVersion)))
	if err != nil {
		t.Fatal(err)
	}
	app := cfg.Authorization.Repositories.GitHub.App
	if app.PrivateKey != nil || app.GoogleKMSKeyVersion != githubKMSKeyVersion {
		t.Fatalf("GitHub App = %+v, want only the Cloud KMS key version", app)
	}
}

// withGitHub is google with authorization.repositories.github instead of
// none and no tool rules.
func withGitHub(edit ...string) string {
	auth, _, _ := strings.Cut(google, "authorization:")
	yaml := auth + strings.TrimPrefix(githubRepositories, "\n")
	for i := 0; i+1 < len(edit); i += 2 {
		yaml = strings.Replace(yaml, edit[i], edit[i+1], 1)
	}
	return yaml
}

func TestLoadExample(t *testing.T) {
	t.Parallel()
	cfg, err := Load("../../examples/local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen.Stdio == nil || cfg.Authentication.None == nil || cfg.Zoekt.Address != "127.0.0.1:6070" {
		t.Errorf("got %+v, want stdio, none and 127.0.0.1:6070", cfg)
	}
	if cfg.Authorization.Repositories.None == nil {
		t.Error("an absent authorization section must mean repositories none")
	}

	cfg, err = Load("../../examples/local-scip.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SCIP == nil || cfg.SCIP.Source.File == nil || cfg.SCIP.Source.File.Path == "" || cfg.SCIP.CacheBytes != DefaultSCIPCacheBytes {
		t.Errorf("local-scip.yaml: got scip %+v, want file source with default cacheBytes", cfg.SCIP)
	}

	cfg, err = Load("../../examples/google.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if g := cfg.Authentication.Google; cfg.Listen.HTTP == nil || g == nil || g.TokeninfoURL != DefaultTokeninfoURL {
		t.Errorf("got %+v, want http with google against Google's tokeninfo", cfg)
	}

	cfg, err = Load("../../examples/github.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if g := cfg.Authorization.Repositories.GitHub; g == nil || g.App == nil || g.Identity.File == nil {
		t.Errorf("got %+v, want github with an app and a file identity", cfg.Authorization.Repositories)
	}

	cfg, err = Load("../../examples/github-link.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Authorization.Repositories.GitHub.Identity.Link; l == nil || l.Store.File == nil || l.GitHub.WebURL != DefaultGitHubWebURL {
		t.Errorf("got %+v, want a link identity with a file store on github.com", cfg.Authorization.Repositories.GitHub.Identity)
	}
}

func TestHTTPShapesParseWithDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(google))
	if err != nil {
		t.Fatal(err)
	}
	if g := cfg.Authentication.Google; cfg.Listen.HTTP.ShutdownTimeout != DefaultShutdownTimeout || g.CacheTTL != DefaultCacheTTL || g.TokeninfoURL != DefaultTokeninfoURL {
		t.Errorf("defaults not applied: %+v %+v", cfg.Listen.HTTP, cfg.Authentication.Google)
	}
	if rule := cfg.Authorization.Tools["read_file"]; len(rule.AllowedDomains) != 1 || len(rule.AllowedEmails) != 1 {
		t.Errorf("read_file rule = %+v", rule)
	}

	oidc := strings.Replace(google, `  google:
    clientID: 1234567890-abc.apps.googleusercontent.com
    allowedDomains: [example.com]`, `  oidc:
    issuer: https://idp.example.com
    audience: zoekt-mcp
    allowedDomains: [example.com]`, 1)
	if cfg, err := Parse([]byte(oidc)); err != nil || cfg.Authentication.OIDC.Audience != "zoekt-mcp" {
		t.Errorf("oidc: %+v, %v", cfg, err)
	}
}

func TestGitHubParsesWithDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(withGitHub()))
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Authorization.Repositories.GitHub
	if cfg.Authorization.Repositories.None != nil || g == nil {
		t.Fatalf("repositories = %+v, want github alone", cfg.Authorization.Repositories)
	}
	if g.APIURL != DefaultGitHubAPIURL || g.Refresh != DefaultRefresh || g.MaxStale != DefaultMaxStale || g.IdentityTTL != DefaultIdentityTTL {
		t.Errorf("defaults not applied: %+v", g)
	}
	if g.App == nil || g.App.ID != 12345 || g.App.PrivateKey.File != "/secrets/github-app.pem" || g.Token != nil {
		t.Errorf("app = %+v, token = %+v", g.App, g.Token)
	}
	if g.Identity.File == nil || g.Identity.File.Path != "/etc/zoekt-mcp-server/github-users.yaml" {
		t.Errorf("identity = %+v", g.Identity)
	}

	token := withGitHub("      app:\n        id: 12345\n        privateKey: {file: /secrets/github-app.pem}\n", "      token: {env: GITHUB_TOKEN}\n      apiURL: http://127.0.0.1:9999\n      refresh: 1m\n      maxStale: 2m\n      identityTTL: 1h\n")
	cfg, err = Parse([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	if g := cfg.Authorization.Repositories.GitHub; g.Token == nil || g.Token.Env != "GITHUB_TOKEN" || g.APIURL != "http://127.0.0.1:9999" || g.Refresh != time.Minute || g.MaxStale != 2*time.Minute || g.IdentityTTL != time.Hour {
		t.Errorf("github = %+v", g)
	}
}

const linkIdentity = `        link:
          oidc: {clientID: 1234567890-web.apps.googleusercontent.com, clientSecret: {env: LINK_OIDC_SECRET}}
          github: {clientID: Iv1.abc, clientSecret: {file: /secrets/github-client-secret}}
          store: {file: {path: /data/github-links.json}}`

func withLink(edit ...string) string {
	return withGitHub(append([]string{"        file: {path: /etc/zoekt-mcp-server/github-users.yaml}", linkIdentity}, edit...)...)
}

func TestGitHubLinkParsesWithDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(withLink()))
	if err != nil {
		t.Fatal(err)
	}
	id := cfg.Authorization.Repositories.GitHub.Identity
	l := id.Link
	if id.File != nil || l == nil {
		t.Fatalf("identity = %+v, want link alone", id)
	}
	if l.OIDC.ClientID != "1234567890-web.apps.googleusercontent.com" || l.OIDC.ClientSecret.Env != "LINK_OIDC_SECRET" {
		t.Errorf("link.oidc = %+v", l.OIDC)
	}
	if l.GitHub.ClientID != "Iv1.abc" || l.GitHub.ClientSecret.File != "/secrets/github-client-secret" || l.GitHub.WebURL != DefaultGitHubWebURL {
		t.Errorf("link.github = %+v, want webURL %s", l.GitHub, DefaultGitHubWebURL)
	}
	if l.Store.File == nil || l.Store.File.Path != "/data/github-links.json" {
		t.Errorf("link.store = %+v", l.Store)
	}
	if got := cfg.Authentication.Google.DiscoveryURL; got != DefaultGoogleDiscoveryURL {
		t.Errorf("google discoveryURL = %q, want %q", got, DefaultGoogleDiscoveryURL)
	}

	ghes := withLink("clientSecret: {file: /secrets/github-client-secret}}", "clientSecret: {file: /secrets/github-client-secret}, webURL: https://github.example.com}")
	if cfg, err := Parse([]byte(ghes)); err != nil || cfg.Authorization.Repositories.GitHub.Identity.Link.GitHub.WebURL != "https://github.example.com" {
		t.Errorf("webURL: %v", err)
	}
}

func TestGitHubLinkGCSStore(t *testing.T) {
	t.Parallel()
	gcs := func(store string) string { return withLink("{file: {path: /data/github-links.json}}", store) }
	cfg, err := Parse([]byte(gcs("{gcs: {bucket: zoekt-mcp-links}}")))
	if err != nil {
		t.Fatal(err)
	}
	st := cfg.Authorization.Repositories.GitHub.Identity.Link.Store
	if st.File != nil || st.GCS == nil || *st.GCS != (LinkStoreGCS{Bucket: "zoekt-mcp-links", Object: "github-links.json", Endpoint: "https://storage.googleapis.com"}) {
		t.Errorf("link.store = %+v, want gcs with the default object and endpoint", st)
	}

	for _, ok := range []string{"abc", "zoekt-mcp-links", "zoekt_mcp_links", "links.example.com", "0links9", strings.Repeat("a", 63)} {
		if _, err := Parse([]byte(gcs("{gcs: {bucket: " + ok + "}}"))); err != nil {
			t.Errorf("bucket %s: %v", ok, err)
		}
	}
	for _, bad := range []string{"ab", "Zoekt-links", "-links", "links-", "links_", "goog-links", "my-google-links", "192.168.1.1", "a..b", "a b", strings.Repeat("a", 64), strings.Repeat("a", 64) + ".example.com"} {
		if _, err := Parse([]byte(gcs(fmt.Sprintf("{gcs: {bucket: %q}}", bad)))); err == nil || !strings.Contains(err.Error(), "store.gcs.bucket: must be a Cloud Storage bucket name") {
			t.Errorf("bucket %q: got %v, want a naming error", bad, err)
		}
	}
	for _, ok := range []string{"links/github-links.json", "a", "日本語.json", strings.Repeat("a", 1024)} {
		if _, err := Parse([]byte(gcs(fmt.Sprintf("{gcs: {bucket: zoekt-mcp-links, object: %q}}", ok)))); err != nil {
			t.Errorf("object %q: %v", ok, err)
		}
	}
	for _, bad := range []string{".", "..", "a\nb", "a\rb", "a\tb", ".well-known/acme-challenge/token", strings.Repeat("a", 1025)} {
		if _, err := Parse([]byte(gcs(fmt.Sprintf("{gcs: {bucket: zoekt-mcp-links, object: %q}}", bad)))); err == nil || !strings.Contains(err.Error(), "store.gcs.object: must be a Cloud Storage object name") {
			t.Errorf("object %q: got %v, want a naming error", bad, err)
		}
	}
	if cfg, err := Parse([]byte(gcs("{gcs: {bucket: zoekt-mcp-links, endpoint: http://127.0.0.1:4443}}"))); err != nil || cfg.Authorization.Repositories.GitHub.Identity.Link.Store.GCS.Endpoint != "http://127.0.0.1:4443" {
		t.Errorf("a loopback endpoint for a fake: %v", err)
	}
}

func TestRepositoriesDefaultOnlyWithoutAuthentication(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(stdio))
	if err != nil || cfg.Authorization.Repositories.None == nil {
		t.Errorf("authentication.none without authorization: got %+v, %v, want repositories none", cfg, err)
	}
	omitted := strings.Replace(google, "  repositories:\n    none: {}\n", "", 1)
	if _, err := Parse([]byte(omitted)); err == nil || !strings.Contains(err.Error(), "authorization.repositories: required with google or oidc authentication") {
		t.Errorf("google without authorization.repositories: got %v, want it required", err)
	}
}

func TestHTTPOnlyOnALoopbackListener(t *testing.T) {
	t.Parallel()
	local := strings.Replace(google, "    address: :8080", "    address: 127.0.0.1:8080", 1)
	local = strings.Replace(local, "https://zoekt-mcp.example.com", "http://127.0.0.1:8080", 1)
	local = strings.Replace(local, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    tokeninfoURL: http://127.0.0.1:9999/tokeninfo\n", 1)
	cfg, err := Parse([]byte(local))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Authentication.Google.TokeninfoURL; got != "http://127.0.0.1:9999/tokeninfo" {
		t.Errorf("tokeninfoURL = %q", got)
	}
}

func TestNoneOnlyOnStdioOrLoopback(t *testing.T) {
	t.Parallel()
	for addr, ok := range map[string]bool{
		"127.0.0.1:8080": true,
		"localhost:8080": true,
		"[::1]:8080":     true,
		":8080":          false,
		"0.0.0.0:8080":   false,
		"[::]:8080":      false,
		"10.0.0.7:8080":  false,
		"example.com:80": false,
	} {
		yaml := strings.Replace(stdio, "  stdio: {}", "  http:\n    address: \""+addr+"\"", 1)
		_, err := Parse([]byte(yaml))
		if ok && err != nil {
			t.Errorf("none on %s: %v", addr, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "authentication.none: allowed only with listen.stdio or a loopback")) {
			t.Errorf("none on %s: got %v, want the loopback rule", addr, err)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{name: "empty", yaml: "", want: "empty document"},
		{name: "two documents", yaml: stdio + "---\n" + stdio, want: "multiple YAML documents"},
		{name: "unsupported version", yaml: strings.Replace(stdio, "version: 1", "version: 2", 1), want: "version: unsupported configuration version 2"},
		{name: "unknown field", yaml: stdio + "limits: {files: 5}\n", want: "field limits not found"},
		{name: "unknown nested field", yaml: strings.Replace(stdio, "  none: {}", "  none: {trust: true}", 1), want: "field trust not found"},
		{name: "no zoekt address", yaml: strings.Replace(stdio, "  address: 127.0.0.1:6070", "  address: \"\"", 1), want: "zoekt.address: required"},
		{name: "zoekt address without port", yaml: strings.Replace(stdio, "127.0.0.1:6070", "127.0.0.1", 1), want: "zoekt.address: must be host:port"},
		{name: "no listener", yaml: strings.Replace(stdio, "  stdio: {}", "  stdio:", 1), want: "listen: one of stdio or http is required"},
		{name: "two listeners", yaml: strings.Replace(stdio, "  stdio: {}", "  stdio: {}\n  http: {address: \"127.0.0.1:8080\"}", 1), want: "listen: only one of stdio or http"},
		{name: "two authenticators", yaml: strings.Replace(google, "  google:", "  none: {}\n  google:", 1), want: "authentication: only one of none, google or oidc"},
		{name: "no authenticator", yaml: strings.Replace(stdio, "  none: {}", "  none:", 1), want: "authentication: one of none, google or oidc is required"},
		{name: "google on stdio", yaml: strings.Replace(stdio, "  none: {}", "  google: {clientID: x, allowedDomains: [example.com]}", 1), want: "authentication.google: requires listen.http"},
		{name: "google without public URL", yaml: strings.Replace(google, "    publicURL: https://zoekt-mcp.example.com\n", "", 1), want: "listen.http.publicURL: required"},
		{name: "public URL over http", yaml: strings.Replace(google, "https://zoekt-mcp.example.com", "http://zoekt-mcp.example.com", 1), want: "must use https"},
		{name: "public URL with path", yaml: strings.Replace(google, "https://zoekt-mcp.example.com", "https://zoekt-mcp.example.com/mcp", 1), want: "must be an origin"},
		{name: "google without client", yaml: strings.Replace(google, "    clientID: 1234567890-abc.apps.googleusercontent.com\n", "", 1), want: "authentication.google.clientID: required"},
		{name: "google without domains", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "", 1), want: "allowedDomains: at least one domain"},
		{name: "domain with @", yaml: strings.Replace(google, "    allowedDomains: [example.com]", "    allowedDomains: [\"@example.com\"]", 1), want: "allowedDomains[0]: must be a lowercase domain"},
		{name: "oidc over http issuer", yaml: strings.Replace(google, "  google:\n    clientID: 1234567890-abc.apps.googleusercontent.com\n    allowedDomains: [example.com]", "  oidc: {issuer: \"http://idp.example.com\", audience: a}", 1), want: "authentication.oidc.issuer: must use https, or http on a loopback host"},
		{name: "oidc without issuer", yaml: strings.Replace(google, "  google:\n    clientID: 1234567890-abc.apps.googleusercontent.com\n    allowedDomains: [example.com]", "  oidc: {audience: a}", 1), want: "authentication.oidc.issuer: must be an absolute https URL"},
		{name: "oidc without domains", yaml: strings.Replace(google, "  google:\n    clientID: 1234567890-abc.apps.googleusercontent.com\n    allowedDomains: [example.com]", "  oidc: {issuer: \"https://idp.example.com\", audience: a}", 1), want: "authentication.oidc.allowedDomains: at least one domain is required"},
		{name: "oidc jwks over http", yaml: strings.Replace(google, "  google:\n    clientID: 1234567890-abc.apps.googleusercontent.com\n    allowedDomains: [example.com]", "  oidc: {issuer: \"https://idp.example.com\", audience: a, jwksURL: \"http://idp.example.com/keys\"}", 1), want: "authentication.oidc.jwksURL: must use https, or http on a loopback host"},
		{name: "tokeninfo over http", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    tokeninfoURL: http://tokeninfo.example.com/tokeninfo\n", 1), want: "authentication.google.tokeninfoURL: only a test sets this, so it must be " + DefaultTokeninfoURL + " or a URL on a loopback host"},
		{name: "tokeninfo on another https host", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    tokeninfoURL: https://tokeninfo.example.com/tokeninfo\n", 1), want: "authentication.google.tokeninfoURL: only a test sets this"},
		{name: "public URL over http on a loopback host but every interface", yaml: strings.Replace(google, "https://zoekt-mcp.example.com", "http://127.0.0.1:8080", 1), want: "must use https unless listen.http.address is a loopback address"},
		{name: "unknown tool", yaml: strings.Replace(google, "    read_file:", "    read_files:", 1), want: "authorization.tools.read_files: unknown tool (known: keyword_search, read_file, list_files, list_repos, go_to_definition, find_references, list_refs, compare_revisions, commit_search)"},
		{name: "renamed tool", yaml: strings.Replace(google, "    read_file:", "    search_code:", 1), want: "authorization.tools.search_code: search_code is now keyword_search (known: keyword_search, read_file, list_files, list_repos, go_to_definition, find_references, list_refs, compare_revisions, commit_search)"},
		{name: "removed tool", yaml: strings.Replace(google, "    read_file:", "    find_symbol:", 1), want: "authorization.tools.find_symbol: find_symbol is now keyword_search with type:symbol (known: keyword_search, read_file, list_files, list_repos, go_to_definition, find_references, list_refs, compare_revisions, commit_search)"},
		{name: "empty tool rule", yaml: strings.Replace(google, "      allowedDomains: [example.com]\n      allowedEmails: [alice@partner.example]", "      allowedDomains: []", 1), want: "authorization.tools.read_file: list at least one"},
		{name: "uppercase email", yaml: strings.Replace(google, "alice@partner.example", "Alice@partner.example", 1), want: "allowedEmails[0]: must be a lowercase email address"},
		{name: "tool rule without email identities", yaml: stdio + "authorization:\n  tools:\n    read_file: {allowedDomains: [example.com]}\n", want: "authorization.tools: needs google or oidc authentication"},
		{name: "cache longer than revocation allows", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    cacheTTL: 1h\n", 1), want: "authentication.google.cacheTTL: must be a positive duration of at most 5m0s"},
		{name: "repositories none and github", yaml: withGitHub("    github:", "    none: {}\n    github:"), want: "authorization.repositories: only one of none or github may be set"},
		{name: "repositories empty", yaml: strings.Replace(google, "    none: {}", "    none:", 1), want: "authorization.repositories: required with google or oidc authentication"},
		{name: "github without email identities", yaml: stdio + githubRepositories, want: "authorization.repositories.github: needs google or oidc authentication"},
		{name: "github without orgs", yaml: withGitHub("      orgs: [example-org, example-private]\n", ""), want: "authorization.repositories.github.orgs: at least one organization is required"},
		{name: "github org with a slash", yaml: withGitHub("example-private", "example/private"), want: "authorization.repositories.github.orgs[1]: must be a lowercase GitHub organization name such as example-org"},
		{name: "github org uppercase", yaml: withGitHub("example-org,", "Example-Org,"), want: "orgs[0]: must be a lowercase GitHub organization name"},
		{name: "github org twice", yaml: withGitHub("example-private]", "example-org]"), want: "authorization.repositories.github.orgs[1]: example-org is listed twice"},
		{name: "github app and token", yaml: withGitHub("      identity:", "      token: {env: GITHUB_TOKEN}\n      identity:"), want: "authorization.repositories.github: only one of app or token may be set"},
		{name: "github neither app nor token", yaml: withGitHub("      app:\n        id: 12345\n        privateKey: {file: /secrets/github-app.pem}\n", ""), want: "authorization.repositories.github: one of app or token is required"},
		{name: "github app without id", yaml: withGitHub("        id: 12345\n", ""), want: "authorization.repositories.github.app.id: must be the GitHub App's numeric ID"},
		{name: "github app key in two places", yaml: withGitHub("{file: /secrets/github-app.pem}", "{file: /secrets/github-app.pem, env: KEY}"), want: "authorization.repositories.github.app.privateKey: only one of file or env may be set"},
		{name: "github app without a signing key", yaml: withGitHub("        privateKey: {file: /secrets/github-app.pem}\n", ""), want: "authorization.repositories.github.app: one of privateKey or googleKMSKeyVersion is required"},
		{name: "github app with two signing keys", yaml: withGitHub("        privateKey:", "        googleKMSKeyVersion: "+githubKMSKeyVersion+"\n        privateKey:"), want: "authorization.repositories.github.app: only one of privateKey or googleKMSKeyVersion may be set"},
		{name: "github app without a KMS key version number", yaml: withGitHub("privateKey: {file: /secrets/github-app.pem}", "googleKMSKeyVersion: "+strings.TrimSuffix(githubKMSKeyVersion, "/1")), want: "authorization.repositories.github.app.googleKMSKeyVersion: must be a Cloud KMS resource name"},
		{name: "github token without reference", yaml: withGitHub("      app:\n        id: 12345\n        privateKey: {file: /secrets/github-app.pem}\n", "      token: {}\n"), want: "authorization.repositories.github.token: one of file or env is required"},
		{name: "github api over http", yaml: withGitHub("      identity:", "      apiURL: http://github.example.com/api/v3\n      identity:"), want: "authorization.repositories.github.apiURL: must use https, or http on a loopback host"},
		{name: "github refresh too often", yaml: withGitHub("      identity:", "      refresh: 10s\n      identity:"), want: "authorization.repositories.github.refresh: must be between 1m0s and 6h0m0s"},
		{name: "github refresh too rare", yaml: withGitHub("      identity:", "      refresh: 7h\n      maxStale: 24h\n      identity:"), want: "authorization.repositories.github.refresh: must be between 1m0s and 6h0m0s"},
		{name: "github maxStale too long", yaml: withGitHub("      identity:", "      maxStale: 25h\n      identity:"), want: "authorization.repositories.github.maxStale: must be a positive duration of at most 24h0m0s"},
		{name: "github maxStale under two refreshes", yaml: withGitHub("      identity:", "      refresh: 40m\n      identity:"), want: "authorization.repositories.github.maxStale: must be at least twice refresh (40m0s)"},
		{name: "github identityTTL too long", yaml: withGitHub("      identity:", "      identityTTL: 2h\n      identity:"), want: "authorization.repositories.github.identityTTL: must be a positive duration of at most 1h0m0s"},
		{name: "github without identity", yaml: withGitHub("      identity:\n        file: {path: /etc/zoekt-mcp-server/github-users.yaml}\n", ""), want: "authorization.repositories.github.identity: one of file or link is required"},
		{name: "github identity file without path", yaml: withGitHub("{path: /etc/zoekt-mcp-server/github-users.yaml}", "{}"), want: "authorization.repositories.github.identity.file.path: required"},
		{name: "github identity file and link", yaml: withLink("        link:", "        file: {path: /etc/zoekt-mcp-server/github-users.yaml}\n        link:"), want: "authorization.repositories.github.identity: only one of file or link may be set"},
		{name: "link without oidc client", yaml: withLink("clientID: 1234567890-web.apps.googleusercontent.com, ", ""), want: "authorization.repositories.github.identity.link.oidc.clientID: required"},
		{name: "link without oidc secret", yaml: withLink(", clientSecret: {env: LINK_OIDC_SECRET}", ""), want: "authorization.repositories.github.identity.link.oidc.clientSecret: one of file or env is required"},
		{name: "link without github client", yaml: withLink("clientID: Iv1.abc, ", ""), want: "authorization.repositories.github.identity.link.github.clientID: required"},
		{name: "link github secret in two places", yaml: withLink("{file: /secrets/github-client-secret}", "{file: /secrets/github-client-secret, env: S}"), want: "authorization.repositories.github.identity.link.github.clientSecret: only one of file or env may be set"},
		{name: "link github web over http", yaml: withLink("{file: /secrets/github-client-secret}}", "{file: /secrets/github-client-secret}, webURL: http://github.example.com}"), want: "authorization.repositories.github.identity.link.github.webURL: must use https, or http on a loopback host"},
		{name: "link without store", yaml: withLink("          store: {file: {path: /data/github-links.json}}", ""), want: "authorization.repositories.github.identity.link.store: one of file or gcs is required, as in gcs: {bucket: zoekt-mcp-links}"},
		{name: "link store file and gcs", yaml: withLink("{file: {path: /data/github-links.json}}", "{file: {path: /data/github-links.json}, gcs: {bucket: zoekt-mcp-links}}"), want: "authorization.repositories.github.identity.link.store: only one of file or gcs may be set"},
		{name: "link store gcs without bucket", yaml: withLink("{file: {path: /data/github-links.json}}", "{gcs: {}}"), want: "authorization.repositories.github.identity.link.store.gcs.bucket: must be a Cloud Storage bucket name"},
		{name: "link store gcs object under acme", yaml: withLink("{file: {path: /data/github-links.json}}", "{gcs: {bucket: zoekt-mcp-links, object: .well-known/acme-challenge/x}}"), want: "authorization.repositories.github.identity.link.store.gcs.object: must be a Cloud Storage object name"},
		{name: "link store gcs endpoint over http", yaml: withLink("{file: {path: /data/github-links.json}}", "{gcs: {bucket: zoekt-mcp-links, endpoint: http://storage.example.com}}"), want: "authorization.repositories.github.identity.link.store.gcs.endpoint: only a test sets this"},
		{name: "link store gcs endpoint on another https host", yaml: withLink("{file: {path: /data/github-links.json}}", "{gcs: {bucket: zoekt-mcp-links, endpoint: https://storage.example.com}}"), want: "authorization.repositories.github.identity.link.store.gcs.endpoint: only a test sets this"},
		{name: "link store file without path", yaml: withLink("{file: {path: /data/github-links.json}}", "{file: {}}"), want: "authorization.repositories.github.identity.link.store.file.path: required"},
		{name: "link unknown field", yaml: withLink("          store:", "          redirectURL: https://example.com\n          store:"), want: "field redirectURL not found"},
		{name: "google discovery over http", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    discoveryURL: http://accounts.example.com/.well-known/openid-configuration\n", 1), want: "authentication.google.discoveryURL: only a test sets this"},
		{name: "google discovery on another https host", yaml: strings.Replace(google, "    allowedDomains: [example.com]\n", "    allowedDomains: [example.com]\n    discoveryURL: https://accounts.example.com/.well-known/openid-configuration\n", 1), want: "authentication.google.discoveryURL: only a test sets this"},
		{name: "negative shutdown", yaml: strings.Replace(google, "    address: :8080", "    address: :8080\n    shutdownTimeout: -1s", 1), want: "listen.http.shutdownTimeout: must be a positive duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestEveryProblemIsReported(t *testing.T) {
	t.Parallel()
	_, err := Parse([]byte("version: 2\nzoekt: {address: x}\nlisten: {}\nauthentication: {}\n"))
	for _, want := range []string{"version:", "zoekt.address:", "listen:", "authentication:"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want it to name %s", err, want)
		}
	}
}

func TestSecretRef(t *testing.T) {
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOEKT_MCP_TEST_SECRET", "from-env")
	for _, tt := range []struct {
		ref     SecretRef
		want    string
		wantErr string
	}{
		{ref: SecretRef{File: file}, want: "s3cret"},
		{ref: SecretRef{Env: "ZOEKT_MCP_TEST_SECRET"}, want: "from-env"},
		{ref: SecretRef{}, wantErr: "one of file or env is required"},
		{ref: SecretRef{File: file, Env: "ZOEKT_MCP_TEST_SECRET"}, wantErr: "only one of file or env"},
		{ref: SecretRef{Env: "ZOEKT_MCP_TEST_UNSET"}, wantErr: "variable is not set"},
	} {
		got, err := tt.ref.Load()
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%s: got %v, want %q", tt.ref, err, tt.wantErr)
			}
			continue
		}
		if err != nil || string(got) != tt.want {
			t.Errorf("%s: got %q, %v, want %q", tt.ref, got, err, tt.want)
		}
		if strings.Contains(tt.ref.String(), tt.want) {
			t.Errorf("String() %q reveals the value", tt.ref.String())
		}
	}
}

func TestPluginsValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid plugins and authorization.tools rule", func(t *testing.T) {
		t.Parallel()
		y := google + `    semantic_search:
      allowedDomains: [example.com]
plugins:
  - name: semantic-1
    endpoint: https://plugins.example.com/semantic/
    tools: [semantic_search]
  - name: local_helper
    endpoint: http://127.0.0.1:9090
    tools: [code_owners]
`
		cfg, err := Parse([]byte(y))
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Plugins) != 2 || cfg.Plugins[0].Name != "semantic-1" || cfg.Plugins[1].Tools[0] != "code_owners" {
			t.Fatalf("plugins = %+v", cfg.Plugins)
		}
		if _, ok := cfg.Authorization.Tools["semantic_search"]; !ok {
			t.Error("authorization.tools missing semantic_search rule")
		}
	})

	invalid := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing name",
			yaml: stdio + "plugins:\n  - endpoint: http://127.0.0.1:9090\n    tools: [semantic_search]\n",
			want: "plugins[0].name: required",
		},
		{
			name: "bad name",
			yaml: stdio + "plugins:\n  - name: BadName\n    endpoint: http://127.0.0.1:9090\n    tools: [semantic_search]\n",
			want: "plugins[0].name: must match",
		},
		{
			name: "duplicate plugin name",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [tool_a]\n  - name: sem\n    endpoint: http://127.0.0.1:9091\n    tools: [tool_b]\n",
			want: "plugins[1].name: sem is listed twice",
		},
		{
			name: "non-loopback http endpoint",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://plugins.example.com\n    tools: [semantic_search]\n",
			want: "plugins[0].endpoint: must use https, or http on a loopback host",
		},
		{
			name: "endpoint with query",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: https://plugins.example.com?x=1\n    tools: [semantic_search]\n",
			want: "plugins[0].endpoint: must not include a query or fragment",
		},
		{
			name: "endpoint with fragment",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: https://plugins.example.com#frag\n    tools: [semantic_search]\n",
			want: "plugins[0].endpoint: must not include a query or fragment",
		},
		{
			name: "empty tools",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: []\n",
			want: "plugins[0].tools: at least one tool is required",
		},
		{
			name: "bad tool name",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [bad-tool]\n",
			want: "plugins[0].tools[0]: must match",
		},
		{
			name: "reserved core tool",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [keyword_search]\n",
			want: "plugins[0].tools[0]: keyword_search is a reserved tool name",
		},
		{
			name: "reserved planned scip tool",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [go_to_definition]\n",
			want: "plugins[0].tools[0]: go_to_definition is a reserved tool name",
		},
		{
			name: "reserved find_references",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [find_references]\n",
			want: "plugins[0].tools[0]: find_references is a reserved tool name",
		},
		{
			name: "reserved deprecated tool",
			yaml: stdio + "plugins:\n  - name: sem\n    endpoint: http://127.0.0.1:9090\n    tools: [search_code]\n",
			want: "plugins[0].tools[0]: search_code is a reserved tool name",
		},
		{
			name: "duplicate tool across plugins",
			yaml: stdio + "plugins:\n  - name: a\n    endpoint: http://127.0.0.1:9090\n    tools: [semantic_search]\n  - name: b\n    endpoint: http://127.0.0.1:9091\n    tools: [semantic_search]\n",
			want: "plugins[1].tools[0]: semantic_search is listed twice",
		},
		{
			name: "authorization.tools undeclared plugin tool",
			yaml: google + "    undeclared_tool:\n      allowedDomains: [example.com]\n",
			want: "authorization.tools.undeclared_tool: unknown tool",
		},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestSCIPConfig(t *testing.T) {
	t.Parallel()

	t.Run("dir with defaults", func(t *testing.T) {
		t.Parallel()
		y := stdio + `scip:
  source:
    dir:
      path: /mnt/index/scip
`
		cfg, err := Parse([]byte(y))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SCIP == nil || cfg.SCIP.Source.Dir == nil || cfg.SCIP.Source.File != nil {
			t.Fatalf("scip = %+v, want dir source only", cfg.SCIP)
		}
		if cfg.SCIP.Source.Dir.Path != "/mnt/index/scip" || cfg.SCIP.Source.Dir.PollInterval != DefaultSCIPPollInterval || cfg.SCIP.CacheBytes != DefaultSCIPCacheBytes {
			t.Errorf("defaults not applied: %+v", cfg.SCIP)
		}
	})

	t.Run("file with custom cacheBytes and tool auth rules", func(t *testing.T) {
		t.Parallel()
		y := google + `    go_to_definition:
      allowedDomains: [example.com]
    find_references:
      allowedDomains: [example.com]
scip:
  source:
    file:
      path: /tmp/scip.sqlite
  cacheBytes: 16777216
`
		cfg, err := Parse([]byte(y))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SCIP == nil || cfg.SCIP.Source.File == nil || cfg.SCIP.Source.File.Path != "/tmp/scip.sqlite" || cfg.SCIP.CacheBytes != 16<<20 {
			t.Errorf("scip = %+v", cfg.SCIP)
		}
	})

	invalid := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing source",
			yaml: stdio + "scip: {}\n",
			want: "scip.source: one of dir or file is required",
		},
		{
			name: "both dir and file",
			yaml: stdio + "scip:\n  source:\n    dir: {path: /a}\n    file: {path: /b}\n",
			want: "scip.source: only one of dir or file may be set",
		},
		{
			name: "empty dir path",
			yaml: stdio + "scip:\n  source:\n    dir: {}\n",
			want: "scip.source.dir.path: required",
		},
		{
			name: "negative pollInterval",
			yaml: stdio + "scip:\n  source:\n    dir: {path: /a, pollInterval: -1s}\n",
			want: "scip.source.dir.pollInterval: must be a positive duration",
		},
		{
			name: "empty file path",
			yaml: stdio + "scip:\n  source:\n    file: {}\n",
			want: "scip.source.file.path: required",
		},
		{
			name: "negative cacheBytes",
			yaml: stdio + "scip:\n  source:\n    file: {path: /a}\n  cacheBytes: -1\n",
			want: "scip.cacheBytes: must not be negative",
		},
		{
			name: "unknown scip field",
			yaml: stdio + "scip:\n  source:\n    file: {path: /a}\n  extra: true\n",
			want: "field extra not found",
		},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want error containing %q", err, tt.want)
			}
		})
	}
}
