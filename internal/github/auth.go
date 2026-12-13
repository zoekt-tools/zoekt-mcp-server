package github

import (
	"context"
	"crypto/rsa"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// credentials answer the Authorization header for the calls about one org.
type credentials interface {
	auth(ctx context.Context, org string) (string, error)
	// installation is true when the credentials are a GitHub App's, whose
	// repositories of an org are the installation's.
	installation() bool
}

type token string

func (t token) auth(context.Context, string) (string, error) { return "Bearer " + string(t), nil }

func (token) installation() bool { return false }

// app holds one installation token per org until shortly before it
// expires. GitHub issues them for an hour.
type app struct {
	id  int64
	key *rsa.PrivateKey
	api *client

	mu     sync.Mutex
	tokens map[string]installationToken
}

type installationToken struct {
	id      int64
	value   string
	expires time.Time
}

const tokenMargin = 5 * time.Minute

func newApp(id int64, pemKey []byte, api *client) (*app, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pemKey)
	if err != nil {
		return nil, fmt.Errorf("github app private key: %w", err)
	}
	return &app{id: id, key: key, api: api, tokens: map[string]installationToken{}}, nil
}

func (*app) installation() bool { return true }

func (a *app) auth(ctx context.Context, org string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.tokens[org]
	if t.value != "" && time.Now().Add(tokenMargin).Before(t.expires) {
		return "Bearer " + t.value, nil
	}
	appAuth, err := a.jwt()
	if err != nil {
		return "", err
	}
	if t.id == 0 {
		var inst struct {
			ID int64 `json:"id"`
		}
		if _, err := a.api.do(ctx, http.MethodGet, a.api.url("/orgs/"+org+"/installation", nil), appAuth, &inst); err != nil {
			return "", err
		}
		t.id = inst.ID
	}
	var issued struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := "/app/installations/" + strconv.FormatInt(t.id, 10) + "/access_tokens"
	if _, err := a.api.do(ctx, http.MethodPost, a.api.url(path, nil), appAuth, &issued); err != nil {
		return "", err
	}
	if strings.TrimSpace(issued.Token) == "" {
		return "", fmt.Errorf("github: POST %s: no token in the answer", path)
	}
	t.value, t.expires = issued.Token, issued.ExpiresAt
	a.tokens[org] = t
	return "Bearer " + t.value, nil
}

// jwt is the App's own credential. GitHub accepts at most ten minutes, and
// iat is a minute early for clock drift, as GitHub recommends.
func (a *app) jwt() (string, error) {
	now := time.Now()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(a.id, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}).SignedString(a.key)
	if err != nil {
		return "", fmt.Errorf("github app jwt: %w", err)
	}
	return "Bearer " + s, nil
}
