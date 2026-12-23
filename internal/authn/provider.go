package authn

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// googleAlias is the other name Google's ID tokens carry for googleIssuer.
const googleAlias = "accounts.google.com"

// Provider handles OpenID Connect sign-in for GitHub account linking.
type Provider struct {
	clientID  string
	secret    string
	discovery string
	domains   map[string]bool
	hc        *http.Client
	// post sends the code and follows no redirect, which would resend it
	// with the verifier to wherever the redirect points.
	post   *http.Client
	tokens *oidc

	mu      sync.Mutex
	doc     discovery
	fetched time.Time
}

var (
	errMisconfigured = errors.New("identity.link is misconfigured")
	errCodeRefused   = errors.New("token endpoint refused the code")
)

// NewProvider configures a web client for the selected identity provider.
func NewProvider(
	cfg config.Authentication,
	clientID string,
	secret []byte,
	hc *http.Client,
	logger *slog.Logger,
) (*Provider, error) {
	var (
		aliases, domains           []string
		issuer, discovery, jwksURL string
	)

	switch {
	case cfg.Google != nil:
		issuer, aliases, discovery, domains = googleIssuer, []string{
			googleAlias,
		}, cfg.Google.DiscoveryURL, cfg.Google.AllowedDomains
	case cfg.OIDC != nil:
		issuer, discovery, domains = cfg.OIDC.Issuer, discoveryURL(cfg.OIDC.Issuer), cfg.OIDC.AllowedDomains
		jwksURL = cfg.OIDC.JWKSURL
	default:
		return nil, fmt.Errorf("%w: needs google or oidc authentication", errMisconfigured)
	}

	if len(domains) == 0 {
		return nil, fmt.Errorf("%w: needs allowedDomains", errMisconfigured)
	}

	p := &Provider{
		clientID:  clientID,
		secret:    string(secret),
		discovery: discovery,
		domains:   make(map[string]bool, len(domains)),
		hc:        hc,
		post: &http.Client{
			Transport:     hc.Transport,
			Timeout:       hc.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		tokens: newVerifier(issuer, aliases, discovery, jwksURL, clientID, hc, logger),
	}
	for _, d := range domains {
		p.domains[d] = true
	}

	return p, nil
}

// Issuer is the canonical name of the identity provider, under which a
// caller's subject is unique.
func (p *Provider) Issuer() string { return p.tokens.issuer }

// AuthCodeURL builds a sign-in URL with state, nonce, and an S256 PKCE challenge.
func (p *Provider) AuthCodeURL(ctx context.Context, redirectURI, state, nonce, challenge string) (string, error) {
	doc, err := p.endpoints(ctx)
	if err != nil {
		return "", err
	}

	u, err := url.Parse(doc.Authorization)
	if err != nil {
		return "", fmt.Errorf("the discovery document's authorization_endpoint: %w", err)
	}

	q := u.Query()
	for k, v := range map[string]string{
		"response_type": "code", "client_id": p.clientID, "redirect_uri": redirectURI, "scope": "openid email",
		"state": state, "nonce": nonce, "code_challenge": challenge, "code_challenge_method": "S256",
	} {
		q.Set(k, v)
	}

	u.RawQuery = q.Encode()

	return u.String(), nil
}

// Exchange verifies a sign-in code and returns the caller. Errors omit codes and tokens.
func (p *Provider) Exchange(ctx context.Context, code, verifier, redirectURI, nonce string) (tools.Caller, error) {
	doc, err := p.endpoints(ctx)
	if err != nil {
		return tools.Caller{}, err
	}

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}, "code_verifier": {verifier},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return tools.Caller{}, fmt.Errorf("token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// RFC 6749 section 2.3.1 form-encodes the client ID and secret before
	// basic authentication.
	req.SetBasicAuth(url.QueryEscape(p.clientID), url.QueryEscape(p.secret))

	resp, err := p.post.Do(req)
	if err != nil {
		return tools.Caller{}, fmt.Errorf("token request: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	var answer struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, maxDocumentBytes)).Decode(&answer)
	if err != nil && resp.StatusCode == http.StatusOK {
		return tools.Caller{}, fmt.Errorf("token endpoint answer: %w", err)
	}

	if resp.StatusCode != http.StatusOK || answer.IDToken == "" {
		return tools.Caller{}, fmt.Errorf("%w: %d %s", errCodeRefused, resp.StatusCode, errorCode(answer.Error))
	}

	c, err := p.tokens.claims(ctx, answer.IDToken)
	switch {
	case err != nil:
		return tools.Caller{}, err
	case c.Nonce == "" || subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(nonce)) != 1:
		return tools.Caller{}, invalid("nonce of another sign-in")
	case c.Party != "" && c.Party != p.clientID:
		return tools.Caller{}, invalid("issued to another OAuth client")
	}

	caller := tools.Caller{Subject: c.Subject, Email: strings.ToLower(c.Email)}
	if !p.domains[caller.Domain()] {
		return tools.Caller{}, invalid("domain not allowed")
	}

	return caller, nil
}

func (p *Provider) endpoints(ctx context.Context) (discovery, error) {
	p.mu.Lock()
	doc, fresh := p.doc, time.Since(p.fetched) < keysMaxAge
	p.mu.Unlock()

	if fresh {
		return doc, nil
	}

	doc, err := discover(ctx, p.hc, p.discovery, p.Issuer())
	if err == nil {
		err = errors.Join(doc.check("authorization_endpoint", doc.Authorization), doc.check("token_endpoint", doc.Token))
	}

	if err != nil {
		return discovery{}, fmt.Errorf("OIDC discovery: %w", err)
	}

	p.mu.Lock()
	p.doc, p.fetched = doc, time.Now()
	p.mu.Unlock()

	return doc, nil
}

// errorCode keeps an OAuth error code, which RFC 6749 limits to printable
// ASCII, and drops anything else the provider sent.
func errorCode(s string) string {
	if len(s) > 64 || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r > 0x7e || r == '"' || r == '\\' }) {
		return "(unreadable error)"
	}

	return s
}
