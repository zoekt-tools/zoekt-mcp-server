package tools_test

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

var errNoToken = errors.New("no token")

// A host with its own authentication registers the same tools. It reads the
// user its bearer-token middleware stored in TokenInfo, keeps read_file to one
// email domain, and writes the audit line with its own logger.
func ExampleRegister() {
	conn, err := grpc.NewClient("zoekt-webserver:6070",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		log.Fatal(err)
	}

	audit := slog.Default().With("component", "audit")
	srv := mcp.NewServer(&mcp.Implementation{Name: "code-search", Version: "v1"}, nil)

	err = tools.Register(srv, conn, tools.Host{
		Identify: func(_ context.Context, req *mcp.CallToolRequest) (tools.Caller, error) {
			if req.Extra == nil || req.Extra.TokenInfo == nil {
				return tools.Caller{}, errNoToken
			}

			email, _ := req.Extra.TokenInfo.Extra["email"].(string)

			return tools.Caller{Subject: req.Extra.TokenInfo.UserID, Email: email}, nil
		},
		Policy: func(_ context.Context, c tools.Caller, t tools.Tool) (tools.Access, error) {
			if t == tools.ReadFile && !strings.HasSuffix(c.Email, "@example.com") {
				return tools.Access{}, tools.ErrDenied
			}

			return tools.Access{Scope: tools.AllRepos()}, nil
		},
		Audit: func(ctx context.Context, r tools.Record) {
			audit.LogAttrs(ctx, slog.LevelInfo, "tool call", r.LogAttrs()...)
		},
		Logger: slog.Default(),
	})
	if err != nil {
		log.Fatal(err)
	}
	// Output:
}
