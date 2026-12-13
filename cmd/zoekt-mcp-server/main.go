// Command zoekt-mcp-server serves code search over a Zoekt index to coding
// agents as MCP tools.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/cli"
)

const usage = `Usage: zoekt-mcp-server <command> [flags]

Commands:
  serve  Serve the code search tools over MCP, as the configuration says.

Run "zoekt-mcp-server <command> -h" for the flags of a command, or
"zoekt-mcp-server -version" for the version.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "-h", "-help", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	case "-version", "--version":
		_, _ = fmt.Fprintln(stdout, cli.Version())
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
