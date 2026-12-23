package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/cli"
)

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")

	err := os.WriteFile(path, []byte(yaml), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestRunFailsWhenStdoutCannotBeWritten(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{"--help", "--version"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()

			stdout, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = stdout.Close() })

			var stderr bytes.Buffer
			if code := run([]string{flag}, stdout, &stderr); code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}

			if !strings.Contains(stderr.String(), "write stdout:") {
				t.Errorf("stderr = %q, want the stdout write error", stderr.String())
			}
		})
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	invalid := writeConfig(
		t,
		"version: 1\nzoekt: {address: 127.0.0.1:6070}\nlisten: {stdio: {}}\nauthentication: {none: {}}\nlimits: {files: 5}\n",
	)

	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = busy.Close() })
	busyPort := writeConfig(t, `version: 1
zoekt: {address: 127.0.0.1:6070}
listen: {http: {address: "`+busy.Addr().String()+`"}}
authentication: {none: {}}
`)

	tests := []struct {
		name       string
		args       []string
		want       int
		wantStdout string
		wantStderr string
	}{
		{name: "no command", args: nil, want: 2, wantStderr: "Usage:"},
		{name: "unknown command", args: []string{"index"}, want: 2, wantStderr: `unknown command "index"`},
		{name: "help", args: []string{"--help"}, want: 0, wantStdout: usage},
		{name: "version", args: []string{"-version"}, want: 0, wantStdout: cli.Version() + "\n"},
		{name: "serve help", args: []string{"serve", "-h"}, want: 0, wantStderr: "Usage: zoekt-mcp-server serve"},
		{name: "serve bad flag", args: []string{"serve", "-nope"}, want: 2, wantStderr: "flag provided but not defined"},
		{name: "serve extra args", args: []string{"serve", "extra"}, want: 2, wantStderr: "unexpected arguments"},
		{
			name:       "serve bad log level",
			args:       []string{"serve", "-config", invalid, "-log-level", "loud"},
			want:       2,
			wantStderr: `invalid log level "loud"`,
		},
		{
			name:       "serve missing config",
			args:       []string{"serve", "-config", filepath.Join(t.TempDir(), "none.yaml")},
			want:       2,
			wantStderr: `"msg":"invalid configuration"`,
		},
		{
			name:       "serve invalid config",
			args:       []string{"serve", "-config", invalid},
			want:       2,
			wantStderr: "field limits not found",
		},
		{
			name:       "serve http on a busy port",
			args:       []string{"serve", "-config", busyPort},
			want:       1,
			wantStderr: "address already in use",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			if got := run(tt.args, &stdout, &stderr); got != tt.want {
				t.Errorf("exit code = %d, want %d; stderr:\n%s", got, tt.want, stderr.String())
			}

			if tt.wantStdout != "" && stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}

			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}
