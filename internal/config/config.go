// Package config loads and validates the zoekt-mcp-server configuration.
//
// A choice between variants is a set of keys of which exactly one is
// present, such as listen.stdio or listen.http, never a mode string beside
// blocks that may disagree with it. After Parse returns, exactly one pointer
// of each such set is non-nil.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// SupportedVersion is the configuration schema version accepted by the server.
const SupportedVersion = 1

// Config holds the validated server configuration.
type Config struct {
	Version        int            `yaml:"version"`
	Zoekt          Zoekt          `yaml:"zoekt"`
	SCIP           *SCIP          `yaml:"scip"`
	GitHistory     *GitHistory    `yaml:"gitHistory"`
	Listen         Listen         `yaml:"listen"`
	Authentication Authentication `yaml:"authentication"`
	Authorization  Authorization  `yaml:"authorization"`
	Plugins        []Plugin       `yaml:"plugins"`
}

// GitHistory configures the optional read-only bare Git snapshot store.
type GitHistory struct {
	Path         string        `yaml:"path"`
	PollInterval time.Duration `yaml:"pollInterval"`
}

// SCIP configures the optional pre-compiled SCIP SQLite query store.
type SCIP struct {
	Source     SCIPSource `yaml:"source"`
	CacheBytes int        `yaml:"cacheBytes"`
}

// SCIPSource selects either a CURRENT.json snapshot directory or a single SQLite file.
type SCIPSource struct {
	Dir  *SCIPDir  `yaml:"dir"`
	File *SCIPFile `yaml:"file"`
}

// SCIPDir loads snapshots published via CURRENT.json in Path.
type SCIPDir struct {
	Path         string        `yaml:"path"`
	PollInterval time.Duration `yaml:"pollInterval"`
}

// SCIPFile loads a single immutable SCIP SQLite file.
type SCIPFile struct {
	Path string `yaml:"path"`
}

// Plugin configures an external HTTP+JSON tool sidecar.
type Plugin struct {
	Name     string   `yaml:"name"`
	Endpoint string   `yaml:"endpoint"`
	Tools    []string `yaml:"tools"`
}

// Zoekt identifies the upstream search server.
type Zoekt struct {
	// zoekt-webserver serves gRPC on its HTTP port.
	Address string `yaml:"address"`
}

// Listen selects either stdio or HTTP transport.
type Listen struct {
	Stdio *Stdio `yaml:"stdio"`
	HTTP  *HTTP  `yaml:"http"`
}

// Stdio selects transport over standard input and standard output.
type Stdio struct{}

// HTTP configures the listener, public URL, and graceful shutdown timeout.
type HTTP struct {
	Address         string        `yaml:"address"`
	PublicURL       string        `yaml:"publicURL"`
	ShutdownTimeout time.Duration `yaml:"shutdownTimeout"`
}

// Authentication selects local access, Google access tokens, or OpenID Connect tokens.
type Authentication struct {
	None   *None   `yaml:"none"`
	Google *Google `yaml:"google"`
	OIDC   *OIDC   `yaml:"oidc"`
}

// None explicitly selects a configuration variant without authentication or repository restrictions.
type None struct{}

// Google configures access-token verification and allowed email domains.
type Google struct {
	ClientID       string        `yaml:"clientID"`
	AllowedDomains []string      `yaml:"allowedDomains"`
	CacheTTL       time.Duration `yaml:"cacheTTL"`
	// Only a test that fakes Google changes TokeninfoURL and DiscoveryURL.
	TokeninfoURL string `yaml:"tokeninfoURL"`
	DiscoveryURL string `yaml:"discoveryURL"`
}

// OIDC configures JWT verification for an OpenID Connect issuer.
type OIDC struct {
	Issuer         string   `yaml:"issuer"`
	Audience       string   `yaml:"audience"`
	AllowedDomains []string `yaml:"allowedDomains"`
	JWKSURL        string   `yaml:"jwksURL"`
}

// Authorization configures repository access and per-tool caller restrictions.
type Authorization struct {
	Repositories Repositories        `yaml:"repositories"`
	Tools        map[string]ToolRule `yaml:"tools"`
}

