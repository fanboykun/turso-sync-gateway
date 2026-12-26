# Deployment

## Several apps on subdomains of one domain

Run one gateway per app, each in [its own folder](installation.md) with its own port
and address:

```sh
/opt/app1-gateway/turso-sync-gateway init --listen 127.0.0.1:8081 --public-url https://app1-sync.example.com
/opt/app2-gateway/turso-sync-gateway init --listen 127.0.0.1:8082 --public-url https://app2-sync.example.com
```

Nothing is shared, and tokens from one do not work on the other. Starting a second
gateway on the same folder is refused.

Route each hostname to its port. Caddy, which also obtains certificates:

```
app1-sync.example.com {
	reverse_proxy 127.0.0.1:8081
}
app2-sync.example.com {
	reverse_proxy 127.0.0.1:8082
}
```

nginx, one `server` block per app:

```nginx
server {
    listen 443 ssl;
    server_name app1-sync.example.com;
    ssl_certificate     /etc/ssl/example.com.crt;
    ssl_certificate_key /etc/ssl/example.com.key;

    client_max_body_size 64m;   # at least limits.max_request_bytes
    proxy_read_timeout   150s;  # longer than limits.upstream_timeout

    location / {
        proxy_pass http://127.0.0.1:8081;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    }
}
```

Cloudflare Tunnel needs no open port. Point it at `http://127.0.0.1:8081` and set
`client_ip_header: CF-Connecting-IP`. Cloudflare limits the size of a request (100
MB on its smaller plans), so have the app push in parts with the SDK's
`pushOperationsThreshold`.

## Any other proxy or API gateway

- Pass the `Authorization` header and the path through unchanged. To serve under
  a path such as `/sync`, strip that prefix and include it in `public_url`.
- Allow request bodies as large as `limits.max_request_bytes`, and waits longer
  than `limits.upstream_timeout`. The first byte of a large pull arrives only
  after tursodb has finished.
- Do not cache.
- Pass on the client's address in a header, and set `trusted_proxies`. Rate limits
  for signup and short codes depend on it.
- If the proxy handles CORS, leave `server.cors_origins` empty, and the reverse.

## Checklist

- Use HTTPS, at the proxy or with `server.tls`. The gateway warns when it serves
  plain HTTP beyond the local machine.
- Do not run it as root. On a machine that others use too, give it
  [its own user](installation.md#a-separate-user-for-the-service): the folder holds
  the admin token and all tenants' data.
- Do not share the machine with untrusted local users: tursodb's loopback port
  has no authentication.
- **Copy the `backups` folder to another machine**. On the same
  disk it does not survive a broken disk. It holds all tenants' data.
- Leave room in the temporary directory (`TMPDIR`) for large pulls.
- Run it [as a service](installation.md#step-5-make-it-a-service). `SIGTERM` stops it cleanly.

## Backups and restores

With `backup.dir` set, each day gets a folder with one `.tar.gz` per database and
`gateway.db`, the gateway's own state. `POST /v1/admin/backups` makes one now.

**One tenant.** The gateway can keep running:

```sh
./turso-sync-gateway tenant restore --name acme --file backups/2026-01-31/<database>.tar.gz
```

The backup becomes a new database and the old one stays on disk. Devices get
`database_replaced` and must download the database again; see the
[integration guide](integration.md#step-5-handle-what-can-go-wrong).

**Everything, on a new machine.** Put `gateway.db` in `state_dir` before the first
start. Then run `tenant restore` for every tenant, *before* devices connect. Do
not unpack the files under their old name instead: devices that are ahead of the
backup would then miss changes without any error.

## A new app version with a migration

Update the folder in `migrations_dir` and restart the gateway **before** you
publish the app. Look for `database not migrated` in the log.
