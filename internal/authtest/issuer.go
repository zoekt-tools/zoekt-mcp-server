package authtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Issuer serves test discovery documents, signing keys, and authorization endpoints.
type Issuer struct {
	URL  string
	Name string

	mu       sync.Mutex
	rsa      *rsa.PrivateKey
	rsaKID   string
	rotation int
	ec       *ecdsa.PrivateKey
	fetches  int
	clients  map[string]string
	user     SignedIn
	codes    map[string]authCode
	tamper   func(jwt.MapClaims)
	issued   []string
}

// SignedIn identifies the user returned by the next test sign-in.
type SignedIn struct {
	Subject string
	Email   string
}

type authCode struct {
	clientID, redirectURI, nonce, challenge string
	user                                    SignedIn
	expires                                 time.Time
}

// NewIssuer creates a test issuer with RSA and EC signing keys.
func NewIssuer(tb testing.TB, url string) *Issuer {
	tb.Helper()

	i := &Issuer{
		URL:     url,
		Name:    url,
		clients: map[string]string{},
		user:    SignedIn{Subject: ValidSubject, Email: ValidEmail},
		codes:   map[string]authCode{},
	}
	i.Rotate(tb)

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}

	i.ec = ec

	return i
}

// ServeIssuer starts a local test issuer and stops it during test cleanup.
func ServeIssuer(tb testing.TB) *Issuer {
	tb.Helper()

	ts := httptest.NewUnstartedServer(nil)
	i := NewIssuer(tb, "http://"+ts.Listener.Addr().String())
	ts.Config.Handler = i
	ts.Start()
	tb.Cleanup(ts.Close)

	return i
}

// Rotate replaces the RSA signing key and its key identifier.
func (i *Issuer) Rotate(tb testing.TB) {
	tb.Helper()

	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		tb.Fatal(err)
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	i.rotation++
	i.rsa, i.rsaKID = k, fmt.Sprintf("rsa-%d", i.rotation)
}

// KeyFetches returns the number of signing-key requests received.
func (i *Issuer) KeyFetches() int {
	i.mu.Lock()
	defer i.mu.Unlock()

	return i.fetches
}

// RegisterClient adds credentials accepted by the test token endpoint.
func (i *Issuer) RegisterClient(id, secret string) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.clients[id] = secret
}

// SignIn selects the user returned by subsequent sign-ins.
func (i *Issuer) SignIn(u SignedIn) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.user = u
}

// TamperIDToken sets a function that modifies claims before the issuer signs an ID token.
func (i *Issuer) TamperIDToken(f func(jwt.MapClaims)) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.tamper = f
}

// Issued returns a copy of the tokens issued by the test sign-in flow.
func (i *Issuer) Issued() []string {
	i.mu.Lock()
	defer i.mu.Unlock()

	return append([]string(nil), i.issued...)
}

// Claims returns valid claims for the supplied audience and the default test user.
func (i *Issuer) Claims(audience string) jwt.MapClaims {
	now := time.Now()

	return jwt.MapClaims{
		"iss":            i.Name,
		"aud":            audience,
		"sub":            ValidSubject,
		"email":          ValidEmail,
		"email_verified": true,
		"iat":            now.Unix(),
		"exp":            now.Add(time.Hour).Unix(),
	}
}

// Sign signs claims with the selected algorithm and fails the test on an error.
func (i *Issuer) Sign(tb testing.TB, method jwt.SigningMethod, claims jwt.MapClaims) string {
	tb.Helper()

	s, err := i.sign(method, claims)
	if err != nil {
		tb.Fatal(err)
	}

	return s
}

// Forge makes the classic forgeries of a token for claims: alg none, and
// HS256 keyed with the issuer's public RSA key, which a verifier that takes
// the algorithm from the token accepts.
func (i *Issuer) Forge(tb testing.TB, claims jwt.MapClaims) map[string]string {
	tb.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()

	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	none.Header["kid"] = i.rsaKID

	unsigned, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		tb.Fatal(err)
	}

	der, err := x509.MarshalPKIXPublicKey(&i.rsa.PublicKey)
	if err != nil {
		tb.Fatal(err)
	}

	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	hs.Header["kid"] = i.rsaKID

	hmac, err := hs.SignedString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if err != nil {
		tb.Fatal(err)
	}

	return map[string]string{"none": unsigned, "HS256": hmac}
}

