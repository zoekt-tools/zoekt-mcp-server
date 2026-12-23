// Package authn verifies caller identities and protects MCP HTTP endpoints.
package authn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// metadataPath is the RFC 9728 well-known path of the protected resource
// metadata.
const metadataPath = "/.well-known/oauth-protected-resource"

const (
	mcpPath      = "/mcp"
	emailScope   = "email"
	emailKey     = "email"
	googleIssuer = "https://accounts.google.com"
)

var errNoCaller = errors.New("the request carries no verified caller")

// Authenticator verifies bearer tokens and restricts callers to configured email domains.
type Authenticator struct {
	verifier verifier
	domains  map[string]bool
	bearer   *auth.RequireBearerTokenOptions
	metadata *oauthex.ProtectedResourceMetadata
	logger   *slog.Logger
}

// New configures authentication for the selected provider and public server URL.
func New(cfg config.Authentication, publicURL string, hc *http.Client, logger *slog.Logger) *Authenticator {
	a := &Authenticator{logger: logger}

	var (
		issuer  string
		domains []string
	)

	switch {
	case cfg.Google != nil:
		g := cfg.Google
		a.verifier = newCache(&google{clientID: g.ClientID, endpoint: g.TokeninfoURL, hc: hc, logger: logger}, g.CacheTTL)
		issuer, domains = googleIssuer, g.AllowedDomains
	case cfg.OIDC != nil:
		a.verifier = newOIDC(*cfg.OIDC, hc, logger)
		issuer, domains = cfg.OIDC.Issuer, cfg.OIDC.AllowedDomains
	default:
		return a
	}

	a.domains = make(map[string]bool, len(domains))
	for _, d := range domains {
		a.domains[d] = true
	}

	origin := strings.TrimSuffix(publicURL, "/")
	a.bearer = &auth.RequireBearerTokenOptions{ResourceMetadataURL: origin + metadataPath, Scopes: []string{emailScope}}
	a.metadata = &oauthex.ProtectedResourceMetadata{
		Resource:               origin + mcpPath,
		AuthorizationServers:   []string{issuer},
		ScopesSupported:        []string{emailScope},
		BearerMethodsSupported: []string{"header"},
	}

	return a
}

// Mount registers the MCP endpoint and OAuth resource metadata.
func (a *Authenticator) Mount(mux *http.ServeMux, mcpHandler http.Handler) {
	if a.verifier == nil {
		mux.Handle(mcpPath, mcpHandler)

		return
	}

	mux.Handle(mcpPath, auth.RequireBearerToken(a.verifyToken, a.bearer)(a.admitDomains(mcpHandler)))
	metadata := auth.ProtectedResourceMetadataHandler(a.metadata)
	mux.Handle(metadataPath, metadata)
	// RFC 9728 clients without the WWW-Authenticate header look for the
	// metadata of the resource /mcp at the well-known path with /mcp appended.
	mux.Handle(metadataPath+mcpPath, metadata)
}

// Identify returns the authenticated caller attached to an MCP request.
func (a *Authenticator) Identify(_ context.Context, req *mcp.CallToolRequest) (tools.Caller, error) {
	if a.verifier == nil {
		return tools.Caller{Subject: "local"}, nil
	}

	if req.Extra == nil {
		return tools.Caller{}, errNoCaller
	}

	c, ok := callerOf(req.Extra.TokenInfo)
	if !ok {
		return tools.Caller{}, errNoCaller
	}

	return c, nil
}

// verifyToken sets Scopes to what Mount requires because every verifier has
// already checked that the token proves a verified email, which is what the
// email scope grants.
func (a *Authenticator) verifyToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	id, err := a.verifier.verify(ctx, token)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidToken) {
			a.logger.InfoContext(ctx, "bearer token rejected", "reason", err.Error())
		}

		return nil, err
	}

	return &auth.TokenInfo{
		UserID:     id.caller.Subject,
		Scopes:     []string{emailScope},
		Expiration: id.expires,
		Extra:      map[string]any{emailKey: id.caller.Email},
	}, nil
}

func (a *Authenticator) admitDomains(next http.Handler) http.Handler {
	if len(a.domains) == 0 {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := callerOf(auth.TokenInfoFromContext(r.Context()))
		if !ok || !a.domains[c.Domain()] {
			a.logger.InfoContext(r.Context(), "caller refused", "reason", "domain not allowed", "domain", c.Domain())
			http.Error(w, "forbidden: this server admits only accounts of its allowed domains", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

func callerOf(ti *auth.TokenInfo) (tools.Caller, bool) {
	if ti == nil {
		return tools.Caller{}, false
	}

	email, _ := ti.Extra[emailKey].(string)

	return tools.Caller{Subject: ti.UserID, Email: email}, ti.UserID != "" && email != ""
}

type identity struct {
	caller  tools.Caller
	expires time.Time
}

// go-sdk's RequireBearerToken answers a verify error wrapping
// auth.ErrInvalidToken with 401 and any other error with 500, and writes
// the error text into the response body. So every error is a fixed string
// that holds neither the token nor anything the identity provider sent.
type verifier interface {
	verify(ctx context.Context, token string) (identity, error)
}

func invalid(reason string) error { return fmt.Errorf("%w: %s", auth.ErrInvalidToken, reason) }

var errUnavailable = errors.New("token verification is unavailable, try again later")
