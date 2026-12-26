# Architecture

```
 SDK clients ──► front proxy ──► turso-sync-gateway ──► tursodb (loopback, managed)
                 (optional,       │                 └──► tursodb (external)
                  TLS, subdomain) │
                                  └── state_dir/gateway.db
                                      tenants, clients, invites
```

## Packages

| Package | Responsibility |
| --- | --- |
| `cmd/turso-sync-gateway` | CLI, startup and shutdown |
| `internal/config` | YAML config: defaults and validation |
| `internal/store` | Tenants, clients, invites, tokens, labels, instance lock |
| `internal/schema` | Loads the app's migrations |
| `internal/database` | Relays to tursodb, migrates, copies and restores database files |
| `internal/backup` | Daily backups and their retention |
| `internal/upstream` | Runs managed tursodb processes; finds external ones |
| `internal/sqlguard` | Decides which SQL is allowed |
| `internal/pipeline` | Checks and rewrites `/v2/pipeline` bodies |
| `internal/gateway` | HTTP: authentication, sync routes, API, rate limits, CORS, logs |
| `e2e` | Separate module: tests with real tursodb and the Turso Go SDK |

## A sync request

1. **Authenticate.** Hash the bearer token and find an active client. The tenant
   in the path must be that client's tenant, enabled, and the role must fit.
   Naming the tenant in the URL is deliberate: a token used with the wrong URL
   fails instead of syncing into the wrong database. The generation in the path
   must be the current one.
2. **Wait for a slot.** Each tenant has a limited number of requests in progress.
3. **Read the whole body**, up to the size limit.
4. **Pipeline only:** check every SQL statement, re-encode the request, and add
   a step that rolls back a transaction left open.
5. **Migrate** the database if that has not happened yet, and take its lock: shared
   for a pull, exclusive for a push.
6. **Forward** to `/db/{tenant ID}_{generation}/...` on the tenant's upstream, over a new
   connection, without the token.
7. **Read the whole response** (beyond 4 MiB, into a temporary file), then send
   it to the client.

Steps 3 and 7 cost some latency and temporary disk space. They keep a slow
client from holding a tursodb connection, which on v0.8 would stall every tenant.

The database name uses the tenant's random ID, not its name, so a reused tenant
name can never reach old data.

## Managed tursodb

Each managed upstream listens on a random loopback port, so instances never
collide. If it exits, it is restarted after 0.5 s, doubling to at most 30 s;
meanwhile its tenants get a 503. On shutdown the gateway finishes requests, then
interrupts tursodb and waits up to 10 s.

If the gateway itself is killed forcibly, Linux also kills tursodb. On macOS and
Windows tursodb can be left running and must be stopped by hand.

## Known limits

- Requests to one database run one at a time; that is how tursodb works.
- tursodb never closes a database, so `max_databases` is a hard limit on tenants
  per upstream. Add upstreams to grow. A database replaced by a restore counts
  too until tursodb restarts; there is room for 64 of those.
- tursodb never shrinks a database's log, so files only grow. Do not checkpoint
  them with another program while tursodb runs.
- Rate limits are kept in memory and start afresh when the gateway restarts.
- A tenant cannot be moved to another upstream, or deleted, through the gateway.
- A tursodb crash caused by one tenant briefly affects all tenants on that upstream.