// Repositories selects unrestricted access or GitHub repository permissions.
type Repositories struct {
	None   *None   `yaml:"none"`
	GitHub *GitHub `yaml:"github"`
}

// GitHub shows each caller the indexed repositories of Orgs that their
// GitHub account can read.
type GitHub struct {
	Orgs []string `yaml:"orgs"`
	// App and Token are the credentials that read the orgs. Exactly one is
	// set.
	App         *GitHubApp     `yaml:"app"`
	Token       *SecretRef     `yaml:"token"`
	APIURL      string         `yaml:"apiURL"`
	Refresh     time.Duration  `yaml:"refresh"`
	MaxStale    time.Duration  `yaml:"maxStale"`
	IdentityTTL time.Duration  `yaml:"identityTTL"`
	Identity    GitHubIdentity `yaml:"identity"`
}

// GitHubApp supplies the App ID and one signing key for installation tokens.
type GitHubApp struct {
	ID                  int64      `yaml:"id"`
	PrivateKey          *SecretRef `yaml:"privateKey"`
	GoogleKMSKeyVersion string     `yaml:"googleKMSKeyVersion"`
}

// GitHubIdentity is where the GitHub account of a caller comes from.
type GitHubIdentity struct {
	File *IdentityFile `yaml:"file"`
	Link *IdentityLink `yaml:"link"`
}

// IdentityFile is a YAML mapping of lowercase email to numeric GitHub user
// ID that an operator writes.
type IdentityFile struct {
	Path string `yaml:"path"`
}

// IdentityLink configures browser sign-in and storage for GitHub account bindings.
type IdentityLink struct {
	OIDC   LinkClient `yaml:"oidc"`
	GitHub LinkGitHub `yaml:"github"`
	Store  LinkStore  `yaml:"store"`
}

// LinkClient supplies OAuth credentials for the identity provider web client.
type LinkClient struct {
	ClientID     string    `yaml:"clientID"`
	ClientSecret SecretRef `yaml:"clientSecret"`
}

// LinkGitHub supplies the GitHub App user-authorization credentials and web URL.
type LinkGitHub struct {
	ClientID     string    `yaml:"clientID"`
	ClientSecret SecretRef `yaml:"clientSecret"`
	WebURL       string    `yaml:"webURL"`
}

// LinkStore selects a local file or a Cloud Storage object for account bindings.
type LinkStore struct {
	File *LinkStoreFile `yaml:"file"`
	GCS  *LinkStoreGCS  `yaml:"gcs"`
}

// LinkStoreFile identifies the local account-binding file.
type LinkStoreFile struct {
	Path string `yaml:"path"`
}

// LinkStoreGCS is one Cloud Storage object that every instance reads and
// writes with Application Default Credentials.
type LinkStoreGCS struct {
	Bucket string `yaml:"bucket"`
	Object string `yaml:"object"`
	// Only a test that fakes Cloud Storage changes Endpoint.
	Endpoint string `yaml:"endpoint"`
}

// ToolRule lists email addresses and domains allowed to call a tool.
type ToolRule struct {
	AllowedEmails  []string `yaml:"allowedEmails"`
	AllowedDomains []string `yaml:"allowedDomains"`
}

// Default settings and upper bounds apply when the configuration omits optional values.
const (
	DefaultHTTPAddress     = ":8080"
	DefaultShutdownTimeout = 15 * time.Second
	DefaultCacheTTL        = 5 * time.Minute
	// MaxCacheTTL bounds how long a revoked Google token stays accepted.
	MaxCacheTTL               = 5 * time.Minute
	DefaultTokeninfoURL       = "https://oauth2.googleapis.com/tokeninfo" //nolint:gosec // A public endpoint, not a credential.
	DefaultGoogleDiscoveryURL = "https://accounts.google.com/.well-known/openid-configuration"

	DefaultGitHubAPIURL = "https://api.github.com"
	DefaultGitHubWebURL = "https://github.com"
	DefaultGCSEndpoint  = "https://storage.googleapis.com"
	DefaultLinkObject   = "github-links.json"
	DefaultRefresh      = 15 * time.Minute
	// MinRefresh keeps a restricted org, which costs a call per repository,
	// inside GitHub's rate limit. MaxRefresh bounds how long a removal on
	// GitHub keeps working while refreshes succeed.
	MinRefresh      = time.Minute
	MaxRefresh      = 6 * time.Hour
	DefaultMaxStale = time.Hour
	// MaxMaxStale bounds how long a removal on GitHub keeps working while
	// refreshes fail.
	MaxMaxStale        = 24 * time.Hour
	DefaultIdentityTTL = 10 * time.Minute
	// MaxIdentityTTL bounds how long a removed or changed mapping keeps
	// working.
	MaxIdentityTTL = time.Hour

	DefaultSCIPPollInterval = time.Minute
	DefaultSCIPCacheBytes   = 32 << 20
)

