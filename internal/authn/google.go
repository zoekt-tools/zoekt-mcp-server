package authn

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const maxTokeninfoBytes = 64 << 10

type google struct {
	clientID string
	endpoint string
	hc       *http.Client
	logger   *slog.Logger
}

// tokeninfo is the part of Google's tokeninfo answer the checks read. Every
// field is a JSON string, exp and email_verified included.
type tokeninfo struct {
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified string `json:"email_verified"`
	Exp           string `json:"exp"`
	Scope         string `json:"scope"`
}

// verify posts the token as a form, so it is never in a URL that a proxy or
// an error message could record.
func (g *google) verify(ctx context.Context, token string) (identity, error) {
	form := url.Values{"access_token": {token}}.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, strings.NewReader(form))
	if err != nil {
		g.logger.ErrorContext(ctx, "tokeninfo request not built", "error", err)

		return identity{}, errUnavailable
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.hc.Do(req)
	if err != nil {
		g.logger.WarnContext(ctx, "tokeninfo request failed", "error", err)

		return identity{}, errUnavailable
	}

	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return identity{}, invalid("Google does not accept it")
	default:
		g.logger.WarnContext(ctx, "tokeninfo answered with an unexpected status", "status", resp.StatusCode)

		return identity{}, errUnavailable
	}

	var ti tokeninfo

	err = json.NewDecoder(io.LimitReader(resp.Body, maxTokeninfoBytes)).Decode(&ti)
	if err != nil {
		g.logger.WarnContext(ctx, "tokeninfo answer is not the expected JSON", "error", err)

		return identity{}, errUnavailable
	}

	return ti.identity(g.clientID, time.Now())
}

func (ti tokeninfo) identity(clientID string, now time.Time) (identity, error) {
	exp, err := strconv.ParseInt(ti.Exp, 10, 64)
	switch {
	case ti.Aud != clientID:
		return identity{}, invalid("issued to another OAuth client")
	case ti.EmailVerified != "true":
		return identity{}, invalid("email address not verified")
	case err != nil:
		return identity{}, invalid("no expiry")
	case !now.Before(time.Unix(exp, 0)):
		return identity{}, invalid("expired")
	case !hasEmailScope(ti.Scope):
		return identity{}, invalid("no email scope")
	case ti.Sub == "" || ti.Email == "":
		return identity{}, invalid("no subject or email")
	}

	return identity{caller: tools.Caller{Subject: ti.Sub, Email: ti.Email}, expires: time.Unix(exp, 0)}, nil
}

func hasEmailScope(scopes string) bool {
	for s := range strings.FieldsSeq(scopes) {
		if s == emailScope || s == "https://www.googleapis.com/auth/userinfo.email" {
			return true
		}
	}

	return false
}
