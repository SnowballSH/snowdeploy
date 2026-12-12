# snowdeploy

A small, merge-first deployment layer for Podman Quadlet services managed by a
rootless `systemd --user` instance on a single host.

`snowdeployd` watches a Git repository of service manifests and a container
registry. One click — or one CLI call — turns "deploy this digest" into a pull
request, a merge behind that repository's own required checks, a rendered
Quadlet unit, a restart, a health probe, and an append-only receipt. A probe
that fails rolls the service back automatically and opens a revert pull
request, so the repository keeps describing what is actually running.

`snowdeploy` is the CLI. Its `validate` subcommand needs no daemon and no
credential, so a configuration repository's own CI can run it.

## Why it is shaped this way

- **Merge-first.** The host only ever applies merged state. Nothing reaches a
  service that has not passed the configuration repository's required checks.
- **Least privilege.** The daemon runs as an unprivileged user and owns only
  that user's services. It cannot reach root, the reverse proxy, the firewall,
  the VPN, the backups, or the secret store.
- **No standing credential.** The GitHub App key is read from disk per
  operation and never cached; installation tokens are minted per operation and
  never persisted. If the key is unavailable — for example because a secret
  store is sealed — deploys fail closed with a clear error while the daemon
  keeps serving reads and running services are untouched.
- **Nothing is pushed.** Outcomes surface in the UI, the CLI, the journal, and
  Prometheus metrics. There is no alert transport to configure or to page you.

## Install

