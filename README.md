# zoekt-mcp-server

Search and read code across repositories from an [MCP](https://modelcontextprotocol.io/) client. The server gives clients read-only access to a [Zoekt](https://github.com/sourcegraph/zoekt) index and optional Git history snapshots.

The server connects to `zoekt-webserver` through gRPC.

## Quickstart

This quickstart creates a local Zoekt index with Docker. You need Go as specified in [go.mod](go.mod), Git, curl, a running Docker daemon, and an MCP client.

Run these commands from the repository root to build the server and index two sample repositories.

```sh
go build -o bin/ ./cmd/...
printf '%s\n' github.com/modelcontextprotocol/go-sdk github.com/google/jsonschema-go > bin/repos.txt
scripts/zoekt.sh sync bin/repos.txt
scripts/zoekt.sh index
scripts/zoekt.sh serve
```

Register the server with your MCP client. The [local configuration](examples/local.yaml) uses stdio and connects to Zoekt at `127.0.0.1:6070`.

**[Codex](https://learn.chatgpt.com/docs/extend/mcp)**

```sh
codex mcp add zoekt -- "$PWD/bin/zoekt-mcp-server" serve -config "$PWD/examples/local.yaml"
```

**[Claude Code](https://code.claude.com/docs/en/mcp)**

```sh
claude mcp add --scope user zoekt -- "$PWD/bin/zoekt-mcp-server" serve -config "$PWD/examples/local.yaml"
```

Send this prompt in a new chat.

> Use Zoekt to explain how the MCP Go SDK turns a Go struct into a JSON Schema. Follow the implementation across repositories. Show how the code selects fields for the `required` list. Include file paths and line numbers.

## Use your own repositories

Add repository names to `bin/repos.txt`, one per line in the form `host/owner/name`. Run these commands to fetch and index the code.

```sh
scripts/zoekt.sh sync bin/repos.txt
scripts/zoekt.sh index
```

Zoekt loads the updated index automatically. Zoekt searches and default file reads use each repository's indexed `HEAD`.

The script stores repositories and index files in `~/.cache/zoekt-mcp-server`. Set `ZOEKT_DATA_DIR` to use another directory.

## Documentation

- [Server reference](docs/reference.md) covers tools, configuration, authentication, HTTP responses, and audit logs.
- [Git history configuration](docs/reference.md#git-history) shows how to enable tools for refs, revision comparisons, commit search, and reads at earlier revisions.
- [Contributing](.github/CONTRIBUTING.md) covers development and tests.
