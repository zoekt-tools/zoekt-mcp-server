package authn

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/authtest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const audience = "zoekt-mcp"

var errConnectionRefused = errors.New("connection refused")

// served answers every request from h in memory, so a synctest bubble's
// fake clock covers the whole exchange.
type served struct {
	h    http.Handler
	down *bool
}

func (s served) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.down != nil && *s.down {
		return nil, errConnectionRefused
	}

	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r)

	return rec.Result(), nil
}

func newTestOIDC(iss *authtest.Issuer, jwksURL string, down *bool) *oidc {
	cfg := config.OIDC{Issuer: iss.URL, Audience: audience, JWKSURL: jwksURL}

	return newOIDC(cfg, &http.Client{Transport: served{h: iss, down: down}}, slog.New(slog.DiscardHandler))
}

func TestOIDCAcceptsTheIssuersTokens(t *testing.T) {
	t.Parallel()

	iss := authtest.NewIssuer(t, "https://idp.example.com/realms/dev")
	for name, o := range map[string]*oidc{
		"discovered keys": newTestOIDC(iss, "", nil),
		"explicit keys":   newTestOIDC(iss, iss.URL+"/keys", nil),
	} {
		for _, method := range []jwt.SigningMethod{jwt.SigningMethodRS256, jwt.SigningMethodES256} {
			claims := iss.Claims(audience)

			id, err := o.verify(t.Context(), iss.Sign(t, method, claims))
			if err != nil {
				t.Errorf("%s, %s: %v", name, method.Alg(), err)

				continue
			}

			exp, _ := claims["exp"].(int64)

			want := identity{
				caller:  tools.Caller{Subject: authtest.ValidSubject, Email: authtest.ValidEmail},
				expires: time.Unix(exp, 0),
			}
			if id.caller != want.caller || !id.expires.Equal(want.expires) {
				t.Errorf("%s, %s: got %+v, want %+v", name, method.Alg(), id, want)
			}
		}
	}
}

func TestOIDCCanceledWaiterLeavesSharedKeyFetchRunning(t *testing.T) {
	t.Parallel()
	iss := authtest.NewIssuer(t, "https://idp.example.com")
	synctest.Test(t, func(t *testing.T) {
		started, hold := make(chan struct{}), make(chan struct{})

		release := sync.OnceFunc(func() { close(hold) })
		defer release()

		hc := &http.Client{Transport: served{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-hold
			iss.ServeHTTP(w, r)
		})}}
		o := newOIDC(
			config.OIDC{Issuer: iss.URL, Audience: audience, JWKSURL: iss.URL + "/keys"},
			hc,
			slog.New(slog.DiscardHandler),
		)
		token := iss.Sign(t, jwt.SigningMethodRS256, iss.Claims(audience))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		first, second := make(chan error, 1), make(chan error, 1)

		go func() {
			_, err := o.verify(ctx, token)
			first <- err
		}()

		<-started

		go func() {
			_, err := o.verify(t.Context(), token)
			second <- err
		}()

		synctest.Wait()
		cancel()
		synctest.Wait()

		select {
		case err := <-first:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("canceled verification returned %v, want context.Canceled", err)
			}
		default:
			t.Error("canceled verification still blocked on the shared key fetch")
		}

		release()

		err := <-second
		if err != nil {
			t.Errorf("live verification returned %v, want success", err)
		}
	})
}

func TestOIDCRefusesTokens(t *testing.T) {
	t.Parallel()
	iss := authtest.NewIssuer(t, "https://idp.example.com")
	o := newTestOIDC(iss, "", nil)
	with := func(change func(jwt.MapClaims)) string {
		c := iss.Claims(audience)
		change(c)

		return iss.Sign(t, jwt.SigningMethodRS256, c)
	}
	forged := iss.Forge(t, iss.Claims(audience))
	other := authtest.NewIssuer(t, iss.URL)

	tests := map[string]struct {
		token  string
		reason string
	}{
		"alg none":                     {token: forged["none"], reason: "bad signature or algorithm"},
		"HS256 keyed with the RSA key": {token: forged["HS256"], reason: "bad signature or algorithm"},
		"signed by another key": {
			token:  other.Sign(t, jwt.SigningMethodES256, iss.Claims(audience)),
			reason: "bad signature or algorithm",
		},
		"not a JWT": {token: authtest.Valid, reason: "malformed"},
		"wrong issuer": {
			token:  with(func(c jwt.MapClaims) { c["iss"] = "https://evil.example.com" }),
			reason: "wrong issuer",
		},
		"wrong audience": {
			token:  with(func(c jwt.MapClaims) { c["aud"] = "another-api" }),
			reason: "wrong audience",
		},
		"expired": {
			token:  with(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Second).Unix() }),
			reason: "expired",
		},
		"no expiry": {
			token:  with(func(c jwt.MapClaims) { delete(c, "exp") }),
			reason: "missing a required claim",
		},
		"not valid yet": {
			token:  with(func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() }),
			reason: "not valid yet",
		},
		"email not verified": {
			token:  with(func(c jwt.MapClaims) { c["email_verified"] = false }),
			reason: "email address not verified",
		},
		"email_verified missing": {
			token:  with(func(c jwt.MapClaims) { delete(c, "email_verified") }),
			reason: "email address not verified",
		},
		"email_verified the string yes": {
			token:  with(func(c jwt.MapClaims) { c["email_verified"] = "yes" }),
			reason: "email address not verified",
		},
		"no email": {
			token:  with(func(c jwt.MapClaims) { delete(c, "email") }),
			reason: "no subject or email",
		},
		"no subject": {
			token:  with(func(c jwt.MapClaims) { delete(c, "sub") }),
			reason: "no subject or email",
		},
	}
	for name, tt := range tests {
		_, err := o.verify(t.Context(), tt.token)
		if !errors.Is(err, auth.ErrInvalidToken) || err.Error() != "invalid token: "+tt.reason {
			t.Errorf("%s: got %v, want invalid token: %s", name, err, tt.reason)
		}
	}

	_, err := o.verify(t.Context(), with(func(c jwt.MapClaims) { c["email_verified"] = "true" }))
	if err != nil {
		t.Errorf(`email_verified "true": %v`, err)
	}
}