Download the `linux/amd64` binaries and `SHA256SUMS` from a
[release](https://github.com/SnowballSH/snowdeploy/releases), verify them, and
install `snowdeployd` where a `systemd --user` unit can run it. Building from
source needs only Go — the web UI is committed pre-built and embedded.

```bash
sha256sum --check SHA256SUMS
```

## Configuration

Every site-specific value lives in one YAML file; the binary carries none of
them. `example.config.yaml` is the annotated reference, and the loader rejects
unknown keys so a typo can never silently disable a setting.

| Key | Meaning |
| --- | --- |
| `listen` | API and SSE address. Must be loopback. Default `127.0.0.1:8092`. |
| `metrics_listen` | Prometheus address. Must be loopback, and differ from `listen`. Default `127.0.0.1:9105`. |
| `repo_url`, `repo_branch` | The configuration repository and the branch that is the source of truth. |
| `manifest_dir`, `template_dir` | Where manifests and Quadlet templates live in that repository. |
| `cache_dir` | Local mirror of the merged branch. Reset hard on every sync. |
| `unit_dir` | Where rendered `.container` units are written for this user's systemd. |
| `journal_path` | The SQLite deploy record. Back this up. |
| `github_app_id`, `github_install_id` | The App installation allowed to author manifest pull requests. |
| `github_key_file` | The App private key. Read per operation, never cached. |
| `github_owner`, `github_repo` | The repository the App may write to. |
| `cli_token_hash_file` | SHA-256 hashes of accepted CLI tokens, one per line, each optionally followed by a label used as the journalled actor, and then by an optional `scope=<action>[,<action>]` field limiting the token to those actions. Absent means no CLI access; a file that is present but does not parse is a fatal configuration error. |
| `poll_interval` | How often the registry is asked for new digests. |
| `drift_interval` | How often running containers are compared to merged manifests. |
| `check_poll_interval` | How often a pull request's checks are polled. |
| `probe_interval` | How often a health probe retries within its deadline. |
| `volume_prefixes` | Host path prefixes a manifest's volumes may use. Empty disables the check. |
| `env_file_prefixes` | Host path prefixes a manifest's env files may use. Empty disables the check. |

## Manifests

One file per service, named for the service:

```yaml
name: web
description: Acme web frontend      # optional; defaults to the name
image:
  repository: registry.example.com/acme/web
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000abc
template: web.container.tmpl
port: 8080
network: acme
env:
  MODE: production
env_files:
  - /etc/acme/web.env
volumes:
  - acme-data.volume:/data          # a named Quadlet volume, or…
  - /srv/acme/web:/data:Z           # …a host path under `volume_prefixes`
health:
  url: http://127.0.0.1:8080/healthz
  timeout: 45s
```

Templates are ordinary `text/template` files rendered from these fields into a
Quadlet `.container` unit.

## API

All JSON, all under `/api/v1`, all on the loopback listener.

| Method | Path | Result |
| --- | --- | --- |
| `GET` | `/api/v1/services` | Every service with its running, merged, and latest-available digests, drift flag, and last receipt. |
| `POST` | `/api/v1/services/{name}/deploy` | `{"digest": "sha256:…"}` → `{"journalId": N}`, `202`. |
| `POST` | `/api/v1/services/{name}/rollback` | `{"digest": "sha256:…"}` (optional) → `{"journalId": N}`, `202`. |
| `POST` | `/api/v1/services/{name}/converge` | No body. Re-applies the merged manifest without moving the pin → `{"journalId": N}`, `202`. |
| `GET` | `/api/v1/services/{name}/history?n=20` | Newest-first receipts. |
| `GET` | `/api/v1/events` | Server-sent `state` events for every transition. |
| `GET` | `/healthz` | `200`, no identity required. |
| `GET` | `/metrics` | Prometheus, on the **metrics** listener only. |

Authentication is either `Authorization: Bearer <token>`, checked against the
hashes in `cli_token_hash_file`, or an identity asserted by the authenticating
proxy in front of the daemon. Neither is `401`, and a request that carries a
bearer is judged by it alone. The authenticated identity is recorded as the
actor on every receipt.

The proxy path is closed unless `proxy_secret_file` and `proxy_allowed_users`
are both configured. It then needs exactly one `X-Snowdeploy-Proxy-Secret`
header matching the file and exactly one `Remote-User` header naming a listed
user; anything else is `401`, logged with the reason and never the values. The
secret is what proves a request came through the proxy: the daemon only binds
loopback, but every process and container sharing the host's network can reach
loopback and set `Remote-User`. The proxy must overwrite both headers, never
append, and must be the only holder of the secret besides the daemon, which
reads it once at start-up. With Caddy in front:

```
reverse_proxy 127.0.0.1:8092 {
	header_up X-Snowdeploy-Proxy-Secret {file./etc/caddy/secrets/deploy-proxy-secret}
}
```

A browser's state-changing request must come from the daemon's own origin. A
`POST` whose `Sec-Fetch-Site` is anything but `same-origin` or `none` — or,
from a browser too old to send that header, whose `Origin` does not match the
request's `Host` — is `403` before authentication is even consulted, so a page
on a sibling subdomain cannot spend the operator's proxy session. A request
with neither header, which is what the CLI and any scripted bearer caller
send, is not a browser's and is unaffected. The proxy must therefore pass
`Host` through unchanged, which Caddy's `reverse_proxy` does by default.

A hash line may end in `scope=converge`, or any comma-separated set of
`deploy`, `rollback` and `converge`, in which case the token may take only
those actions and any other is `403`. The label is everything between the hash
and that field, so a label may contain spaces. A line with no `scope=` field is
unscoped and may take every action, which is what every existing operator token
is.

The scope grammar fails closed, because a scope field misread as part of a
label would leave the token unscoped. Any field that begins with `scope` in any
case must be the line's last field and must be exactly
`scope=<action>[,<action>]` naming known actions — `Scope=converge`,
`scope:converge`, `scope = converge`, `scope=converge farm` and
`scope=deploy,restart` are all configuration errors, not labels. The daemon
refuses to start on a token hash file that does not parse; because the file is
re-read on every request, one that stops parsing later refuses every bearer
token with `401` and logs the reason once, while the `Remote-User` path keeps
working. `scope=` with no action names is well formed and authorizes nothing.

The three `POST` routes refuse a browser request from any other origin with
`403` before identity is considered, using Go's `http.CrossOriginProtection`:
a `Sec-Fetch-Site` other than `same-origin` or `none` is refused, and without
that header an `Origin` whose host differs from the request's `Host` is
refused. `same-site` is refused too, because the proxy's session cookie
travels with requests from sibling subdomains. The CLI and other tooling send
neither header and are unaffected. The proxy must therefore pass the original
`Host` through, which Caddy's `reverse_proxy` does by default.
A browser that sends no `Sec-Fetch-Site` (Safari before 16.4, for one) is
judged by `Origin` alone, and behind `Referrer-Policy: no-referrer` it sends
`Origin: null` even on the UI's own POSTs, so its Deploy, Rollback and
Converge buttons answer `403`; use a current browser or the CLI.

The listener must stay on loopback, and the daemon refuses to start on any
other address. Loopback narrows who can connect; the shared secret, not the
address, is what lets a `Remote-User` in.

## CLI

```
snowdeploy status
snowdeploy deploy   <service> [--digest sha256:…]
snowdeploy rollback <service> [--to sha256:…]
snowdeploy converge <service>
snowdeploy history  <service> [-n 20]
snowdeploy validate <dir> [--volume-prefixes p1,p2] [--env-file-prefixes p1,p2]
```

`--server` and `--token-file` (or `SNOWDEPLOY_SERVER` and
`SNOWDEPLOY_TOKEN_FILE`) point it at a daemon. `deploy`, `rollback`, and
`converge` follow the event stream and exit non-zero unless the service ends
healthy, so they work in a script.

`converge` exists for the manifest change a deploy cannot carry: an env,
volume, or template edit that merged without moving the image digest. It
re-renders and re-applies the manifest as main has it — no pull request, since
the change already went through review — and, unlike a deploy, it has no
automatic rollback: the previously rendered unit is recorded nowhere, so a
failed probe leaves the run `failed` with instructions rather than silently
restoring anything. The web UI offers the same action as **Converge** on each
service's page, behind a confirmation that says so.

## Security model

- **Digest pins only.** A tag in a manifest is rejected. So is a repository
  with an embedded digest, or a digest that is not `sha256:` plus 64 hex
  characters.
- **Loopback publishes only.** A rendered unit publishing anywhere but
  `127.0.0.1:` or `[::1]:` is refused, as is `Network=host`, which would
  defeat the rule.
- **No privilege escalation.** `AddCapability`, `Privileged`, `AddDevice`, and
  `SecurityLabelDisable` are refused, as are the equivalent escapes through
  `PodmanArgs`.
- **Manifest values cannot inject unit lines.** A manifest string carrying a
  control character (a line break included) or ending in a backslash is
  refused, and `name` is limited to `[a-z0-9-]` and must equal the manifest's
  file name. A value therefore stays the value of the one line its template
  wrote it into.
- **The rendered unit is checked too.** The deny rules above run on the
  rendered text, continuation lines joined, before it is written; a rejected
  render never touches the unit directory. This catches a careless template,
  not a hostile one: templates are trusted and reviewed like code, and may
  set anything the deny rules do not name.
- **Confined host paths.** Volumes and env files must resolve under the
  configured prefixes. A Quadlet named volume (`name.volume`) is exempt: it
  resolves to a podman volume and cannot name a host path.
- **Immutable receipts.** A finished journal entry can never be rewritten.

## Development

```bash
go test -race ./...
golangci-lint run
cd web && npm ci && npm test && npm run build
```

`web/dist` is committed, so `go build` alone produces a working daemon. CI
fails if a web source change was not rebuilt.

## License

MIT — see [LICENSE](LICENSE).
