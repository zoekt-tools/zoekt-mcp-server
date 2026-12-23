package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/cli"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/server"
)

// maxZoektReply is above gRPC's default 4 MiB, which a list_files of a large
// repository or a whole-file read can pass.
const maxZoektReply = 64 << 20

// Over stdio, stdout carries MCP messages only, so logs go to stderr on
// every transport.
func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "/etc/zoekt-mcp-server/config.yaml", "path to the configuration file")
	logLevel := fs.String("log-level", "info", "log level (debug, info, warn, error)")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(
			fs.Output(),
			"Usage: zoekt-mcp-server serve [flags]\n\n"+
				"Serves the code search tools over MCP, as the configuration says.\n\nFlags:\n",
		)
		fs.PrintDefaults()
	}

	err := fs.Parse(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return exitUsage
	}

	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments: %q\n", fs.Args())
		fs.Usage()

		return exitUsage
	}

	return runServer(*configPath, *logLevel, stderr)
}

func runServer(configPath, logLevel string, stderr io.Writer) int {
	logger, err := cli.NewLogger(stderr, "server", logLevel)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)

		return exitUsage
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		logger.Error("invalid configuration", "error", err)

		return exitUsage
	}

	conn, err := grpc.NewClient(cfg.Zoekt.Address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxZoektReply)))
	if err != nil {
		logger.Error("invalid configuration", "error", fmt.Errorf("zoekt.address: %w", err))

		return exitUsage
	}

	defer func() { _ = conn.Close() }()

	ctx, stop := cli.SignalContext()
	defer stop()

	audit, _ := cli.NewLogger(stderr, "audit", "info")

	srv, err := server.New(ctx, cfg, conn, logger, audit)
	if err != nil {
		logger.Error("failed to start", "error", err)

		return 1
	}

	logger.Info("starting", "version", cli.Version(), "zoekt", cfg.Zoekt.Address)

	err = srv.Run(ctx)
	if err != nil {
		logger.Error("server failed", "error", err)

		return 1
	}

	logger.Info("stopped")

	return 0
}
