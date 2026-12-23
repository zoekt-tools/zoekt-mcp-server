package authn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	keysMaxAge       = time.Hour
	refetchInterval  = time.Minute
	maxDocumentBytes = 1 << 20
)

var (
	errUnknownKey   = errors.New("unknown signing key")
	errNoSigningKey = errors.New("no RS256 or ES256 signing key")
	errBadDiscovery = errors.New("bad discovery document")
	errHTTPStatus   = errors.New("unexpected HTTP status")
)

type oidc struct {
	parser *jwt.Parser
	issuer string
	// aliases are other names of issuer that its tokens may carry.
	aliases []string
	keys    *keySet
}

const discoveryPath = "/.well-known/openid-configuration"

func discoveryURL(issuer string) string { return strings.TrimSuffix(issuer, "/") + discoveryPath }

func newOIDC(cfg config.OIDC, hc *http.Client, logger *slog.Logger) *oidc {
	return newVerifier(cfg.Issuer, nil, discoveryURL(cfg.Issuer), cfg.JWKSURL, cfg.Audience, hc, logger)
}

func newVerifier(
	issuer string,
	aliases []string,
	discovery, jwksURL, audience string,
	hc *http.Client,
	logger *slog.Logger,
) *oidc {
	return &oidc{
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg(), jwt.SigningMethodES256.Alg()}),
			jwt.WithAudience(audience),
			jwt.WithExpirationRequired(),
		),
		issuer:  issuer,
		aliases: aliases,
		keys:    &keySet{issuer: issuer, discovery: discovery, url: jwksURL, hc: hc, logger: logger},
	}
}

type oidcClaims struct {
	jwt.RegisteredClaims

	Email string `json:"email"`
	// EmailVerified is a JSON boolean, or the string "true" from identity
	// providers that send it that way.
	EmailVerified any    `json:"email_verified"`
	Nonce         string `json:"nonce"`
	Party         string `json:"azp"`
}

func (o *oidc) verify(ctx context.Context, token string) (identity, error) {
	c, err := o.claims(ctx, token)
	if err != nil {
		return identity{}, err
	}

	return identity{caller: tools.Caller{Subject: c.Subject, Email: c.Email}, expires: c.ExpiresAt.Time}, nil
}

func (o *oidc) claims(ctx context.Context, token string) (oidcClaims, error) {
	var c oidcClaims

	_, err := o.parser.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)

		return o.keys.lookup(ctx, kid)
	})
	if err != nil {
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return c, ctxErr
		}

		if errors.Is(err, errUnavailable) {
			return c, errUnavailable
		}

		return c, invalid(jwtReason(err))
	}

	switch {
	case c.Issuer != o.issuer && !slices.Contains(o.aliases, c.Issuer):
		return c, invalid("wrong issuer")
	case c.Subject == "" || c.Email == "":
		return c, invalid("no subject or email")
	case c.EmailVerified != true && c.EmailVerified != "true":
		return c, invalid("email address not verified")
	}

	return c, nil
}

// jwtReason names the first failed check with a fixed string, since the
// library's own messages may quote parts of the token.
func jwtReason(err error) string {
	switch {
	case errors.Is(err, errUnknownKey):
		return "unknown signing key"
	case errors.Is(err, jwt.ErrTokenMalformed):
		return "malformed"
	case errors.Is(err, jwt.ErrTokenSignatureInvalid), errors.Is(err, jwt.ErrTokenUnverifiable):
		return "bad signature or algorithm"
	case errors.Is(err, jwt.ErrTokenExpired):
		return "expired"
	case errors.Is(err, jwt.ErrTokenNotValidYet):
		return "not valid yet"
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return "wrong audience"
	case errors.Is(err, jwt.ErrTokenRequiredClaimMissing):
		return "missing a required claim"
	}

	return "rejected"
}

// keySet refetches at most once per refetchInterval, so tokens with made-up
// kids cannot make the server hammer the issuer, and it keeps the keys it
// holds while a refetch fails.
type keySet struct {
	issuer    string
	discovery string
	url       string
	hc        *http.Client
	logger    *slog.Logger
	group     singleflight.Group

	mu      sync.Mutex
	keys    []signingKey
	fetched time.Time
	tried   time.Time
}

type signingKey struct {
	kid string
	key any
}

func (s *keySet) lookup(ctx context.Context, kid string) (any, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	keys, fresh := s.keys, time.Since(s.fetched) < keysMaxAge
	s.mu.Unlock()

	if key, ok := pick(keys, kid); ok && fresh {
		return key, nil
	}

	keys, err = s.refresh(ctx)
	if err != nil {
		return nil, err
	}

	if key, ok := pick(keys, kid); ok {
		return key, nil
	}

	if keys == nil {
		return nil, errUnavailable
	}

	return nil, errUnknownKey
}

