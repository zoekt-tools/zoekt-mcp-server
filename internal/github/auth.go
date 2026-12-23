package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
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
	id   int64
	sign appSigner
	api  *client

	mu     sync.Mutex
	tokens map[string]installationToken
}

type installationToken struct {
	id      int64
	value   string
	expires time.Time
}

const (
	tokenMargin = 5 * time.Minute
	jwtLifetime = 9 * time.Minute
)

type appSigner func(context.Context, [sha256.Size]byte) ([]byte, error)

func newApp(ctx context.Context, cfg *config.GitHubApp, api *client) (*app, error) {
	var (
		sign appSigner
		err  error
	)

	switch {
	case cfg.PrivateKey != nil && cfg.GoogleKMSKeyVersion == "":
		sign, err = pemSigner(*cfg.PrivateKey)
	case cfg.PrivateKey == nil && cfg.GoogleKMSKeyVersion != "":
		sign, err = googleKMSSigner(ctx, cfg.GoogleKMSKeyVersion)
	default:
		return nil, fmt.Errorf("%w: github app: exactly one of privateKey or googleKMSKeyVersion is required", errConfig)
	}

	if err != nil {
		return nil, err
	}

	return &app{id: cfg.ID, sign: sign, api: api, tokens: map[string]installationToken{}}, nil
}

func pemSigner(ref config.SecretRef) (appSigner, error) {
	pemKey, err := ref.Load()
	if err != nil {
		return nil, err
	}

	key, err := jwt.ParseRSAPrivateKeyFromPEM(pemKey)
	if err != nil {
		return nil, fmt.Errorf("github app private key: %w", err)
	}

	return func(_ context.Context, digest [sha256.Size]byte) ([]byte, error) {
		return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	}, nil
}

func (*app) installation() bool { return true }

func (a *app) auth(ctx context.Context, org string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	t := a.tokens[org]
	if t.value != "" && time.Now().Add(tokenMargin).Before(t.expires) {
		return "Bearer " + t.value, nil
	}

	appAuth, err := a.jwt(ctx)
	if err != nil {
		return "", err
	}

	if t.id == 0 {
		var inst struct {
			ID int64 `json:"id"`
		}

		_, err := a.api.do(ctx, http.MethodGet, a.api.url("/orgs/"+org+"/installation", nil), appAuth, &inst)
		if err != nil {
			return "", err
		}

		t.id = inst.ID
	}

	var issued struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}

	path := "/app/installations/" + strconv.FormatInt(t.id, 10) + "/access_tokens"

	_, err = a.api.do(ctx, http.MethodPost, a.api.url(path, nil), appAuth, &issued)
	if err != nil {
		return "", err
	}

	if strings.TrimSpace(issued.Token) == "" {
		return "", fmt.Errorf("github: POST %s: %w: no token in the answer", path, errUnexpectedResponse)
	}

	t.value, t.expires = issued.Token, issued.ExpiresAt
	a.tokens[org] = t

	return "Bearer " + t.value, nil
}

// jwt is the App's own credential. GitHub accepts at most ten minutes, and
// iat is a minute early for clock drift, as GitHub recommends.
func (a *app) jwt(ctx context.Context) (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(a.id, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(jwtLifetime)),
	})

	input, err := token.SigningString()
	if err != nil {
		return "", fmt.Errorf("github app jwt: %w", err)
	}

	signature, err := a.sign(ctx, sha256.Sum256([]byte(input)))
	if err != nil {
		return "", fmt.Errorf("github app jwt: %w", err)
	}

	return "Bearer " + input + "." + token.EncodeSegment(signature), nil
}