func TestOIDCTrustsADiscoveredKeySetOnlyOverHTTPS(t *testing.T) {
	t.Parallel()

	for jwksURI, trusted := range map[string]bool{
		"https://keys.example.com/keys": true,
		"http://127.0.0.1:8443/keys":    true,
		"http://[::1]:8443/keys":        true,
		"http://localhost:8443/keys":    true,
		"http://keys.example.com/keys":  false,
		"/keys":                         false,
	} {
		iss := authtest.NewIssuer(t, "https://idp.example.com")
		discovery := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/openid-configuration" {
				err := json.NewEncoder(w).Encode(map[string]string{"issuer": iss.URL, "jwks_uri": jwksURI})
				if err != nil {
					t.Error(err)
				}

				return
			}

			iss.ServeHTTP(w, r)
		})
		o := newOIDC(
			config.OIDC{Issuer: iss.URL, Audience: audience},
			&http.Client{Transport: served{h: discovery}},
			slog.New(slog.DiscardHandler),
		)

		_, err := o.verify(t.Context(), iss.Sign(t, jwt.SigningMethodRS256, iss.Claims(audience)))
		switch {
		case trusted && err != nil:
			t.Errorf("jwks_uri %s: %v, want the token accepted", jwksURI, err)
		case !trusted && (!errors.Is(err, errUnavailable) || iss.KeyFetches() != 0):
			t.Errorf("jwks_uri %s: %v after %d key set fetches, want errUnavailable and none", jwksURI, err, iss.KeyFetches())
		}
	}
}

func TestOIDCKeyRotation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		iss := authtest.NewIssuer(t, "https://idp.example.com")
		o := newTestOIDC(iss, "", nil)

		_, err := o.verify(t.Context(), iss.Sign(t, jwt.SigningMethodRS256, iss.Claims(audience)))
		if err != nil {
			t.Fatal(err)
		}

		iss.Rotate(t)

		rotated := iss.Sign(t, jwt.SigningMethodRS256, iss.Claims(audience))
		for range 5 {
			_, err := o.verify(t.Context(), rotated)
			if err == nil || !strings.Contains(err.Error(), "unknown signing key") {
				t.Fatalf("within a minute of the last fetch: %v, want unknown signing key", err)
			}
		}

		if n := iss.KeyFetches(); n != 1 {
			t.Errorf("unknown kids fetched the key set %d times within a minute, want once", n)
		}

		time.Sleep(refetchInterval)

		_, err = o.verify(t.Context(), rotated)
		if err != nil {
			t.Errorf("a minute later: %v, want the rotated key fetched and accepted", err)
		}

		if n := iss.KeyFetches(); n != 2 {
			t.Errorf("key set fetched %d times, want 2", n)
		}
	})
}

func TestOIDCIssuerUnreachable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		iss := authtest.NewIssuer(t, "https://idp.example.com")
		down := true
		o := newTestOIDC(iss, "", &down)
		token := iss.Sign(t, jwt.SigningMethodES256, iss.Claims(audience))

		_, err := o.verify(t.Context(), token)
		if !errors.Is(err, errUnavailable) || errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("no keys and the issuer down: %v, want errUnavailable", err)
		}

		time.Sleep(refetchInterval)

		down = false

		_, err = o.verify(t.Context(), token)
		if err != nil {
			t.Fatalf("issuer back: %v", err)
		}

		down = true

		time.Sleep(keysMaxAge)

		_, err = o.verify(t.Context(), iss.Sign(t, jwt.SigningMethodES256, iss.Claims(audience)))
		if err != nil {
			t.Errorf("held keys past their age with the issuer down: %v, want them still used", err)
		}
	})
}
