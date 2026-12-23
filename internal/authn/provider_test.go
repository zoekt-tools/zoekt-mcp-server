package authn_test

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authn"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	webClient = "zoekt-mcp-link"
	webSecret = "web-client-secret" //nolint:gosec // A test value, not a credential.
	redirect  = "https://zoekt-mcp.example.com/link/callback/oidc"
	verifier  = "verifier-0123456789-0123456789-0123456789-0123456789"
	nonce     = "nonce-0123456789"
	state     = "state-0123456789"
)

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newProvider(t *testing.T, cfg config.Authentication) *authn.Provider {
	t.Helper()

	return newProviderWithSecret(t, cfg, webSecret)
}

func newProviderWithSecret(t *testing.T, cfg config.Authentication, secret string) *authn.Provider {
	t.Helper()

	p, err := authn.NewProvider(
		cfg,
		webClient,
		[]byte(secret),
		&http.Client{Timeout: 5 * time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func oidcConfig(iss *authtest.Issuer) config.Authentication {
	return config.Authentication{
		OIDC: &config.OIDC{Issuer: iss.URL, Audience: "zoekt-mcp", AllowedDomains: []string{authtest.AllowedDomain}},
	}
}

func signIn(t *testing.T, p *authn.Provider, tamper func(url.Values)) string {
	t.Helper()

	raw, err := p.AuthCodeURL(t.Context(), redirect, state, nonce, challenge(verifier))
	if err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	if tamper != nil {
		q := u.Query()
		tamper(q)
		u.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	back, err := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || err != nil || back.Query().Get("state") != state {
		t.Fatalf("authorize: %d to %q, want a redirect with the state", resp.StatusCode, resp.Header.Get("Location"))
	}

	return back.Query().Get("code")
}

func TestProviderAuthorizationRequest(t *testing.T) {
	t.Parallel()
	iss := authtest.ServeIssuer(t)

	raw, err := newProvider(t, oidcConfig(iss)).AuthCodeURL(t.Context(), redirect, state, nonce, challenge(verifier))
	if err != nil {
		t.Fatal(err)
	}

	u, _ := url.Parse(raw)

	want := url.Values{
		"response_type": {"code"}, "client_id": {webClient}, "redirect_uri": {redirect}, "scope": {"openid email"},
		"state": {state}, "nonce": {nonce}, "code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
	}
	if u.Scheme+"://"+u.Host+u.Path != iss.URL+"/authorize" || u.Query().Encode() != want.Encode() {
		t.Errorf("AuthCodeURL = %s, want %s/authorize?%s", raw, iss.URL, want.Encode())
	}
}

func TestProviderExchange(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		signIn   *authtest.SignedIn
		claims   func(jwt.MapClaims)
		request  func(url.Values)
		verifier string
		nonce    string
		secret   string
		replay   bool
	}{
		{name: "happy path"},
		{name: "wrong nonce", claims: func(c jwt.MapClaims) { c["nonce"] = "another-nonce" }},
		{name: "no nonce", claims: func(c jwt.MapClaims) { delete(c, "nonce") }},
		{name: "nonce of another session", nonce: "nonce-of-another-session"},
		{name: "wrong audience", claims: func(c jwt.MapClaims) { c["aud"] = "zoekt-mcp" }},
		{name: "another authorized party", claims: func(c jwt.MapClaims) { c["aud"], c["azp"] = []string{webClient, "other"}, "other" }},
		{name: "wrong issuer", claims: func(c jwt.MapClaims) { c["iss"] = "https://evil.example.com" }},
		{name: "expired", claims: func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }},
		{name: "unverified email", claims: func(c jwt.MapClaims) { c["email_verified"] = false }},
		{name: "disallowed domain", signIn: &authtest.SignedIn{Subject: "104729384756102938475", Email: "mallory@other.example"}},
		{name: "PKCE verifier mismatch", verifier: "another-verifier-0123456789-0123456789-0123456789"},
		{name: "challenge swapped in the browser", request: func(q url.Values) { q.Set("code_challenge", challenge("attacker-verifier")) }},
		{name: "wrong client secret", secret: "guessed"},
		{name: "replayed code", replay: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := authtest.ServeIssuer(t)
			iss.RegisterClient(webClient, webSecret)

			if tt.signIn != nil {
				iss.SignIn(*tt.signIn)
			}

			iss.TamperIDToken(tt.claims)
			p := newProviderWithSecret(t, oidcConfig(iss), cmp.Or(tt.secret, webSecret))
			code := signIn(t, p, tt.request)
			v, n := cmp.Or(tt.verifier, verifier), cmp.Or(tt.nonce, nonce)

			caller, err := p.Exchange(t.Context(), code, v, redirect, n)
			if tt.replay {
				if err != nil {
					t.Fatalf("first exchange: %v", err)
				}

				caller, err = p.Exchange(t.Context(), code, v, redirect, n)
			}

			if tt.name == "happy path" {
				if want := (tools.Caller{Subject: authtest.ValidSubject, Email: authtest.ValidEmail}); err != nil ||
					caller != want {
					t.Errorf("got %+v, %v, want %+v", caller, err, want)
				}

				if p.Issuer() != iss.URL {
					t.Errorf("Issuer() = %q, want %q", p.Issuer(), iss.URL)
				}

				return
			}

			if err == nil {
				t.Errorf("got %+v, want an error", caller)
			}
		})
	}
}

// Google's ID tokens name their issuer with or without the scheme. Both
// are Google, and a binding records the one configured form.
func TestProviderGoogle(t *testing.T) {
	t.Parallel()

	for _, iss := range []string{"https://accounts.google.com", "accounts.google.com"} {
		fake := authtest.ServeIssuer(t)
		fake.Name = "https://accounts.google.com"
		fake.RegisterClient(webClient, webSecret)
		fake.TamperIDToken(func(c jwt.MapClaims) { c["iss"] = iss })
		p := newProvider(t, config.Authentication{Google: &config.Google{
			ClientID: "mcp-client", AllowedDomains: []string{authtest.AllowedDomain},
			DiscoveryURL: fake.URL + "/.well-known/openid-configuration",
		}})

		caller, err := p.Exchange(t.Context(), signIn(t, p, nil), verifier, redirect, nonce)
		if err != nil || caller.Subject != authtest.ValidSubject || p.Issuer() != "https://accounts.google.com" {
			t.Errorf("iss %q: got %+v, %v, issuer %q", iss, caller, err, p.Issuer())
		}
	}
}

func TestProviderUnreachable(t *testing.T) {
	t.Parallel()
	iss := authtest.ServeIssuer(t)
	p := newProvider(
		t,
		config.Authentication{
			OIDC: &config.OIDC{Issuer: iss.URL + "/missing", Audience: "a", AllowedDomains: []string{"example.com"}},
		},
	)

	_, err := p.AuthCodeURL(t.Context(), redirect, state, nonce, challenge(verifier))
	if err == nil {
		t.Error("an issuer without discovery: got an authorization URL")
	}

	_, err = p.Exchange(t.Context(), "code", verifier, redirect, nonce)
	if err == nil {
		t.Error("an issuer without discovery: Exchange succeeded")
	}
}

func TestProviderFollowsNoRedirectFromTheTokenEndpoint(t *testing.T) {
	t.Parallel()

	var leaked atomic.Bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	t.Cleanup(elsewhere.Close)

	ts := httptest.NewUnstartedServer(nil)
	iss := authtest.NewIssuer(t, "http://"+ts.Listener.Addr().String())
	iss.RegisterClient(webClient, webSecret)

	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			http.Redirect(w, r, elsewhere.URL+"/token", http.StatusTemporaryRedirect)

			return
		}

		iss.ServeHTTP(w, r)
	})
	ts.Start()
	t.Cleanup(ts.Close)
	p := newProvider(t, oidcConfig(iss))

	_, err := p.Exchange(t.Context(), signIn(t, p, nil), verifier, redirect, nonce)
	if err == nil || leaked.Load() {
		t.Errorf(
			"a redirecting token endpoint: err %v, followed %v, want an error and no request elsewhere",
			err,
			leaked.Load(),
		)
	}
}
