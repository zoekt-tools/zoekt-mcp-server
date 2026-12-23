package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
)

// Account identifies a GitHub user by numeric ID and login.
type Account struct {
	ID    UserID
	Login string
}

// UserAuth exchanges sign-in codes for account identities and revokes the temporary user tokens.
type UserAuth struct {
	clientID string
	secret   string
	web      string
	api      *client
	logger   *slog.Logger
}

// NewUserAuth loads the GitHub App client credentials for account linking.
func NewUserAuth(cfg *config.GitHub, hc *http.Client, logger *slog.Logger) (*UserAuth, error) {
	l := cfg.Identity.Link
	if l == nil {
		return nil, fmt.Errorf("%w: identity.link is not set", errConfig)
	}

	base, err := url.Parse(cfg.APIURL)
	if err != nil {
		return nil, fmt.Errorf("github apiURL: %w", err)
	}

	secret, err := l.GitHub.ClientSecret.Load()
	if err != nil {
		return nil, err
	}

	if hc == nil {
		hc = &http.Client{Timeout: requestTimeout}
	}

	return &UserAuth{
		clientID: l.GitHub.ClientID,
		secret:   string(secret),
		web:      strings.TrimSuffix(l.GitHub.WebURL, "/"),
		api: &client{base: base, hc: &http.Client{
			Transport:     hc.Transport,
			Timeout:       hc.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}},
		logger: logger,
	}, nil
}

// AuthorizeURL builds the GitHub sign-in URL with state and a PKCE challenge.
func (a *UserAuth) AuthorizeURL(redirectURI, state, challenge string) string {
	return a.web + "/login/oauth/authorize?" + url.Values{
		"client_id": {a.clientID}, "redirect_uri": {redirectURI}, "state": {state},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "allow_signup": {"false"},
	}.Encode()
}

// Identify resolves a sign-in code to a GitHub account and attempts to revoke the temporary token.
func (a *UserAuth) Identify(ctx context.Context, code, verifier, redirectURI string) (Account, error) {
	token, err := a.exchange(ctx, code, verifier, redirectURI)
	if err != nil {
		return Account{}, err
	}
	defer a.revoke(ctx, token)

	var u ghUser

	_, err = a.api.do(ctx, http.MethodGet, a.api.url("/user", nil), "Bearer "+token, &u)
	if err != nil {
		return Account{}, err
	}

	if u.ID <= 0 || u.Login == "" {
		return Account{}, fmt.Errorf("github: GET /user: %w: no id or login in the answer", errUnexpectedResponse)
	}

	return Account(u), nil
}

const (
	exchangePath         = "/login/oauth/access_token"
	maxExchangeBodyBytes = 64 << 10
)

// exchange decodes only the access token. The refresh token that an App
// with expiring tokens also sends is never read.
func (a *UserAuth) exchange(ctx context.Context, code, verifier, redirectURI string) (string, error) {
	form := url.Values{
		"client_id": {a.clientID}, "client_secret": {a.secret}, "code": {code},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.web+exchangePath, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("github: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "zoekt-mcp-server")

	resp, err := a.api.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: POST %s: %w", exchangePath, err)
	}

	defer func() { _ = resp.Body.Close() }()

	var answer struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github: POST %s: %w: %d", exchangePath, errUnexpectedResponse, resp.StatusCode)
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, maxExchangeBodyBytes)).Decode(&answer)
	if err != nil {
		return "", fmt.Errorf("github: POST %s: decode: %w", exchangePath, err)
	}
	// GitHub answers a bad code with 200 and an error field.
	if answer.Error != "" || answer.AccessToken == "" {
		return "", fmt.Errorf("github: POST %s: %w: %.64q", exchangePath, errCodeRefused, answer.Error)
	}

	return answer.AccessToken, nil
}

// revoke outlives a canceled request, so a person who closes the tab does
// not leave a live token behind.
func (a *UserAuth) revoke(ctx context.Context, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]string{"access_token": token})

	var req *http.Request

	if err == nil {
		path := "/applications/" + url.PathEscape(a.clientID) + "/token"
		req, err = http.NewRequestWithContext(ctx, http.MethodDelete, a.api.url(path, nil), bytes.NewReader(body))
	}

	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth(a.clientID, a.secret)
		_, err = a.api.send(req, req.Header.Get("Authorization"), nil)
	}

	if err != nil {
		a.logger.WarnContext(ctx, "github user token not revoked", "error", err)
	}
}
