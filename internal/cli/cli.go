// Package cli provides version information, logging, and signal handling for the command.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
)

var version = ""

var errLogLevel = errors.New("invalid log level")

// Version returns the injected release version, module version, or dev.
func Version() string {
	if version != "" {
		return version
	}

	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	return "dev"
}

// NewLogger creates a JSON logger with a component name and the requested level.
func NewLogger(w io.Writer, component, level string) (*slog.Logger, error) {
	var l slog.Level

	err := l.UnmarshalText([]byte(level))
	if err != nil {
		return nil, fmt.Errorf("%w %q", errLogLevel, level)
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