// Load reads and validates a configuration file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // The operator chooses the config path.
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(b)
}

// Parse decodes one YAML document, applies defaults, and validates all configuration fields.
func Parse(b []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("parse config: empty document")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse config: multiple YAML documents are not supported")
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	// Only after validate, which must tell an omitted block from none: {}.
	if cfg.Authentication.None != nil && cfg.Authorization.Repositories == (Repositories{}) {
		cfg.Authorization.Repositories.None = &None{}
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if history := c.GitHistory; history != nil {
		setDefault(&history.PollInterval, time.Minute)
	}
	if sc := c.SCIP; sc != nil {
		setDefault(&sc.CacheBytes, DefaultSCIPCacheBytes)
		if sc.Source.Dir != nil {
			setDefault(&sc.Source.Dir.PollInterval, DefaultSCIPPollInterval)
		}
	}
	if h := c.Listen.HTTP; h != nil {
		setDefault(&h.Address, DefaultHTTPAddress)
		setDefault(&h.ShutdownTimeout, DefaultShutdownTimeout)
	}
	if g := c.Authentication.Google; g != nil {
		setDefault(&g.CacheTTL, DefaultCacheTTL)
		setDefault(&g.TokeninfoURL, DefaultTokeninfoURL)
		setDefault(&g.DiscoveryURL, DefaultGoogleDiscoveryURL)
	}
	if g := c.Authorization.Repositories.GitHub; g != nil {
		setDefault(&g.APIURL, DefaultGitHubAPIURL)
		setDefault(&g.Refresh, DefaultRefresh)
		setDefault(&g.MaxStale, DefaultMaxStale)
		setDefault(&g.IdentityTTL, DefaultIdentityTTL)
		if l := g.Identity.Link; l != nil {
			setDefault(&l.GitHub.WebURL, DefaultGitHubWebURL)
			if gcs := l.Store.GCS; gcs != nil {
				setDefault(&gcs.Object, DefaultLinkObject)
				setDefault(&gcs.Endpoint, DefaultGCSEndpoint)
			}
		}
	}
}

func setDefault[T comparable](p *T, v T) {
	var zero T
	if *p == zero {
		*p = v
	}
}

// SecretRef points at a secret in a file or an environment variable and
// never holds its value.
type SecretRef struct {
	File string `yaml:"file"`
	Env  string `yaml:"env"`
}

func (r SecretRef) String() string {
	switch {
	case r.File != "":
		return "file " + r.File
	case r.Env != "":
		return "env " + r.Env
	default:
		return "<unset>"
	}
}

// Load reads a secret from its configured file or environment variable.
func (r SecretRef) Load() ([]byte, error) {
	var v []byte
	switch {
	case r.File != "" && r.Env != "":
		return nil, errors.New("secret reference: only one of file or env may be set")
	case r.File != "":
		b, err := os.ReadFile(r.File)
		if err != nil {
			return nil, fmt.Errorf("read secret %s: %w", r, err)
		}
		v = b
	case r.Env != "":
		s, ok := os.LookupEnv(r.Env)
		if !ok {
			return nil, fmt.Errorf("read secret %s: variable is not set", r)
		}
		v = []byte(s)
	default:
		return nil, errors.New("secret reference: one of file or env is required")
	}
	v = bytes.TrimRight(v, "\r\n")
	if len(bytes.TrimSpace(v)) == 0 {
		return nil, fmt.Errorf("read secret %s: value is empty", r)
	}
	return v, nil
}