func (s *keySet) refresh(ctx context.Context) ([]signingKey, error) {
	result := s.group.DoChan("", func() (any, error) {
		s.mu.Lock()

		keys, due := s.keys, time.Since(s.tried) >= refetchInterval
		if due {
			s.tried = time.Now()
		}
		s.mu.Unlock()

		if !due {
			return keys, nil
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), verifyTimeout)
		defer cancel()

		fetched, err := s.fetch(ctx)
		if err != nil {
			s.logger.WarnContext(ctx, "OIDC signing keys not fetched", "error", err)

			return keys, nil
		}

		s.mu.Lock()
		s.keys, s.fetched = fetched, time.Now()
		s.mu.Unlock()

		return fetched, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-result:
		keys, _ := res.Val.([]signingKey)

		return keys, res.Err
	}
}

func pick(keys []signingKey, kid string) (any, bool) {
	if kid == "" {
		var set jwt.VerificationKeySet
		for _, k := range keys {
			set.Keys = append(set.Keys, k.key)
		}

		return set, len(set.Keys) > 0
	}

	for _, k := range keys {
		if k.kid == kid {
			return k.key, true
		}
	}

	return nil, false
}

func (s *keySet) fetch(ctx context.Context) ([]signingKey, error) {
	jwksURL := s.url
	if jwksURL == "" {
		doc, err := discover(ctx, s.hc, s.discovery, s.issuer)
		if err != nil {
			return nil, err
		}

		err = doc.check("jwks_uri", doc.JWKSURI)
		if err != nil {
			return nil, err
		}

		jwksURL = doc.JWKSURI
	}

	var set struct {
		Keys []jwk `json:"keys"`
	}

	err := getJSON(ctx, s.hc, jwksURL, &set)
	if err != nil {
		return nil, err
	}

	var keys []signingKey

	for _, k := range set.Keys {
		if key, ok := k.publicKey(); ok {
			keys = append(keys, signingKey{kid: k.Kid, key: key})
		}
	}

	if len(keys) == 0 {
		return nil, fmt.Errorf("%s: %w", jwksURL, errNoSigningKey)
	}

	return keys, nil
}

type discovery struct {
	Issuer        string `json:"issuer"`
	JWKSURI       string `json:"jwks_uri"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
}

func discover(ctx context.Context, hc *http.Client, url, issuer string) (discovery, error) {
	var doc discovery

	err := getJSON(ctx, hc, url, &doc)
	if err != nil {
		return doc, err
	}

	if doc.Issuer != issuer {
		return doc, fmt.Errorf("%w: issuer %q, not %q", errBadDiscovery, doc.Issuer, issuer)
	}

	return doc, nil
}

func (discovery) check(field, endpoint string) error {
	if endpoint == "" {
		return fmt.Errorf("%w: no %s", errBadDiscovery, field)
	}

	err := config.CheckEndpoint(endpoint)
	if err != nil {
		return fmt.Errorf("the discovery document's %s %q: %w", field, endpoint, err)
	}

	return nil
}

func getJSON(ctx context.Context, hc *http.Client, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %w %s", url, errHTTPStatus, resp.Status)
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, maxDocumentBytes)).Decode(v)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}

	return nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

const bitsPerByte = 8

func (k jwk) publicKey() (any, bool) {
	if k.Use != "" && k.Use != "sig" {
		return nil, false
	}

	switch {
	case k.Kty == "RSA" && (k.Alg == "" || k.Alg == jwt.SigningMethodRS256.Alg()):
		return k.rsaKey()
	case k.Kty == "EC" && k.Crv == "P-256" && (k.Alg == "" || k.Alg == jwt.SigningMethodES256.Alg()):
		return k.p256Key()
	}

	return nil, false
}

func (k jwk) rsaKey() (*rsa.PublicKey, bool) {
	n, errN := decodeB64(k.N)

	e, errE := decodeB64(k.E)
	if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
		return nil, false
	}

	exp := 0
	for _, b := range e {
		exp = exp<<bitsPerByte | int(b)
	}

	key := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}

	return key, key.N.BitLen() >= 2048 && key.E > 1
}

func (k jwk) p256Key() (*ecdsa.PublicKey, bool) {
	x, errX := decodeB64(k.X)

	y, errY := decodeB64(k.Y)
	if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
		return nil, false
	}

	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))

	return key, err == nil
}

func decodeB64(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return nil, fmt.Errorf("decode base64url: %w", err)
	}

	return b, nil
}
