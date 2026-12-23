// Package server connects MCP tools to Zoekt over stdio or HTTP.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/access"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/authn"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/cli"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/link"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/plugin"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	// writeTimeout is well above one tool call, which tools.Limits bounds at
	// 10s by default.
	writeTimeout   = time.Minute
	idleTimeout    = 2 * time.Minute
	maxHeaderBytes = 64 << 10
	// maxBodyBytes is far above the arguments of any tool call.
	maxBodyBytes    = 1 << 20
	readyTimeout    = 2 * time.Second
	providerTimeout = 10 * time.Second
	// storeTimeout covers finding credentials, reading the link object and
	// creating it at start.
	storeTimeout = 30 * time.Second
)

// Server manages MCP sessions, authentication, and repository-permission refreshes.
type Server struct {
	cfg    *config.Config
	mcp    *mcp.Server
	authn  *authn.Authenticator
	zoekt  *index.Client
	logger *slog.Logger
	// grants is nil unless authorization.repositories.github is set.
	grants *github.Refresher
	link   *link.Link
}

// New loads the credentials and identity data named in cfg and initializes
// any configured link store. ctx bounds startup requests to that store.
func New(
	ctx context.Context,
	cfg *config.Config,
	zoekt grpc.ClientConnInterface,
	logger, audit *slog.Logger,
) (*Server, error) {
	var publicURL string
	if h := cfg.Listen.HTTP; h != nil {
		publicURL = h.PublicURL
	}

	s := &Server{cfg: cfg, zoekt: index.New(zoekt), logger: logger}

	var gh *access.GitHub

	if g := cfg.Authorization.Repositories.GitHub; g != nil {
		var err error

		gh, err = s.github(ctx, g, publicURL)
		if err != nil {
			return nil, err
		}
	}

	var plugins []tools.PluginTool

	if len(cfg.Plugins) > 0 {
		pluginClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errRedirect
			},
		}

		loadCtx, cancel := context.WithTimeout(ctx, providerTimeout)
		defer cancel()

		for _, p := range cfg.Plugins {
			loaded, err := plugin.Load(loadCtx, p, pluginClient)
			if err != nil {
				return nil, err
			}

			plugins = append(plugins, loaded...)
		}
	}

	s.authn = authn.New(cfg.Authentication, publicURL, &http.Client{Timeout: providerTimeout}, logger)
	s.mcp = mcp.NewServer(
		&mcp.Implementation{Name: "zoekt-mcp-server", Version: cli.Version()},
		&mcp.ServerOptions{Logger: logger},
	)

	err := tools.Register(s.mcp, zoekt, tools.Host{
		Identify: s.authn.Identify,
		Policy:   access.New(cfg.Authorization, gh, logger),
		Audit: func(ctx context.Context, r tools.Record) {
			audit.LogAttrs(ctx, slog.LevelInfo, "tool call", r.LogAttrs()...)
		},
		Logger:  logger,
		Plugins: plugins,
	})
	if err != nil {
		return nil, err
	}

	return s, nil
}

// Handler builds the HTTP routes for MCP, account linking, and health checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.authn.Mount(
		mux,
		mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{
			Stateless:           true,
			MaxRequestBodyBytes: maxBodyBytes,
			Logger:              s.logger,
		}),
	)

	if s.link != nil {
		s.link.Mount(mux)
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", s.ready)

	return mux
}

// Run serves until ctx ends. With repositories.github, it refreshes the
// grants for as long, and returns only after the refresh has stopped.
func (s *Server) Run(ctx context.Context) error {
	var refresh sync.WaitGroup
	defer refresh.Wait()

	ctx, stopRefresh := context.WithCancel(ctx)
	defer stopRefresh()

	if s.grants != nil {
		refresh.Go(func() { s.grants.Run(ctx) })
	}

	h := s.cfg.Listen.HTTP
	if h == nil {
		err := s.mcp.Run(ctx, &mcp.StdioTransport{})
		if err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("serve stdio: %w", err)
		}

		return nil
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", h.Address)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	s.logger.InfoContext(ctx, "listening", "address", ln.Addr().String(), "public_url", h.PublicURL)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	s.logger.InfoContext(ctx, "shutting down", "timeout", h.ShutdownTimeout.String())

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.ShutdownTimeout)
	defer cancel()

	var shutdownErr error

	err = srv.Shutdown(shutdownCtx)
	if err != nil {
		shutdownErr = fmt.Errorf("shutdown: %w", err)

		err := srv.Close()
		if err != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("close HTTP server: %w", err))
		}
	}

	err = <-errc
	if !errors.Is(err, http.ErrServerClosed) {
		return errors.Join(shutdownErr, err)
	}

	return shutdownErr
}

var (
	errRedirect       = errors.New("redirects are not allowed")
	errIdentityChoice = errors.New("exactly one of file or link is required")
)

func (s *Server) github(ctx context.Context, g *config.GitHub, publicURL string) (*access.GitHub, error) {
	gh := &access.GitHub{}

	var (
		identity github.Identity
		err      error
	)

	switch id := g.Identity; {
	case id.File != nil && id.Link == nil:
		identity, err = github.NewFileIdentity(id.File.Path)
	case id.Link != nil && id.File == nil:
		s.link, err = s.newLink(ctx, g, publicURL)
		if err == nil {
			identity, gh.LinkURL = s.link, s.link.URL()
		}
	default:
		err = fmt.Errorf("authorization.repositories.github.identity: %w", errIdentityChoice)
	}

	if err != nil {
		return nil, err
	}

	s.grants, err = github.NewRefresher(ctx, g, s.zoekt.View(index.All()), nil, s.logger)
	if err != nil {
		return nil, err
	}

	gh.Identity, gh.Grants = github.Cached(identity, g.IdentityTTL), s.grants

	return gh, nil
}

func (s *Server) newLink(ctx context.Context, g *config.GitHub, publicURL string) (*link.Link, error) {
	l := g.Identity.Link

	secret, err := l.OIDC.ClientSecret.Load()
	if err != nil {
		return nil, err
	}

	hc := &http.Client{Timeout: providerTimeout}

	provider, err := authn.NewProvider(s.cfg.Authentication, l.OIDC.ClientID, secret, hc, s.logger)
	if err != nil {
		return nil, err
	}

	ua, err := github.NewUserAuth(g, hc, s.logger)
	if err != nil {
		return nil, err
	}

	var store link.Store

	if g := l.Store.GCS; g != nil {
		ctx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()

		store, err = link.NewGCSStore(ctx, g.Endpoint, g.Bucket, g.Object)
	} else {
		store, err = link.NewFileStore(l.Store.File.Path)
	}

	if err != nil {
		return nil, err
	}

	return link.New(publicURL, provider, ua, store, s.logger), nil
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()

	err := s.zoekt.Ping(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "not ready", "error", err)
		http.Error(w, "zoekt is unreachable", http.StatusServiceUnavailable)

		return
	}

	_, _ = io.WriteString(w, "ok\n")
}
