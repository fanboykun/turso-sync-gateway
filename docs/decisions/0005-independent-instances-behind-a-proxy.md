# 5. One independent instance per app, behind a proxy

Status: accepted, 2026-12-26

**Decision.** Each app runs its own instance with its own config, state, data
directory, port and tokens. A front proxy maps subdomains such as
`app1-sync.example.com` to instances and usually handles TLS.

- `server.public_url` is what the gateway puts in the URLs it hands out. It is
  never derived from request headers.
- The client address header (`X-Forwarded-For` unless configured) is only
  believed when the peer is in `server.trusted_proxies`. It is used for logs and
  rate limits, never for access.
- An instance locks its state, so two processes cannot share it by mistake.

**Rejected.** One process serving several apps by hostname: one config mistake
or crash would affect every app.

**Consequences.** Tokens from one instance are meaningless to another. Running
two gateways over the same state for high availability is not supported.
