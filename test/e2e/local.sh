#!/usr/bin/env bash
# Runs the end-to-end tests with nothing but Docker, git and Go. It builds a
# small fixture repository, indexes it with the Zoekt image that
# scripts/zoekt.sh pins, serves it with zoekt-webserver on a free 127.0.0.1
# port, and runs test/e2e against bin/zoekt-mcp-server over stdio and over
# HTTP. Everything it creates is removed on exit. Extra arguments go to
# `go test`, for example -run HTTP.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
binary=${E2E_BINARY:-$root/bin/zoekt-mcp-server}
repo=github.com/e2e/fixture
term=fixtureMarker
container=zoekt-mcp-server-e2e-$$
# Docker Desktop mounts only the paths it shares, which include the checkout
# but often not TMPDIR. The go tool ignores directories whose names start
# with a dot.
work=$(mktemp -d "$root/.e2e.XXXXXX")

cleanup() {
	local status=$?
	docker rm -f "$container" >/dev/null 2>&1 || true
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

log() { echo "==> $*" >&2; }

free_port() {
	local port
	for _ in $(seq 50); do
		port=$((20000 + RANDOM % 40000))
		if ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
			echo "$port"
			return 0
		fi
	done
	echo "no free port found" >&2
	return 1
}

[[ -x $binary ]] || {
	echo "$binary is missing; run go build -o bin/ ./cmd/... first" >&2
	exit 1
}

# commit_all makes the files under $work/src/e2e/$1 one commit of a new
# repository there.
commit_all() {
	git -C "$work/src/e2e/$1" init -q
	git -C "$work/src/e2e/$1" add -A
	git -C "$work/src/e2e/$1" -c user.name=e2e -c user.email=e2e@example.com commit -q -m "$1"
}
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

log "building the fixture repositories"
src=$work/src/e2e/fixture
mkdir -p "$src/internal/greet"
cat >"$src/go.mod" <<'EOF'
module github.com/e2e/fixture

go 1.22
EOF
cat >"$src/main.go" <<'EOF'
package main

import "github.com/e2e/fixture/internal/greet"

func main() {
	println(greet.Hello("zoekt"))
}
EOF
cat >"$src/internal/greet/greet.go" <<'EOF'
// Package greet says hello.
package greet

// Hello greets name. fixtureMarker lets the end-to-end tests find this file.
func Hello(name string) string {
	return "hello, " + name
}
EOF
cat >"$src/README.md" <<'EOF'
# fixture

A repository for the zoekt-mcp-server end-to-end tests.
EOF
commit_all fixture
mkdir -p "$work/src/e2e/other"
cat >"$work/src/e2e/other/hello.py" <<'EOF'
import sys


def hello(name):
    return "hello, " + name + sys.argv[0]
EOF
commit_all other

port=$(free_port)
export ZOEKT_DATA_DIR=$work/corpus ZOEKT_CONTAINER=$container ZOEKT_PORT=$port CLONE_URL="$work/src/{owner}/{name}"
printf '%s\n' "$repo" github.com/e2e/other >"$work/repos.txt"
"$root/scripts/zoekt.sh" sync "$work/repos.txt"
"$root/scripts/zoekt.sh" index
"$root/scripts/zoekt.sh" serve

log "running the end-to-end tests against zoekt-webserver on 127.0.0.1:$port"
cd "$root"
ZOEKT_ADDR=127.0.0.1:$port E2E_BINARY=$binary E2E_REPO=$repo E2E_TERM=$term \
	go test -count=1 -v "$@" ./test/e2e/ ./internal/index/
