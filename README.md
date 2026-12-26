# turso-sync-gateway

An authenticating, multi-tenant gateway for the Turso sync server
(`tursodb --sync-server`), as a single executable.

- **One database per tenant**, shared by that tenant's devices.
- **Direct clients or server to server**: devices sign up and pair with a 6-digit
  code by themselves, or your backend manages them.
- **Its own token for each device**, revocable at any time.
- **Looks after the databases**: applies your migrations, backs up daily, restores.
- **Runs and supervises tursodb** for you, or connects to servers you run.
- Works with the unmodified Turso SDKs, directly or behind a reverse proxy.

> The Turso sync server is described by its own project as a sample server, and
> Turso itself is pre-1.0. Keep backups.

## How it works

```
 app + Turso SDK ──token──► gateway ──► tursodb ──► one database per tenant
```

Each device keeps a full local copy of its tenant's database and works offline.
When it syncs, the gateway checks the device's token, finds its tenant, checks the
SQL, and passes the request to that tenant's database. Devices of the same tenant
therefore see each other's changes, and no one else's.

## Get started

Everything lives in one folder that you choose. Put two programs in it:
[`turso-sync-gateway`](https://github.com/fanboykun/turso-sync-gateway/releases/latest)
and [`tursodb`](https://github.com/tursodatabase/turso/releases) (0.8.0 or later).
Then, in that folder:

```sh
./turso-sync-gateway init     # writes gateway.yaml and admin.token
./turso-sync-gateway serve
```

The [installation guide](docs/installation.md) has every step, and how to make it a
service with HTTPS.

In another terminal, create a tenant. This prints its sync URL and a token:

```sh
./turso-sync-gateway tenant create --name acme
```

Connect with any Turso sync SDK:

```ts
import { connect } from "@tursodatabase/sync";

const db = await connect({
  path: "local.db",
  url: "http://127.0.0.1:8080/db/acme/1",
  authToken: "tsg_...",
});
await db.push();
await db.pull();
```

## Let another device in

```sh
./turso-sync-gateway invite create --tenant acme --short
curl -X POST http://127.0.0.1:8080/v1/join -d '{"code":"482913","client_name":"Work laptop"}'
```

The answer has the new device's own token and sync URL. In an app, the owner's
device or your backend does this over HTTP: see the
[integration guide](docs/integration.md).

## Documentation

| I want to | Read |
| --- | --- |
| Install it as a service, step by step | [Installation](docs/installation.md) |
| Connect my app, step by step | [Integration guide](docs/integration.md), [example](examples/notes) |
| See every setting | [Configuration](docs/configuration.md) |
| Call the API | [HTTP API](docs/api.md) |
| Run several apps behind a proxy | [Deployment](docs/deployment.md) |
| Understand the design | [Context](CONTEXT.md), [architecture](docs/architecture.md), [decisions](docs/decisions/), [tursodb behaviour](docs/tursodb-behaviour.md) |
| Contribute or release | [Contributing](CONTRIBUTING.md), [releasing](docs/releasing.md) |
| Report a vulnerability | [Security](SECURITY.md) |

## License

[MIT](LICENSE). tursodb is a separate program with its own license.
