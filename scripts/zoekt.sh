#!/usr/bin/env bash
# Builds a local Zoekt corpus with upstream Zoekt in Docker. Every command is
# safe to rerun.
#
#   scripts/zoekt.sh sync  LIST   clone or fetch each repository in LIST as a bare repository
#   scripts/zoekt.sh index        index every bare repository with zoekt-git-index
#   scripts/zoekt.sh scip         index Go repositories with scip-go and compile scip.sqlite
#   scripts/zoekt.sh serve        run zoekt-webserver on 127.0.0.1:$ZOEKT_PORT
#   scripts/zoekt.sh stop         stop the webserver
#
# LIST has one repository per line as host/owner/name, for example
# github.com/sourcegraph/zoekt. Lines starting with # are skipped.
#
# ZOEKT_DATA_DIR where repos/, index/ and scip/ live (default ~/.cache/zoekt-mcp-server)
# CLONE_URL      clone URL template; {host}, {owner} and {name} are replaced
#                (default https://{host}/{owner}/{name}.git)
# ZOEKT_IMAGE    the upstream Zoekt image
# ZOEKT_PORT     port of the webserver on 127.0.0.1 (default 6070)
# ZOEKT_MCP_BIN  zoekt-mcp-server binary for scip-compact (default: zoekt-mcp-server in PATH)
set -euo pipefail

data_dir=${ZOEKT_DATA_DIR:-$HOME/.cache/zoekt-mcp-server}
default_clone_url='https://{host}/{owner}/{name}.git'
clone_url=${CLONE_URL:-$default_clone_url}
image=${ZOEKT_IMAGE:-ghcr.io/sourcegraph/zoekt@sha256:032aca2c0e46b37bd32c151fa4845fe89a802b28e950bbf7eefed8e20e45656c}
port=${ZOEKT_PORT:-6070}
container=${ZOEKT_CONTAINER:-zoekt-mcp-server-zoekt}

log() { echo "==> $*" >&2; }
die() {
	echo "zoekt.sh: $*" >&2
	exit 2
}

bare_repos() {
	find "$data_dir/repos" -type d -name '*.git' -prune 2>/dev/null | sort
}

