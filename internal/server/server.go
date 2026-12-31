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
	grants  *github.Refresher
	link    *link.Link
	scip    *tools.SCIP
	history *tools.GitHistory
}

// New loads the credentials and identity data named in cfg and initializes
// any configured link store. ctx bounds startup requests to that store.
func New(ctx context.Context, cfg *config.Config, zoekt grpc.ClientConnInterface, logger, audit *slog.Logger) (*Server, error) {
	var publicURL string
	if h := cfg.Listen.HTTP; h != nil {
		publicURL = h.PublicURL
	}
	s := &Server{cfg: cfg, zoekt: index.New(zoekt), logger: logger}
	var gh *access.GitHub
	if g := cfg.Authorization.Repositories.GitHub; g != nil {
		var err error
		if gh, err = s.github(ctx, g, publicURL); err != nil {
			return nil, err
		}
	}
	var plugins []tools.PluginTool
	if len(cfg.Plugins) > 0 {
		pluginClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects are not allowed")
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
	if cfg.SCIP != nil {
		var err error
		if s.scip, err = openSCIP(ctx, cfg.SCIP, logger); err != nil {
			return nil, err
		}
	}
	if cfg.GitHistory != nil {
		var err error
		if s.history, err = tools.OpenGitHistoryDir(cfg.GitHistory.Path, cfg.GitHistory.PollInterval, logger); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	s.authn = authn.New(cfg.Authentication, publicURL, &http.Client{Timeout: providerTimeout}, logger)
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: "zoekt-mcp-server", Version: cli.Version()}, &mcp.ServerOptions{Logger: logger})
	err := tools.Register(s.mcp, zoekt, tools.Host{
		Identify: s.authn.Identify,
		Policy:   access.New(cfg.Authorization, gh, logger),
		Audit: func(ctx context.Context, r tools.Record) {
			audit.LogAttrs(ctx, slog.LevelInfo, "tool call", r.LogAttrs()...)
		},
		Logger:     logger,
		Plugins:    plugins,
		SCIP:       s.scip,
		GitHistory: s.history,
	})
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func openSCIP(ctx context.Context, cfg *config.SCIP, logger *slog.Logger) (*tools.SCIP, error) {
	opts := tools.SCIPOptions{
		CacheBytes: cfg.CacheBytes,
		Logger:     logger,
	}
	switch src := cfg.Source; {
	case src.Dir != nil && src.File == nil:
		opts.PollInterval = src.Dir.PollInterval
		return tools.OpenSCIPDir(ctx, src.Dir.Path, opts)
	case src.File != nil && src.Dir == nil:
		return tools.OpenSCIPFile(ctx, src.File.Path, opts)
	default:
		return nil, errors.New("scip.source: exactly one of dir or file is required")
	}
}

// Close releases resources held by the server, such as an open SCIP store.
func (s *Server) Close() error {
	var errs []error
	if s.scip != nil {
		errs = append(errs, s.scip.Close())
	}
	if s.history != nil {
		errs = append(errs, s.history.Close())
	}
	return errors.Join(errs...)
}

func (s *Server) github(ctx context.Context, g *config.GitHub, publicURL string) (*access.GitHub, error) {
	gh := &access.GitHub{}
	var identity github.Identity
	var err error
	switch id := g.Identity; {
	case id.File != nil && id.Link == nil:
		identity, err = github.NewFileIdentity(id.File.Path)
	case id.Link != nil && id.File == nil:
		s.link, err = s.newLink(ctx, g, publicURL)
		if err == nil {
			identity, gh.LinkURL = s.link, s.link.URL()
		}
	default:
		err = errors.New("authorization.repositories.github.identity: exactly one of file or link is required")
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

// Handler builds the HTTP routes for MCP, account linking, and health checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.authn.Mount(mux, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		MaxRequestBodyBytes: maxBodyBytes,
		Logger:              s.logger,
	}))
	if s.link != nil {
		s.link.Mount(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", s.ready)
	return mux
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.zoekt.Ping(ctx); err != nil {
		s.logger.WarnContext(ctx, "not ready", "error", err)
		http.Error(w, "zoekt is unreachable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

// Run serves until ctx ends. With repositories.github or scip, it runs their
// background refresh loops for as long, and returns only after they stop and
// any SCIP store is closed.
func (s *Server) Run(ctx context.Context) (retErr error) {
	defer func() { retErr = errors.Join(retErr, s.Close()) }()
	var bg sync.WaitGroup
	defer bg.Wait()
	ctx, stopBG := context.WithCancel(ctx)
	defer stopBG()
	if s.grants != nil {
		bg.Go(func() { s.grants.Run(ctx) })
	}
	if s.scip != nil {
		bg.Go(func() { s.scip.Run(ctx) })
	}
	if s.history != nil {
		bg.Go(func() { s.history.Run(ctx) })
	}
	h := s.cfg.Listen.HTTP
	if h == nil {
		if err := s.mcp.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
			return err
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
	if err := srv.Shutdown(shutdownCtx); err != nil {
		shutdownErr = fmt.Errorf("shutdown: %w", err)
		if err := srv.Close(); err != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("close HTTP server: %w", err))
		}
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return errors.Join(shutdownErr, err)
	}
	return shutdownErr
}
