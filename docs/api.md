# HTTP API

Tokens go in `Authorization: Bearer <token>`. Bodies are JSON.

| Who | Token | Can |
| --- | --- | --- |
| Anyone | none | join with a code; sign up, if enabled |
| Client | its own | sync, read its membership, leave |
| Owner | its own | also manage the tenant's clients and invites |
| App server | the admin token | manage all tenants, but not read their data |

## Direct clients

### Sign up

`POST /v1/signup` creates a tenant with the caller as its owner. It needs
`signup.enabled`. Every field is optional:

```json
{"client_name": "Budi's phone", "label": "C", "used_labels": ["A", "C"]}
```

`label` is one the client already uses, and `used_labels` are those that no other
client may get. Both need `clients.labels`.

### Join

`POST /v1/join` with a code from an invite:

```json
{"code": "482913", "client_name": "Work laptop"}
```

### Credentials

Both answer `201`. The token is shown only here.

```json
{
  "tenant": "acme",
  "client_id": "c_...",
  "role": "member",
  "label": "B",
  "generation": 1,
  "sync_path": "/db/acme/1",
  "sync_url": "https://app1-sync.example.com/db/acme/1",
  "token": "tsg_..."
}
```

`label` needs `clients.labels`, and `sync_url` needs `server.public_url`.

### Membership

- `GET /v1/me` returns the same without the token. After a restore it has the new
  `generation` and address.
- `DELETE /v1/me` leaves the tenant. The last owner cannot leave.

## Sync

Give SDKs the `sync_url` as their remote URL. They add these paths:

| Request | Roles |
| --- | --- |
| `POST /db/{tenant}/{generation}/pull-updates` | owner, member, reader |
| `POST /db/{tenant}/{generation}/v2/pipeline` | owner, member |

## Manage a tenant

For its owners and the app server.

| Request | Effect |
| --- | --- |
| `GET /v1/tenants/{tenant}/clients` | List clients. `me` marks the one that asks. |
| `POST /v1/tenants/{tenant}/clients` | Create a client and return its credentials, without an invite. |
| `DELETE /v1/tenants/{tenant}/clients/{id}` | Remove a client at once. Only the app server can remove the last owner. |
| `GET /v1/tenants/{tenant}/invites` | List invites, without codes. |
| `POST /v1/tenants/{tenant}/invites` | Create an invite. The code is shown only here. |
| `DELETE /v1/tenants/{tenant}/invites/{id}` | Revoke an invite. Clients that already joined stay. |

Creating a client: `{"name": "Budi's phone", "role": "member"}`. `role` is optional.

Creating an invite; every field is optional:

| Field | Default | |
| --- | --- | --- |
| `role` | `member` | `owner`, `member` or `reader` |
| `short` | `false` | 6 digits. One use, at most 10 minutes, and it ends the tenant's previous short code. |
| `max_uses` | `1` | At most 1000 |
| `expires_in` | `24h`, short `10m` | At most `720h` |

The answer has the `code`, `expires_in_seconds` and the `invite`.

## App server

| Request | Effect |
| --- | --- |
| `GET /v1/admin/tenants` | List tenants. |
| `POST /v1/admin/tenants` | Create a tenant and its database. Returns it and its owner's credentials. |
| `PATCH /v1/admin/tenants/{tenant}` | `{"disabled": true}` blocks all its clients; `false` lets them back in. |
| `POST /v1/admin/backups` | Back up everything now. Returns the folder. |

Creating a tenant needs a `name`: up to 63 of `a-z`, `0-9`, `-` and `_`. Optional:
`upstream`, `client_name` for the owner, `label` and `used_labels`.

## Health

`GET /healthz` answers 200 while the gateway runs. `GET /readyz` answers 503
while any managed upstream is down; external upstreams are not checked.

## Errors

```json
{"error": {"code": "sql_not_allowed", "message": "SQL not allowed: VACUUM statement"}}
```

Decide by `code`. An answer without one did not come from the gateway, but from a
proxy or a Wi-Fi login page.

| Status | Code | Meaning for a client |
| --- | --- | --- |
| 400 | `bad_request` | |
| 401 | `unauthorized` | Unknown token, or this client was removed |
| 403 | `wrong_tenant`, `role_not_allowed`, `tenant_disabled` | |
| 403 | `invalid_invite` | Wrong, used or expired code |
| 403 | `sql_not_allowed` | |
| 404 | `not_found` | |
| 409 | `tenant_exists`, `last_owner`, `no_labels_left` | |
| 409 | `transaction_left_open` | Nothing was applied from the open transaction |
| 410 | `database_replaced` | Restored from a backup: get the new address from `/v1/me` and download again |
| 413 | `too_large` | |
| 429 | `too_many_attempts` | Wait; see `Retry-After` |
| 502 | `upstream_error` | |
| 503 | `unavailable`, `busy` | Try again shortly |
| 503 | `capacity_reached` | No room for more tenants |

SQL errors are not HTTP errors: the pipeline answers 200 with the error inside.
A 400 from tursodb itself is passed on as plain text.