sync_repo() {
	local repo=$1 host owner name dir url head_ref
	IFS=/ read -r host owner name <<<"$repo"
	[[ -n $host && -n $owner && -n $name && $repo == "$host/$owner/$name" ]] || die "bad repository $repo, want host/owner/name"
	dir=$data_dir/repos/$repo.git
	url=${clone_url//\{host\}/$host}
	url=${url//\{owner\}/$owner}
	url=${url//\{name\}/$name}
	if [[ -d $dir ]]; then
		log "fetch $repo"
		git -C "$dir" fetch --quiet --prune origin '+refs/heads/*:refs/heads/*'
	else
		log "clone $repo"
		mkdir -p "$(dirname "$dir")"
		git clone --quiet --bare "$url" "$dir.partial"
		mv "$dir.partial" "$dir"
	fi
	head_ref=$(git -C "$dir" ls-remote --symref origin HEAD | awk '$1 == "ref:" && $3 == "HEAD" { print $2 }')
	[[ $head_ref == refs/heads/* ]] || die "cannot determine the default branch of $repo"
	git -C "$dir" rev-parse --verify "$head_ref^{commit}" >/dev/null
	git -C "$dir" symbolic-ref HEAD "$head_ref"
	git -C "$dir" config zoekt.name "$repo"
	# zoekt-git-index copies every zoekt.* key into the shard, and the server
	# accepts this branch name as a revision of HEAD.
	git -C "$dir" config zoekt.default-branch "${head_ref#refs/heads/}"
	git -C "$dir" config zoekt.web-url "https://$repo"
	git -C "$dir" config zoekt.web-url-type "$([[ $host == github.com ]] && echo github || echo cgit)"
}

cmd_sync() {
	local list=${1:-}
	[[ -f $list ]] || die "sync needs a repository list file"
	local repo
	while IFS= read -r repo || [[ -n $repo ]]; do
		repo=${repo%%#*}
		repo=${repo//[[:space:]]/}
		[[ -z $repo ]] && continue
		sync_repo "$repo"
	done <"$list"
}

cmd_index() {
	mkdir -p "$data_dir/index"
	local dir rel
	bare_repos | while IFS= read -r dir; do
		rel=${dir#"$data_dir"/}
		log "index ${rel#repos/}"
		docker run --rm -u "$(id -u):$(id -g)" -v "$data_dir:/data" "$image" \
			zoekt-git-index -index /data/index "/data/$rel" >/dev/null 2>"$data_dir/index.log" ||
			{
				cat "$data_dir/index.log" >&2
				die "indexing $rel failed"
			}
	done
}

cmd_scip() {
	command -v scip-go >/dev/null 2>&1 || die "scip-go is required; install github.com/sourcegraph/scip-go/cmd/scip-go"
	local mcp_bin=${ZOEKT_MCP_BIN:-}
	if [[ -z $mcp_bin ]]; then
		if command -v zoekt-mcp-server >/dev/null 2>&1; then
			mcp_bin=zoekt-mcp-server
		else
			die "zoekt-mcp-server not found in PATH; install it or set ZOEKT_MCP_BIN"
		fi
	fi

	scip_tmp_dir=$(mktemp -d)
	trap 'rm -rf "${scip_tmp_dir:-}"' EXIT

	local repos_file=$scip_tmp_dir/repos.list
	bare_repos >"$repos_file"

	local src_root=$scip_tmp_dir/src
	local raw_root=$scip_tmp_dir/raw
	mkdir -p "$src_root" "$raw_root" "$data_dir/scip"

	local repo_args=()
	local dir rel repo work_dir scip_out idx=0
	while IFS= read -r dir; do
		[[ -z $dir ]] && continue
		git -C "$dir" cat-file -e HEAD:go.mod 2>/dev/null || continue
		rel=${dir#"$data_dir"/repos/}
		repo=${rel%.git}
		idx=$((idx + 1))
		work_dir=$src_root/$repo
		scip_out=$raw_root/$idx.scip
		mkdir -p "$work_dir"
		log "scip $repo"
		git -C "$dir" archive HEAD | tar -x -C "$work_dir"
		(cd "$work_dir" && scip-go --output "$scip_out") || die "scip-go failed for $repo"
		repo_args+=(-repo "$repo=$scip_out")
	done <"$repos_file"

	if [[ ${#repo_args[@]} -eq 0 ]]; then
		die "no Go repositories with go.mod found under $data_dir/repos"
	fi

	log "compact $data_dir/scip/scip.sqlite"
	"$mcp_bin" scip-compact -out "$data_dir/scip/scip.sqlite" -source-root "$src_root" "${repo_args[@]}"
}

cmd_serve() {
	cmd_stop
	log "zoekt-webserver on 127.0.0.1:$port"
	docker run -d --name "$container" -p "127.0.0.1:$port:6070" \
		-v "$data_dir/index:/data/index:ro" "$image" \
		zoekt-webserver -index /data/index -listen :6070 >/dev/null
	for _ in $(seq 60); do
		curl -fs -o /dev/null "http://127.0.0.1:$port/" && return 0
		sleep 0.5
	done
	docker logs "$container" >&2 || true
	die "zoekt-webserver was not ready after 30s"
}

cmd_stop() {
	docker rm -f "$container" >/dev/null 2>&1 || true
}

case ${1:-} in
sync) cmd_sync "${2:-}" ;;
index) cmd_index ;;
scip) cmd_scip ;;
serve) cmd_serve ;;
stop) cmd_stop ;;
*) die "usage: zoekt.sh sync LIST | index | scip | serve | stop" ;;
esac
