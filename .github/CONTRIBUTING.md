# Contributing

## Build and test

Use the Go version in [go.mod](../go.mod). Install [pre-commit](https://pre-commit.com/), then install the Git hooks.

```sh
pre-commit install
```

Run these checks before you submit a pull request.

```sh
pre-commit run --all-files
go mod verify
go test -race -shuffle=on ./...
go build -o bin/ ./cmd/...
test/e2e/local.sh
```

The E2E tests need Git, curl, and a running Docker daemon. They test the server over stdio and HTTP against Zoekt with temporary repositories.

[CI](workflows/ci.yaml) also runs govulncheck and builds container images. To test the container build locally, install [ko](https://ko.build), then run this command.

```sh
KO_DOCKER_REPO=ghcr.io/zoekt-tools/zoekt-mcp-server \
  ko build --push=false --platform=linux/amd64,linux/arm64 ./cmd/zoekt-mcp-server
```

## Tool schemas

[schemas/](../schemas) contains snapshots of the tool definitions that MCP clients receive. After you change a tool definition, update the snapshots.

```sh
UPDATE_SNAPSHOTS=true go test ./tools/...
```

Review the snapshot diff before you commit. Keep tool names and arguments in the [server reference table](../docs/reference.md#tools) in sync with the snapshots.

## Issues

Use the [issue forms](ISSUE_TEMPLATE/).

## Pull requests

Use the [pull request template](https://github.com/zoekt-tools/.github/blob/main/.github/PULL_REQUEST_TEMPLATE.md).

Keep each pull request focused on one change.

Use [Conventional Commits](https://www.conventionalcommits.org/) for pull request titles and commit messages, such as `feat: add search`.
