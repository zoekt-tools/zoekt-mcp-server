# Server reference

See the [quickstart](../README.md#quickstart) to build the server and connect an MCP client.

## Tools

The server exposes a subset of the Sourcegraph MCP tools. Zoekt searches use each repository's indexed `HEAD`. Git history tools use the repository's published Git snapshot.

| Tool | Arguments | Result |
| --- | --- | --- |
| `keyword_search` | `query` (required) | Matching lines grouped by file, with match counts and truncation notices. |
| `read_file` | `repo`, `path` (required), `startLine`, `endLine`, `revision` | Numbered lines and the commit ID. The result includes the next `startLine` if more lines remain. |
| `list_files` | `repo` (required), `path`, `revision`, `recursive` | Directories and files under `path`, or all files below it with `recursive: true`. |
| `list_repos` | `query` (required), `limit` | Repository names, indexed commits, branch metadata, file counts, index times, and SCIP status when `scip` is configured. |
| `go_to_definition` | `repo`, `path`, `symbol` (required), `revision` | Symbol definitions and SCIP implementations across accessible indexed repositories when `scip` is configured, with Zoekt ctags fallback for repositories without a SCIP index. |
| `find_references` | `repo`, `path`, `symbol` (required), `revision`, `limit` | Direct and 1-hop SCIP-related symbol references (when the indexer emits `is_reference`) across accessible indexed repositories when `scip` is configured, with Zoekt fallback for repositories without a SCIP index. |
| `list_refs` | `repo` (required), `tagsOnly`, `headsOnly`, `containsCommit`, `revisions`, `count` | Branch and tag refs with object IDs. |
| `compare_revisions` | `repo`, `base`, `head` (required), `first`, `after` | File diffs between two revisions. The result includes a cursor if another page is available. |
| `commit_search` | `repos` (required), `messageTerms`, `authors`, `files`, `after`, `before`, `revisions`, `count` | Matching commits with repository, commit ID, date, author, and subject. |

Set `scip` to register `go_to_definition` and `find_references`. Set [`gitHistory`](#git-history) to register `list_refs`, `compare_revisions`, and `commit_search`.

MCP clients find registered tools with `tools/list`. They invoke the tools with `tools/call` over stdio or HTTP.

For `list_repos`, `query` is a case-insensitive substring. Use an empty string to list all accessible repositories. When `scip` is configured, each line also shows `scip@<commit>`, `scip@<commit> (behind HEAD)`, or `no scip`.

For `list_files`, `path` defaults to the repository root. Directories appear first with a trailing `/`. Each group uses sorted paths.

### Keyword queries

`keyword_search` converts supported Sourcegraph keyword syntax into a Zoekt query.

- Words match literal text and ignore case. All words must match in the same file.
- Use `"a quoted phrase"` to match text with spaces. Inside quotes, escape a quote as `\"` and a backslash as `\\`.
- Use `/pattern/` for an RE2 regular expression.
- Use uppercase `AND`, `OR`, and `NOT` with parentheses to combine expressions. A leading `-` excludes a term.
- Quote literal text that contains a colon, such as `"localhost:8080"`.

| Filter | Effect |
| --- | --- |
| `repo:PATTERN` | Match repository names with a case-insensitive RE2 pattern. |
| `file:PATTERN` | Match file paths with a case-insensitive RE2 pattern. |
| `lang:NAME` | Select a language, such as `lang:go`. |
| `case:yes` | Make text and pattern matches case-sensitive. |
| `count:N` | Request up to N matching lines, with no context. The server caps N at 1000. |
| `type:symbol` | Search ctags definitions and show each symbol's kind. |
| `rev:REV` | Select the indexed revision. Requires a `repo:` filter. |

Prefix `repo:`, `file:`, or `lang:` with `-` to exclude matches. `type:file` is the default search type. `count:all` requests the server cap.

`case:`, `count:`, `type:`, and `rev:` apply to the whole query. Keep them outside parentheses. The server rejects negated forms and unsupported filters.

For example, search for definitions of `NewServer`.

```text
repo:go-sdk type:symbol NewServer
```

Symbol searches need an index built with ctags. The Zoekt image used by `scripts/zoekt.sh` includes `universal-ctags`.

### Revisions

`keyword_search`, `list_files`, `go_to_definition`, and `find_references` accept three forms of the indexed revision.

- `HEAD`.
- The name of the recorded default branch.
- A prefix of at least seven hexadecimal digits from the indexed commit ID.

`read_file` accepts the same revisions when `gitHistory` is absent.

With `gitHistory` set, `read_file` reads from Zoekt if you omit `revision` or set it to `HEAD`. For an explicit branch, tag, or commit, the server checks the Git snapshot. If the commit matches the indexed `HEAD`, the server reads from Zoekt. It reads other commits from the Git snapshot.

`scripts/zoekt.sh sync` records the default branch as `zoekt.default-branch` in each mirror. The indexer copies this value into the index. Existing indexes receive it when the next commit triggers indexing. Without this metadata, use `HEAD` or the indexed commit.

### Git history queries

`list_refs` lists branches and tags. Use these arguments to filter refs.

- Set `tagsOnly` for tags or `headsOnly` for branches.
- Set `containsCommit` to include only refs that contain the specified commit.
- Set `revisions` to match ref names or ref globs.

`compare_revisions` compares the trees at `base` and `head`. Both arguments accept a branch, tag, or commit. Use the returned cursor as `after` to request the next page.

`commit_search` searches up to 20 named repositories. By default, it searches the history of `HEAD` in each Git snapshot. Set `revisions` to search branch names, tag names, commits, or ref globs.

- Use `messageTerms` to require all terms in the commit message.
- Use `authors` to match any of the supplied substrings in the author's name or email address.
- Use `files` to filter by literal paths relative to the repository root.
- Use `after` and `before` to filter by commit date. Enter a UTC date in `YYYY-MM-DD` form or use an RFC3339 timestamp.

### Result limits

| Result | Default limit |
| --- | --- |
| Keyword search | 15 files, 3 matching lines per file, with one context line on each side. |
| File reading | 500 lines. Git history reads accept text files up to 8 MiB. |
| File listing | 1000 entries. |
| Repository listing | 50 repositories. Use `limit` to request up to 1000. |
| Definitions (`go_to_definition`) | 10 definitions. |
| References (`find_references`) | 10 references by default. Use `limit` to request up to 200. |
| SCIP source snippets | 25 unique files fetched from Zoekt per call. |
| Git ref listing (`list_refs`) | 50 refs. Use `count` to request up to 100. |
| Revision comparison (`compare_revisions`) | 50 changed files per page. Use `first` to request up to 100. |
| Commit search (`commit_search`) | 50 commits across the requested repositories. Use `count` to request up to 100. |

`count:N` requests up to N matches across the returned files, with no context. The server caps N at 1000. Each result stops at 24 KiB. Lines longer than 256 bytes end with `[cut N bytes]`.

A call times out after 10 seconds. Zoekt gets 8 seconds to return results. Zoekt also stops at 10,000 matches per shard or 100,000 matches overall. Partial results report counts as lower bounds.

File listings can miss entries when more than 10,000 files match. The response reports this condition.

The configuration file cannot change these limits. Programs that embed the tools can set `tools.Host.Limits`.

### Errors and schemas

Invalid queries, missing files, and invalid arguments produce tool errors that the client can correct. Unexpected backend failures and timeouts produce errors with a call ID. Use that ID to find the corresponding log entry.

[schemas/](../schemas) contains the tool definitions that MCP clients receive. The core tools reject undeclared arguments (`additionalProperties: false`). The [tools package](../tools) registers the tools on an MCP server. See [ExampleRegister](../tools/example_test.go) for use with a custom transport and authentication.

### Plugins (experimental `v1alpha1`)

External HTTP+JSON sidecars configured under `plugins` add read-only tools that plug into the server's fixed scoped search cycle at named extension points.

The server rejects plugins that use a [core tool name](#tools), `search_code`, or `find_symbol`.

At startup, the server calls `GET <endpoint>/v1alpha1/tools` and registers only the tools allowlisted in `plugins[].tools`. Each tool descriptor declares `extensionPoints`. `pre_search` is required, and `annotate` is optional. Startup fails if any configured tool is missing, duplicated, has an invalid schema, declares invalid `extensionPoints` (empty, duplicate, unknown, or missing `pre_search`), or if the sidecar redirects.

| Extension point | Required | Role in host search cycle |
| --- | --- | --- |
| `pre_search` | Yes | Narrows candidate file paths and optional keyword query before Zoekt applies display limits. |
| `annotate` | No | Attaches verified single-line byte-range annotations to matched files from SHA-256 digests and sizes. When omitted, the server skips fetching whole file contents from Zoekt and skips the `annotate` phase. |

| Endpoint | Request | Response |
| --- | --- | --- |
| `GET /v1alpha1/tools` | — | `{"tools": [{"name", "title", "description", "inputSchema", "repoArg", "revisionArg", "extensionPoints": ["pre_search", "annotate"]}]}` |
| `POST /v1alpha1/pre-search` | `{"tool", "head": {"repo", "commit"}, "arguments": {...}}` | `{"paths": [...], "query": "...", "maxFiles": 0, "partial": false, "notes": [...]}` |
| `POST /v1alpha1/annotate` | `{"tool", "head": {"repo", "commit"}, "arguments": {...}, "files": [{"path", "sha256", "size"}]}` | `{"annotations": {"<path>": [{"start", "end", "kind"}]}}` |

Every plugin tool runs through the same authentication, `authorization.tools`, repository scope, timeout, and audit pipeline as core tools. The server resolves `head` before calling `/v1alpha1/pre-search`, verifies every matched file against that repository, commit, and path set, re-verifies `HEAD` after searching, and sends only SHA-256 digests and sizes (never file bytes) to `/v1alpha1/annotate`. A `400` response with `{"userError": "..."}` surfaces as a model-correctable tool error.

## Authentication

`authentication` holds exactly one of `google`, `oidc`, or `none`. `google` and `oidc` require `listen.http` and protect `/mcp` only.

### Google behind a gateway

Use `google` with a gateway that signs users in through a Google OAuth client. The gateway must request the `email` scope and forward each user's access token as a bearer token. The [Google example](../examples/google.yaml) contains a complete configuration.

For each request to `/mcp`, the server performs these checks.

1. Read the token from `Authorization: Bearer <token>`.
2. Send the token to `tokeninfoURL` in the POST form field `access_token`. The default endpoint is `https://oauth2.googleapis.com/tokeninfo`.
3. Check the token claims listed below.
4. Check that the email domain appears in `allowedDomains`.

The token must satisfy all these conditions.

- `aud` equals `clientID`.
- `email_verified` equals `"true"`.
- `exp` is in the future.
- `scope` contains `email` or `https://www.googleapis.com/auth/userinfo.email`.
- `sub` and `email` contain non-empty values.

The server caches successful verification results under the token's SHA-256 hash. Each entry expires at the earlier of `cacheTTL` and the token's `exp`. The default and maximum `cacheTTL` are both `5m`. A revoked token can therefore remain valid for up to five minutes. Concurrent requests with the same uncached token share one verification request. The server caches neither refusals nor failures.

| Condition | Status | Body |
| --- | --- | --- |
| Missing or malformed bearer header | `401` | `no bearer token` |
| Google returns `400`, or a claim check fails | `401` | `invalid token: ` followed by a reason |
| Email domain outside `allowedDomains` | `403` | `forbidden: this server admits only accounts of its allowed domains` |
| Connection failure, unexpected status, or invalid response from Google | `500` | `token verification is unavailable, try again later` |

Every `401` includes `WWW-Authenticate: Bearer resource_metadata="<publicURL>/.well-known/oauth-protected-resource", scope="email"`. Response bodies omit the token and Google's response content.

### OpenID Connect

Use `oidc` when clients send JWT access tokens from an OpenID Connect issuer. The server accepts a token only when all these checks pass.

- The signature uses RS256 or ES256 and verifies against the issuer's signing keys.
- `iss` equals `issuer`, and `aud` contains `audience`.
- `exp` is present and in the future. If `nbf` is present, it is at or before the current time.
- `sub` and `email` contain non-empty values.
- `email_verified` equals `true` or `"true"`.
- The email domain appears in `allowedDomains`, which must contain at least one domain.

The server uses `jwksURL` when configured. Otherwise, it reads `jwks_uri` from `<issuer>/.well-known/openid-configuration`. The discovery document must identify the configured issuer. The signing-key URL must use HTTPS, or HTTP on a loopback host.

The server requests keys on first use, for an unknown `kid`, or when its keys reach one hour old. It requests keys at most once per minute. If a request fails, the server continues with the keys it holds.

Accepted keys are RSA keys of at least 2048 bits or P-256 keys. A key's `use` must be `sig` or absent. Its `alg` must be `RS256`, `ES256`, or absent.

HTTP responses follow the Google authentication rules. Requests return `500` while the server has no signing keys.

### None

`none` trusts every caller and records the caller as `local`. Use it with stdio or an HTTP listener on a loopback host. Valid examples include `127.0.0.1:8080`, `[::1]:8080`, and `localhost:8080`. The configuration rejects listeners on all interfaces, such as `:8080` or `0.0.0.0:8080`.

## Repository permissions

`authorization.repositories` selects exactly one of `none` or `github`. With `google` or `oidc`, you must specify this choice. With `authentication.none`, the default is `none`. The server rejects `github` with `authentication.none` because local callers have no verified email.

`github` restricts each caller to accessible indexed repositories in the configured GitHub organizations. See the [GitHub example](../examples/github.yaml).

The server combines two sources.

1. `identity` maps the caller to a GitHub account. See [Identity sources](#identity-sources).
2. GitHub organization and collaborator data determine repository access.

The server reads GitHub at startup and every `refresh` interval. Tool calls use stored snapshots. Repository names match without regard to case. An indexed repository must also appear in GitHub's repository list.

When an organization's base permission is exactly `read`, `write`, or `admin`, every member can read its indexed repositories. Otherwise, access follows collaborators returned with `affiliation=all` and `permissions.pull: true`. An index older than the repository's GitHub creation time contributes no results until Zoekt indexes the repository again.

For Git history, the server checks the snapshot's repository ID and acquisition time against the caller's GitHub repository grant.

An organization replaces its snapshot only after all GitHub calls succeed. A `403`, `404`, redirect, or rate limit fails that refresh. The previous snapshot remains valid until `maxStale`. After that, the organization contributes no repositories. Access removals take up to `refresh` plus one refresh duration during successful refreshes. During failures, they take up to `maxStale` plus one refresh duration.

Use a GitHub App installation in each organization, or a read-only token. An App can access only the repositories available to its installation. The required App permissions for organization base permissions and repository collaborators need verification against a real installation. Expect organization administration read, organization members read, and repository administration read permissions.

A restricted organization requires at least one API call per repository per refresh. An installation typically permits about 5,000 calls per hour. Choose `refresh` to fit the repository count.

### Sign GitHub App JWTs with Cloud KMS

Import the GitHub App's RSA private key as a [Cloud KMS signing key](https://docs.cloud.google.com/kms/docs/importing-a-key). Select the `RSA_SIGN_PKCS1_*_SHA256` algorithm that matches the key size.

The server uses [Application Default Credentials](https://docs.cloud.google.com/docs/authentication/application-default-credentials) to authenticate to Cloud KMS. Grant the server's Google Cloud identity `roles/cloudkms.signer` on that key.

Under `authorization.repositories.github.app`, set `id` and `googleKMSKeyVersion`. Specify one of `privateKey` or `googleKMSKeyVersion`.

```yaml
app:
  id: 12345
  googleKMSKeyVersion: projects/example-project/locations/global/keyRings/github/cryptoKeys/app/cryptoKeyVersions/1
```

The server asks Cloud KMS to sign each JWT that it uses to get an installation token. It keeps the installation token in memory until shortly before it expires. If a signing request fails, the repository permission refresh follows the `maxStale` rule.

### Identity sources

`file` reads a YAML mapping of lowercase email addresses to numeric GitHub user IDs. See the [identity file example](../examples/github-users.yaml). The server reads the file at startup and after a cached identity expires. Changes apply within `identityTTL`.

Each GitHub user ID can appear once. Only an operator should edit the file because the mapping itself provides no proof of account ownership.

With `link`, users prove ownership of their identity-provider account and GitHub account through browser sign-in. See the [account-linking example](../examples/github-link.yaml).

1. Open `<publicURL>/link`.
2. Sign in with the configured identity provider.
3. Authorize the GitHub App.

The server reads the numeric GitHub user ID and login. It attempts to revoke the temporary GitHub token, then stores the binding. The confirmation page shows the email and GitHub login.

- Bindings use issuer and subject as their key. A reused email address inherits no binding.
- Each GitHub account can belong to one caller. To transfer it, remove the previous binding from the store.
- Linking again replaces the caller's own binding.

The identity-provider sign-in uses the separate web client `link.oidc`. Its redirect URI is `<publicURL>/link/callback/oidc`. With `google`, use a Google OAuth web client. With `oidc`, use a client of the configured issuer. The issuer must assign the same `sub` to web sign-in and bearer tokens. Per-client subjects leave the caller unlinked.

GitHub sign-in uses `link.github` and the callback URL `<publicURL>/link/callback/github`. Both sign-ins use PKCE. Link sessions remain in memory for ten minutes. Use one instance or route each browser to the same instance for the complete flow.

`link.store` stores bindings in one JSON document, including email addresses and GitHub logins. It stores no tokens. The server reads the document when an identity lookup misses the cache.

- `link.store.file` replaces a local file by rename. Use one writer and persistent storage.
- `link.store.gcs` shares one Cloud Storage object across instances. Writes require the object's generation to match the version read.

Concurrent GCS writes trigger bounded retries. If all retries fail, the link fails. The server reads the object at startup and creates it if missing. An invalid bucket or insufficient permissions stop startup.

The GCS store uses Application Default Credentials and the `devstorage.read_write` scope. To use a credentials file, set `GOOGLE_APPLICATION_CREDENTIALS`.

The object contains personal account information. Configure the bucket with these controls.

- Enforce public access prevention and uniform bucket-level access. The server sets no object ACL.
- Grant the server's Google Cloud identity `roles/storage.objectUser` on the bucket. Restrict access by other identities.
- Permit `storage.objects.get`, `storage.objects.create`, and `storage.objects.delete` for binding updates.

Choose versioning and retention policies for the deployment. Old object versions can retain removed bindings until a lifecycle rule removes them. Retention policies and object holds prevent replacements, which causes links to fail.

A caller with no repository access receives no tool results. The response explains the cause.

| Situation | Reply |
| --- | --- |
| The identity file has no entry for the caller's email. | `No GitHub account is linked to your email, so you can read no repositories. Ask the operator of this server to add your email and numeric GitHub user ID to its identity file.` |
| With `link`, the caller has not linked a GitHub account. | `No GitHub account is linked to you, so you can read no repositories. Open <publicURL>/link in a browser to link one, then try again.` |
| The identity file or the link store cannot be read, and the identity cache has no entry for the caller. | `Your GitHub account could not be looked up, so you can read no repositories for now. Try again in a few minutes.` |
| No org has a snapshot younger than `maxStale`, as during the first refresh after start. | `Repository permissions from GitHub are unavailable right now, so you can read no repositories. Try again in a few minutes.` |
| The account can read none of the indexed repositories. | `Your GitHub account can read none of the indexed repositories.` |

## Configuration

`zoekt-mcp-server serve` reads `-config`, which defaults to `/etc/zoekt-mcp-server/config.yaml`. `-log-level` selects `debug`, `info`, `warn`, or `error` for operational logs. The default is `info`. Audit logging is always active.

`zoekt-mcp-server scip-compact` compiles `.scip` or `.scip.zst` files into an immutable SQLite query store. Pass `-staging-dir` and `-out-dir` to publish versioned snapshots with `CURRENT.json`, or pass `-out` with repeatable `-repo <name>=<scip-path>` flags (and optional `-source-root`, `-hashes`, `-commit`) for a single local SQLite file.

Choose a configuration example.

- [local.yaml](../examples/local.yaml) serves stdio with local authentication.
- [local-scip.yaml](../examples/local-scip.yaml) serves stdio with local authentication and a local SCIP SQLite store.
- [google.yaml](../examples/google.yaml) serves HTTP behind a Google-authenticated gateway.
- [github.yaml](../examples/github.yaml) adds GitHub repository permissions.
- [github-link.yaml](../examples/github-link.yaml) lets callers link their GitHub accounts.

Set `version: 1`. Select exactly one variant for each configuration group.

| Group                                        | Variants                    |
| -------------------------------------------- | --------------------------- |
| `scip.source` (when `scip` is set)           | `dir` or `file`             |
| `listen`                                     | `stdio` or `http`           |
| `authentication`                             | `none`, `google`, or `oidc` |
| `authorization.repositories`                 | `none` or `github`          |
| `authorization.repositories.github.identity` | `file` or `link`            |
| `link.store`                                 | `file` or `gcs`             |

Unknown fields, multiple YAML documents, unsupported versions, and invalid values stop the server with exit code `2`. YAML errors include their line number. Validation errors include the affected configuration path.

Secret settings accept references such as `{file: /path/to/secret}` or `{env: VARIABLE}`. The server reads secrets once at startup.

| Field | Default | Rule |
| --- | --- | --- |
| `version` | Required | `1` |
| `zoekt.address` | Required | `host:port` of `zoekt-webserver`, which serves gRPC on its HTTP port. |
| `scip.source.dir.path` | Required with `dir` | Snapshot directory containing `CURRENT.json` and `snapshots/`. Missing `CURRENT.json` at startup is allowed and does not fail `/readyz`. |
| `scip.source.dir.pollInterval` | `1m` | Positive duration between `CURRENT.json` hot-reload polls. |
| `scip.source.file.path` | Required with `file` | Path to a single immutable SCIP SQLite file. |
| `scip.cacheBytes` | `33554432` (32 MiB) | Non-negative SQLite page cache cap in bytes. |
| `gitHistory.path` | Required with `gitHistory` | Read-only directory for `CURRENT.json` and bare repository snapshots. |
| `gitHistory.pollInterval` | `1m` | Time between reads of `CURRENT.json`. Set a positive duration up to `5m`. |
| `listen.stdio` |  | `{}`. Serves one client over stdin and stdout. |
| `listen.http.address` | `:8080` | `host:port` |
| `listen.http.publicURL` | Required with `google` or `oidc` | The public origin, without a path. Use HTTPS for network access. The server permits HTTP only when `listen.http.address` is a loopback address. |
| `listen.http.shutdownTimeout` | `15s` | How long requests in flight may take after `SIGINT` or `SIGTERM`. |
| `authentication.none` |  | `{}` |
| `authentication.google.clientID` | Required | The OAuth client that the gateway signs users in with. |
| `authentication.google.allowedDomains` | Required | One or more lowercase domains. |
| `authentication.google.cacheTTL` | `5m` | At most `5m`. |
| `authentication.google.tokeninfoURL` | `https://oauth2.googleapis.com/tokeninfo` | Only a test changes it. Any other value must be a URL on a loopback host. |
| `authentication.google.discoveryURL` | `https://accounts.google.com/.well-known/openid-configuration` | Read only with `identity.link`. Only a test changes it. Any other value must be a URL on a loopback host. |
| `authentication.oidc.issuer` | Required | https, or http on a loopback host. |
| `authentication.oidc.audience` | Required | The `aud` that tokens must hold. |
| `authentication.oidc.allowedDomains` | Required | One or more lowercase domains. |
| `authentication.oidc.jwksURL` | The issuer's discovered `jwks_uri` | https, or http on a loopback host. |
| `authorization.repositories.none` | Set with `authentication.none`. Required, or `github`, with `google` or `oidc`. | Every caller may read every indexed repository. |
| `authorization.repositories.github.orgs` | Required | One or more lowercase GitHub organization names. |
| `authorization.repositories.github.app.id` | Required with `app` | The GitHub App's numeric ID. |
| `authorization.repositories.github.app.privateKey` | Required when `app` has no `googleKMSKeyVersion` | A secret reference to the App's PEM private key. |
| `authorization.repositories.github.app.googleKMSKeyVersion` | Required when `app` has no `privateKey` | A Cloud KMS resource name that ends in `/cryptoKeyVersions/<number>`. |
| `authorization.repositories.github.token` | Required without `app` | A secret reference to a read-only token. Exactly one of `app` or `token`. |
| `authorization.repositories.github.apiURL` | `https://api.github.com` | https, or http on a loopback host. |
| `authorization.repositories.github.refresh` | `15m` | Between `1m` and `6h`. |
| `authorization.repositories.github.maxStale` | `1h` | At most `24h`, and at least twice `refresh`. |
| `authorization.repositories.github.identityTTL` | `10m` | At most `1h`. How long the identity cache keeps a successful GitHub account lookup. |
| `authorization.repositories.github.identity.file.path` | Required with `file` | The identity file. |
| `authorization.repositories.github.identity.link.oidc.clientID` | Required with `link` | The identity provider's web client that the link signs in with. |
| `authorization.repositories.github.identity.link.oidc.clientSecret` | Required with `link` | A secret reference to that client's secret. |
| `authorization.repositories.github.identity.link.github.clientID` | Required with `link` | The GitHub App's client ID, not its numeric ID. |
| `authorization.repositories.github.identity.link.github.clientSecret` | Required with `link` | A secret reference to the GitHub App's client secret. |
| `authorization.repositories.github.identity.link.github.webURL` | `https://github.com` | https, or http on a loopback host. The GitHub host that serves `/login/oauth/authorize`. |
| `authorization.repositories.github.identity.link.store.file.path` | Required with `file` | The store file. The server creates it with mode `0600` if it does not exist, so its directory must exist and be writable. |
| `authorization.repositories.github.identity.link.store.gcs.bucket` | Required with `gcs` | A Cloud Storage bucket name. |
| `authorization.repositories.github.identity.link.store.gcs.object` | `github-links.json` | A Cloud Storage object name. |
| `authorization.repositories.github.identity.link.store.gcs.endpoint` | `https://storage.googleapis.com` | Only a test changes it. Any other value must be a URL on a loopback host. |
| `authorization.tools.<tool>.allowedEmails` |  | Lowercase email addresses. |
| `authorization.tools.<tool>.allowedDomains` |  | Lowercase domains. |
| `plugins[].name` | Required with `plugins` | Unique identifier matching `^[a-z0-9][a-z0-9_-]{0,63}$`. |
| `plugins[].endpoint` | Required with `plugins` | Base URL using HTTPS, or HTTP on a loopback host, with no query or fragment. |
| `plugins[].tools` | Required with `plugins` | Non-empty allowlist of tool names matching `^[a-z][a-z0-9_]{0,63}$`, unique across plugins and not reserved. |

`authorization.tools` restricts individual tools by email address or domain. Entries can name core tools or tools declared in `plugins[].tools`. Each entry must list at least one `allowedEmails` or `allowedDomains` value. A caller needs a matching email or domain. A tool with no entry permits every authenticated caller.

Use `keyword_search` for text and symbol searches. The server rejects the replaced names `search_code` and `find_symbol`. Tool restrictions require `google` or `oidc` authentication. A refused call returns `access denied: you may not use <tool>`.

| Exit code | Meaning |
| --- | --- |
| `0` | Stopped by `SIGINT` or `SIGTERM`. Over HTTP, requests in flight finished first. |
| `1` | Startup, serving, or shutdown failed. Causes include unreadable credentials or identity data, a listener failure, and requests still running after `shutdownTimeout`. |
| `2` | No command or an unknown one, a bad flag or log level, or a configuration file that is missing or invalid. |

### Git history

Set `gitHistory` to enable the [Git history tools](#git-history-queries) and let `read_file` read from Git snapshots.

```yaml
gitHistory:
  path: /mnt/git-history
  pollInterval: 1m
```

The server needs Git on its `PATH`. The snapshot directory must exist at startup. It can be empty until the publisher writes `CURRENT.json`.

If a catalog reload fails, the server can use the previous catalog for up to 10 minutes from its last successful read.

## Responses

| Path | Response |
| --- | --- |
| `/mcp` | MCP over stateless Streamable HTTP. See the next table. |
| `/healthz` | `GET` answers `200` with `ok` while the process runs. |
| `/readyz` | `GET` answers `200` with `ok` while `zoekt-webserver` answers, and `503` with `zoekt is unreachable` otherwise. |
| `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp` | With `google` or `oidc`, `GET` answers `200` with the RFC 9728 metadata. With `none`, `404`. |

With `google` or `oidc`, the server checks [authentication](#authentication) before applying the responses below.

| Condition | Response |
| --- | --- |
| A loopback listener and a `Host` header that is not loopback | `403` with `Forbidden: invalid Host header` |
| A method other than `POST` | `405` with `Allow: POST` |
| A `Content-Type` other than `application/json` | `415` |
| An `Accept` that does not allow both `application/json` and `text/event-stream`, or an unsupported `MCP-Protocol-Version` | `400` |
| A body over 1 MiB | `413` |
| Notifications only | `202` |
| Otherwise | `200` with the JSON-RPC response as `text/event-stream` |

Tool errors return HTTP `200` with `isError: true`. Examples include invalid queries and calls refused by `authorization.tools`.

The server accepts up to 64 KiB of headers. Headers must arrive within 10 seconds, and the complete request must arrive within 30 seconds. Each response has a one-minute deadline.

The [Google example](../examples/google.yaml) returns this resource metadata.

```json
{
  "resource": "https://zoekt-mcp.example.com/mcp",
  "authorization_servers": ["https://accounts.google.com"],
  "scopes_supported": ["email"],
  "bearer_methods_supported": ["header"]
}
```

With `oidc`, `authorization_servers` holds `issuer`.

## Audit log and monitoring

The server writes JSON lines to stderr after parsing command-line flags. Operational logs use `"component":"server"`. Audit logs use `"component":"audit"` and `"msg":"tool call"`. Each tool call creates one audit record, including denied calls and calls with invalid arguments.

```json
{
  "time": "2026-11-28T15:31:41.833548+09:00",
  "level": "INFO",
  "msg": "tool call",
  "component": "audit",
  "call_id": "627d080d71fd93a2",
  "tool": "list_repos",
  "caller_subject": "110169484474386276334",
  "caller_email": "alice@example.com",
  "outcome": "ok",
  "duration_ms": 1,
  "results": 2,
  "repos": [
    "github.com/google/jsonschema-go",
    "github.com/modelcontextprotocol/go-sdk"
  ],
  "truncated": false
}
```

| Field | Value |
| --- | --- |
| `call_id` | Random ID for each call. The server includes it in tool errors for unexpected backend failures and timeouts. |
| `tool` | The tool name. |
| `caller_subject` | The identity provider's `sub`, or `local` with `none`. |
| `caller_email` | The verified email, or empty with `none`. |
| `outcome` | `ok` for success. `tool_error` for a caller-correctable error. `error` for an unexpected backend failure or timeout. `denied` when policy refuses the call before argument processing. |
| `duration_ms` | How long the call took. |
| `results` | The number of items shown, such as files, lines, refs, or commits. |
| `repos` | The repositories of the items shown, sorted, at most 20. |
| `truncated` | `true` when the result says that it left items out. |
| `github_user` | With `github`, the caller's numeric GitHub user ID, `unlinked` when the identity source has none, or `unknown` when the lookup failed. |
| `grants_age_s` | With `github`, the age in seconds of the oldest org snapshot younger than `maxStale`. Absent when there is none. |

Audit records omit arguments, results, and error text. They contain no queries, file paths, or file contents. Operational logs record an `error` outcome as `tool call failed`, with the same `call_id`.

The server exposes no metrics endpoint. Monitor these responses and log messages.

- `/readyz` returns `503` and logs `not ready` when Zoekt is unreachable.
- Audit records with `"outcome":"error"` indicate tool failures. Match `call_id` with `tool call failed` to find the cause.
- `Git history catalog reload failed` reports a failed read or validation of `CURRENT.json`.
- Google verification warnings include `tokeninfo request failed`, `tokeninfo answered with an unexpected status`, and `tokeninfo answer is not the expected JSON`. Uncached tokens receive `500` during verification failures.
- `OIDC signing keys not fetched` reports a key request failure. Requests receive `500` while the server has no keys.
- `github refresh failed; keeping the last snapshot until maxStale` reports refresh failures with the organization and previous snapshot age. An organization contributes no repositories after `maxStale`. Successful refreshes log `github refreshed`.
- `github identity lookup failed` reports a failure to read the identity file or link store.
- `github link failed` identifies a failed callback step with a predefined reason and an error that omits codes and tokens. Successful links log `github linked` with caller and GitHub identifiers.
- `github user token not revoked` means revocation failed. The server discards the token, but GitHub can still accept it until expiry.
- `bearer token rejected` and `caller refused` identify token and domain refusals with predefined reasons. Requests without bearer tokens produce no authentication log.
- `invalid token: issued to another OAuth client` indicates that the gateway uses an OAuth client different from `clientID`.
