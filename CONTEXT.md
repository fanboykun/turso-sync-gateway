# Context

## What this is

`turso-sync-gateway` is a single Go executable that sits in front of the Turso
sync server (`tursodb --sync-server`) and adds what that server does not have:
authentication, tenants, and a way for several clients to share one database.

Turso client SDKs talk to the gateway exactly as they would to Turso Cloud: a
remote URL plus an auth token. No client changes are needed.

## Goals

1. **Gateway for the Turso sync server**, written in Go.
2. **Multi-target executable**: one static binary each for Linux, macOS and
   Windows, on amd64 and arm64. No CGO.
3. **Config-based**: one YAML file describes an instance.
4. **Proper authentication** on every sync request.
5. **One database per tenant**, with a **join mechanism** so more clients can
   connect to the same tenant's database.
   Both for **direct clients** (apps without a backend) and **server to server**
   (an app's backend manages tenants and devices).
6. **Works behind a reverse proxy**, and several independent instances (one per
   app) can run on one machine or under one apex domain on different subdomains.
7. **Maintains the tenants' databases**: applies the app's migrations, makes daily
   backups, and restores them.

## First user

The laundry app: Android phones that work offline, with no backend. A phone turns
its shop into a tenant, pairs other phones with a 6-digit code, and each phone gets
a letter for its receipt numbers. Its own online tests pass against this gateway
(2026-12-26, tursodb 0.8.4 and 0.9.0-pre.9), with a changed gateway client. Needs
that came from it are built as general settings, not as special cases.

## Not goals for now

- Clustering several gateways over the same state.
- External JWT / OIDC login (see [decision 3](docs/decisions/0003-gateway-issued-tokens.md)).
- Deleting tenant data, and moving a tenant between upstreams.
- Per-tenant encryption keys. tursodb has one key per process.

## Vocabulary

| Term | Meaning |
| --- | --- |
| **Instance** | One running gateway for one app. It lives in one folder: programs, config, admin token, data. |
| **Upstream** | A tursodb sync server. *Managed* if the gateway runs it, *external* if you do. |
| **Tenant** | An isolated customer, workspace or user. Has exactly one database. |
| **Client** | One device or app install. Belongs to one tenant and has its own token. |
| **Role** | `owner` (sync, invite, manage clients), `member` (sync), `reader` (pull only). |
| **Invite** | An expiring, limited-use code that lets a new client join a tenant. Long, or *short*: 6 digits to type by hand. |
| **Signup** | A client creating its own tenant, without credentials. Off by default. |
| **Label** | A short name, such as a letter, that a client gets and no other client of its tenant ever had. |
| **Generation** | Which copy of a tenant's database this is. Goes up when a backup is restored. |
| **Admin** | The operator, using the CLI or the admin token. Not tied to a tenant. |

## Documentation map

- [README](README.md): quick start
- [Installation](docs/installation.md)
- [Integration guide](docs/integration.md), with a [runnable example](examples/notes)
- [Architecture](docs/architecture.md)
- [Configuration](docs/configuration.md)
- [HTTP API](docs/api.md)
- [Deployment](docs/deployment.md): reverse proxies, subdomains, several instances
- [How tursodb behaves](docs/tursodb-behaviour.md): tested facts the design rests on
- [Decisions](docs/decisions/): what was chosen and why
- [Contributing](CONTRIBUTING.md), [releasing](docs/releasing.md), [security](SECURITY.md)
