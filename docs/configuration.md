# Configuration

One YAML file per instance. `turso-sync-gateway init` writes one to start from. The
gateway uses the `gateway.yaml` next to its executable, else the one in the current
folder, or the one named with `--config`.
Unknown settings are errors. Relative paths are relative to the config file.
Validate with `turso-sync-gateway check-config`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `server.listen` | `127.0.0.1:8080` | Address to listen on. |
| `server.public_url` | none | URL clients use, e.g. `https://app1-sync.example.com`. Used in the sync URLs the gateway hands out. May include a path if the proxy strips it. |
| `server.tls.cert_file`, `key_file` | none | Serve HTTPS directly. Read at startup. |
| `server.trusted_proxies` | none | CIDR ranges of proxies whose client address header is believed. Used for logs and rate limits. Set it if a proxy is in front and `signup` or short codes are used, or all clients share one limit. |
| `server.client_ip_header` | `X-Forwarded-For` | Where those proxies put the client's address, e.g. `CF-Connecting-IP` for Cloudflare Tunnel. |
| `server.cors_origins` | none | Origins for browser clients, or `"*"`. |
| `admin.token_env` | none | Environment variable with the admin token. |
| `admin.token_file` | none | File with the admin token. Use one of the two. |
| `signup.enabled` | `false` | Lets anyone create a tenant with `POST /v1/signup`, for apps without a backend. |
| `signup.per_hour` | `5` | Signups per client address. |
| `clients.sql` | `safe` | `safe`: any SQL that stays within the tenant's database. `sync`: only what a sync client sends by itself. |
| `clients.labels` | none | Labels for clients, e.g. `[A, B, C]`. Each is used once per tenant, so the list also limits its clients. |
| `migrations_dir` | none | The app's migrations, applied to every database. See below. |
| `backup.dir` | none | Turns on daily backups to this folder. |
| `backup.at` | `03:00` | Time of day. |
| `backup.timezone` | `UTC` | For example `Asia/Jakarta`. |
| `backup.keep_days` | `14` | Older days are deleted after a complete backup. |
| `state_dir` | `data` | State, and managed databases unless `data_dir` is set. |
| `limits.max_request_bytes` | `67108864` | Largest push (64 MiB). |
| `limits.max_requests_per_tenant` | `16` | Requests in progress per tenant; more wait up to 30 s. |
| `limits.upstream_timeout` | `2m` | Longest a request to tursodb may take. |
| `log.level` | `info` | `debug`, `info`, `warn`, `error`. `debug` includes tursodb's own output, which can quote client SQL. |
| `log.format` | `text` | `text` or `json`. |
| `default_upstream` | the first | Where new tenants go. |
| `upstreams` | one managed, `local` | See below. |

Without an admin token the admin API is off and the CLI still works. The token
must have at least 32 characters, for example from `openssl rand -hex 32`.

## Upstreams

Each has a `name` and either `managed` or `url`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `name` | required | Stored with each tenant. Do not rename it once used. |
| `max_databases` | `256` | Most tenants. For an external server, match its `--sync-max-databases`. |
| `data_dir` | managed: `<state_dir>/upstreams/<name>` | Where databases are stored. For an external server on this machine, its `--sync-dir`; needed only for backups. |
| `managed.binary` | next to the gateway, then `PATH` | The tursodb executable. |
| `managed.workers` | tursodb's default | `--sync-workers`. Needs tursodb 0.9. |
| `url` | none | An external server started with `--sync-dir`. |

```yaml
upstreams:
  - name: local
    managed: {}
  - name: big
    max_databases: 1000
    url: http://10.0.0.5:8080
default_upstream: local
```

An external tursodb accepts anyone who can reach it. Allow only the gateway to
connect. Encryption headers from clients are passed on, so an external server
started with `--sync-encryption-*` (tursodb 0.9) can be used; the gateway has no
settings for encryption on managed servers.

## Migrations

`migrations_dir` is one of:

- A folder made by **drizzle-kit** for SQLite, as it is.
- A folder of files named `001_init.sql`, `002_add_notes.sql` and so on. Separate
  statements with a line `--> statement-breakpoint`, because each statement is
  sent on its own.

They are applied to new databases at once and to existing ones when the gateway
starts, each database in one transaction. Never change a file that was applied;
add another. Make only additive changes: devices on the old app keep syncing, and
renames, table rebuilds and dropped columns can break them.

## Example: an app without a backend

```yaml
server:
  listen: 127.0.0.1:8088
  public_url: https://sync.example.com
  trusted_proxies: [127.0.0.0/8]
  client_ip_header: CF-Connecting-IP
signup:
  enabled: true
clients:
  sql: sync
  labels: [A, B, C, D, E, F, G, H, I, J, K, L, M, N, O, P, Q, R, S, T, U, V, W, X, Y, Z]
migrations_dir: migrations
backup:
  dir: backups
  timezone: Asia/Jakarta
```
