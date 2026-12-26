# Connect your app

This guide takes you from a running gateway to an app whose devices share a
database. You can try every call with `curl` first, then put it in your code.

## Requirements

- A running gateway: [install it](installation.md). To develop on your own computer,
  steps 1 to 4 are enough.
- Devices must reach it over HTTPS. Plain HTTP is only for tests on one machine.
- A Turso **sync** SDK in your app, of the same version as `tursodb` on the server:

  | SDK | Status |
  | --- | --- |
  | JavaScript for Node (`@tursodatabase/sync`) | Tested |
  | Go (`turso.tech/database/tursogo`) | Tested |
  | React Native, browser (WASM), Python, Rust, .NET | Not tested here. They use the same protocol. Browsers also need `server.cors_origins`. |

- For the `curl` examples: `curl` and `jq`.

## Step 1: Decide what a tenant is

A tenant is one database, and everyone in it can read all of it. Choose the unit
that shares data: a user for a personal app; a team, shop or workspace for a
shared one.

## Step 2: Choose a way

| | A: Server to server | B: Direct clients |
| --- | --- | --- |
| Your app has | a backend that knows its users | no backend |
| A tenant is created by | your backend | a device |
| More devices get in with | a token your backend asks for | a code from the owner's device |

One gateway can serve both. In both, **devices sync directly with the gateway**,
each with its own token.

## Step 3: Let the gateway create your tables

