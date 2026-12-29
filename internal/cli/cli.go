// Package cli provides version information, logging, and signal handling for the command.
package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
)

// Version returns the module version that the Go toolchain stamps from the VCS tag, or dev.
func Version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// NewLogger creates a JSON logger with a component name and the requested level.
func NewLogger(w io.Writer, component, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("invalid log level %q", level)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})).With("component", component), nil
}

// SignalContext cancels on an interrupt or SIGTERM and then restores default signal handling.
func SignalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// stop restores default signal handling, so a second signal ends a
	// process that is shutting down.
	context.AfterFunc(ctx, stop)
	return ctx, stop
}