func (i *Issuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	base, err := url.Parse(i.URL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	var doc any

	switch strings.TrimPrefix(r.URL.Path, base.Path) {
	case "/.well-known/openid-configuration":
		doc = map[string]string{
			"issuer":                 i.Name,
			"jwks_uri":               i.URL + "/keys",
			"authorization_endpoint": i.URL + "/authorize",
			"token_endpoint":         i.URL + "/token",
		}
	case "/authorize":
		i.authorize(w, r)

		return
	case "/token":
		i.token(w, r)

		return
	case "/keys":
		doc = i.keySet()
	default:
		http.NotFound(w, r)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, doc)
}

func writeJSON(w http.ResponseWriter, v any) {
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (i *Issuer) sign(method jwt.SigningMethod, claims jwt.MapClaims) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	t := jwt.NewWithClaims(method, claims)

	var key any

	switch method {
	case jwt.SigningMethodRS256:
		t.Header["kid"], key = i.rsaKID, i.rsa
	case jwt.SigningMethodES256:
		t.Header["kid"], key = "ec-1", i.ec
	default:
		return "", fmt.Errorf("%w: %s", errNoKey, method.Alg())
	}

	s, err := t.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}

	return s, nil
}

var errNoKey = errors.New("the issuer has no key for this algorithm")

func (i *Issuer) keySet() any {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.fetches++
	b64 := base64.RawURLEncoding.EncodeToString
	point, _ := i.ec.PublicKey.Bytes()

	return map[string]any{"keys": []map[string]string{
		{
			"kty": "RSA",
			"kid": i.rsaKID,
			"use": "sig",
			"alg": "RS256",
			"n":   b64(i.rsa.N.Bytes()),
			"e":   b64(big.NewInt(int64(i.rsa.E)).Bytes()),
		},
		{
			"kty": "EC",
			"kid": "ec-1",
			"use": "sig",
			"alg": "ES256",
			"crv": "P-256",
			"x":   b64(point[1:33]),
			"y":   b64(point[33:]),
		},
		{"kty": "RSA", "kid": "enc-1", "use": "enc", "n": b64(i.rsa.N.Bytes()), "e": "AQAB"},
	}}
}

func (i *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	i.mu.Lock()
	_, known := i.clients[q.Get("client_id")]
	i.mu.Unlock()

	redirect, err := url.Parse(q.Get("redirect_uri"))
	switch {
	case r.Method != http.MethodGet || !known || err != nil || !redirect.IsAbs():
		http.Error(w, "unknown client or redirect_uri", http.StatusBadRequest)

		return
	case q.Get("response_type") != "code" || !slices.Contains(strings.Fields(q.Get("scope")), "openid") ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "":
		http.Error(w, "want response_type=code, scope openid, state and an S256 code_challenge", http.StatusBadRequest)

		return
	}

	code := randomString("code-")

	i.mu.Lock()
	i.codes[code] = authCode{
		clientID: q.Get("client_id"), redirectURI: q.Get("redirect_uri"), nonce: q.Get("nonce"),
		challenge: q.Get("code_challenge"), user: i.user, expires: time.Now().Add(time.Minute),
	}
	i.issued = append(i.issued, code)
	i.mu.Unlock()

	back := redirect.Query()
	back.Set("code", code)
	back.Set("state", q.Get("state"))
	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound) //nolint:gosec // A fake redirects wherever the test asks.
}

func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("grant_type") != "authorization_code" {
		tokenError(w, http.StatusBadRequest, "invalid_request")

		return
	}

	id, secret := clientCredentials(r)
	code := r.PostForm.Get("code")

	i.mu.Lock()
	want, known := i.clients[id]
	c, found := i.codes[code]
	delete(i.codes, code)
	tamper := i.tamper
	i.mu.Unlock()

	if !known || subtle.ConstantTimeCompare([]byte(secret), []byte(want)) != 1 {
		tokenError(w, http.StatusUnauthorized, "invalid_client")

		return
	}

	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !found || c.clientID != id || c.redirectURI != r.PostForm.Get("redirect_uri") || time.Now().After(c.expires) ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
		tokenError(w, http.StatusBadRequest, "invalid_grant")

		return
	}

	claims := i.Claims(id)

	claims["sub"], claims["email"], claims["azp"] = c.user.Subject, c.user.Email, id
	if c.nonce != "" {
		claims["nonce"] = c.nonce
	}

	if tamper != nil {
		tamper(claims)
	}

	idToken, err := i.sign(jwt.SigningMethodRS256, claims)
	if err != nil {
		tokenError(w, http.StatusInternalServerError, "server_error")

		return
	}

	access := randomString("access-")

	i.mu.Lock()
	i.issued = append(i.issued, access, idToken)
	i.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "id_token": idToken})
}

// clientCredentials reads client_secret_basic, falling back to
// client_secret_post.
func clientCredentials(r *http.Request) (string, string) {
	id, secret, ok := r.BasicAuth()
	if !ok {
		return r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}

	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)

	return id, secret
}

func tokenError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, map[string]string{"error": code})
}

func randomString(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)

	return prefix + base64.RawURLEncoding.EncodeToString(b)
}