Point `migrations_dir` in the gateway's config at your migrations and restart it.
It applies them to every tenant. It takes a drizzle-kit folder as it is, or
[numbered SQL files](configuration.md#migrations):

```sql
-- 001_init.sql
CREATE TABLE notes (id TEXT PRIMARY KEY, text TEXT NOT NULL)
```

You can skip this at first. Then create tables from the app, always with
`IF NOT EXISTS`, because any device may be the first.

## Way A: Server to server

```
 device ──(1) sign in──► your backend ──(2) admin token──► gateway
    │                                                         ▲
    └──────────────(3) sync with its own token ───────────────┘
```

### A1. Give your backend the admin token

It is in `admin.token` in the [gateway's folder](installation.md). Keep it on the server; never put it in an app. For the examples:

```sh
GATEWAY=https://app1-sync.example.com
ADMIN=$(cat /opt/app1-gateway/admin.token)
```

### A2. Create the tenant

Do this when a user or team is created, or just before each A3. Use your own ID as
the name; it may have `a-z`, `0-9`, `-` and `_`, so a lower-case UUID works.

```sh
curl -s $GATEWAY/v1/admin/tenants -H "Authorization: Bearer $ADMIN" -d '{"name":"team-42"}' | jq
```

If it exists already, the error code is `tenant_exists`. Treat that as success.

### A3. Get a token for the device

Do this when a user signs in on a device, after you checked who they are:

```sh
DEVICE=$(curl -s $GATEWAY/v1/tenants/team-42/clients -H "Authorization: Bearer $ADMIN" -d '{"name":"Phone of Budi"}')
echo "$DEVICE" | jq
```

```json
{
  "tenant": "team-42",
  "client_id": "c_...",
  "role": "member",
  "generation": 1,
  "sync_path": "/db/team-42/1",
  "sync_url": "https://app1-sync.example.com/db/team-42/1",
  "token": "tsg_..."
}
```

Send this to the device. Store the `client_id` with the user's session in your own
database. The token cannot be read again. Use `"role": "reader"` for a device that
may only read.

### A4. Remove the device when the user signs out

```sh
curl -s -X DELETE $GATEWAY/v1/tenants/team-42/clients/$(echo "$DEVICE" | jq -r .client_id) -H "Authorization: Bearer $ADMIN" -w '%{http_code}\n'
```

It answers `204`, and the token stops working at once.

### A5. Put it in your code

These are plain HTTP calls, so any language works.
[`backend.mjs`](../examples/notes/backend.mjs) is all of the above in JavaScript.
Continue with [step 4](#step-4-sync-on-the-device).

If your **backend itself needs the data**, create a client for it as in A3 and use
a sync SDK there, like a device. The admin token cannot read data.

## Way B: Direct clients

```
 first device ──signup──► gateway          becomes the owner
 first device ──invite──► gateway          gets a code such as 482913
 other device ──join────► gateway          trades the code for its own token
```

### B1. Turn it on

Set this in `gateway.yaml` (it is there, commented out) and restart the gateway:

```yaml
signup:
  enabled: true
clients:
  sql: sync
```

`sql: sync` lets devices send only what a sync SDK sends by itself. Behind a proxy,
`server.trusted_proxies` must be set, or all devices share one limit for signups.

### B2. The first device signs up

```sh
GATEWAY=https://app1-sync.example.com
OWNER=$(curl -s $GATEWAY/v1/signup -d '{"client_name":"Owner phone"}')
echo "$OWNER" | jq
```

The answer has the same fields as in A3. The device is the tenant's `owner`. Save
the answer in the platform's secure storage: the token cannot be read again.

### B3. The owner's device shows a code

```sh
TENANT=$(echo "$OWNER" | jq -r .tenant)
TOKEN=$(echo "$OWNER" | jq -r .token)
CODE=$(curl -s $GATEWAY/v1/tenants/$TENANT/invites -H "Authorization: Bearer $TOKEN" -d '{"short":true}' | jq -r .code)
echo "$CODE"
```

It works once, for 10 minutes. A new code ends the previous one.

### B4. The other device joins

```sh
curl -s $GATEWAY/v1/join -d "{\"code\":\"$CODE\",\"client_name\":\"Second phone\"}" | jq
```

### B5. The owner manages devices

```sh
curl -s $GATEWAY/v1/tenants/$TENANT/clients -H "Authorization: Bearer $TOKEN" | jq '.clients[] | {id, name, role, me}'
```

Remove one with `DELETE /v1/tenants/{tenant}/clients/{id}`. A device leaves by
itself with `DELETE /v1/me`.

If the owner's device is lost, you as the operator make a code for a new owner, in
the gateway's folder:

```sh
./turso-sync-gateway invite create --tenant "$TENANT" --role owner --short
```

### B6. Put it in your code

[`direct.mjs`](../examples/notes/direct.mjs) is all of the above in JavaScript,
with the error handling of step 5.

## Step 4: Sync on the device

Use the `sync_url` and `token` that the device received:

```js
import { connect } from "@tursodatabase/sync";

const db = await connect({ path: "app.db", url: syncUrl, authToken: token });
await db.push(); // send local changes
await db.pull(); // receive others' changes
```

```go
db, err := turso.NewTursoSyncDb(ctx, turso.TursoSyncDbConfig{
	Path: "app.db", RemoteUrl: syncURL, AuthToken: token,
})
```

Reads and writes go to the local file, so the app works offline. Only the first
open needs a connection. Sync when the app starts, comes to the front or
reconnects, shortly after a change, and every so often.

## Step 5: Handle what can go wrong

When a push or pull fails, ask `GET /v1/me` with the device's token:

| Answer | Meaning | Do |
| --- | --- | --- |
| No answer, 5xx, or not JSON | Offline | Try again later. Keep working. |
| 401 with code `unauthorized` | This device was removed | Stop syncing and tell the user. |
| 200 with a higher `generation` | A backup was restored | Open a **new** local file with the new `sync_path`, and copy over what only the old file has. |
| 200 with the same `generation` | The data itself was refused | Log the SDK's error. |

Decide by `error.code`, never by the status alone: a proxy can send a bare 401 too.
`sync` in [`direct.mjs`](../examples/notes/direct.mjs) does exactly this. All
codes are in the [API](api.md#errors).

## Before you publish

- [ ] Rows have **random IDs**, such as UUIDs. If two offline devices insert the
      same ID, the last push silently replaces the other row. Where people need
      short numbers, start them with the device's [label](configuration.md).
- [ ] Two people editing the same row offline is acceptable: the last push wins.
- [ ] Migrations only add. Devices on an old version of the app keep syncing.
- [ ] The gateway gets a new migration *before* the app version that needs it.
- [ ] Tokens are in secure storage and never logged. The admin token is not in the app.
- [ ] Removing a device, and restoring a backup, were tried with the real app.
- [ ] The app does not use the SDK option `remoteWritesExperimental`, or
      transactions over several HTTP requests. Neither is supported.
- [ ] It is fine that every `member` can change any row of its tenant. If not, use
      separate tenants, or `reader` devices.
