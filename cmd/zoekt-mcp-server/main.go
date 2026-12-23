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

// exitUsage is the exit status for a command line or configuration the
// server cannot start with.
const exitUsage = 2

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)

		return exitUsage
	}

	var output string

	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "-h", "-help", "--help":
		output = usage
	case "-version", "--version":
		output = cli.Version() + "\n"
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)

		return exitUsage
	}

	_, err := io.WriteString(stdout, output)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "write stdout: %v\n", err)

		return 1
	}

	return 0
}
