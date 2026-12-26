# How the tursodb sync server behaves

Tested on 2026-12-26 against the official Linux x86-64 builds of **v0.8.4**
(stable) and **v0.9.0-pre.9**, and read from `cli/sync_server.rs` in
`tursodatabase/turso` at commit `c1021ad`. Re-check this page when upgrading
tursodb. Upstream's own docs call it a "sample server".

## Interface

- `tursodb --sync-server HOST:PORT --sync-dir DIR` serves many databases:
  - `POST /db/{name}/v2/pipeline`: JSON, runs SQL. Clients push through this.
  - `POST /db/{name}/pull-updates`: protobuf. Clients pull through this.
- Names must match `[a-z0-9_-]{1,128}`. Files live at `DIR/{name}/data*`.
- SDKs append those paths to their remote URL, so `https://host/db/{tenant}`
  works as a remote URL. They send `Authorization: Bearer <token>`.
- `--sync-dir` is in v0.8.0 and later (absent in v0.7.0). `--sync-workers` and
  `--sync-encryption-*` are in v0.9.0-pre.9 but not in v0.8.4.

- There is no `/v3/pipeline`, so the JavaScript SDK's `remoteWritesExperimental`
  option does not work (404).
- A client that is ahead of the server, for example after a restore, is told "no
  changes" for ever. See [decision 8](decisions/0008-database-generations.md).
- A database whose `data-wal` file is missing is served as empty.
- If two clients insert the same primary key, the last push wins silently.

## What the gateway has to make up for

| Observed behaviour | What the gateway does |
| --- | --- |
| No authentication. Any bearer token, or none, is accepted. | Authenticates every request; keeps managed upstreams on loopback. |
| Any valid, unknown database name creates a database. | Only tenants that exist are routed. |
| `VACUUM INTO '/any/path'` writes files **outside** the sync directory, without an experimental flag. | Statement allowlist. |
| `PRAGMA database_list` reveals server file paths. | PRAGMA allowlist. |
| All clients of a database share **one connection**. A `BEGIN` left open affects every other client's next request. | Appends a conditional `ROLLBACK` to each pipeline and reports an error if it fired. |
| v0.8.4 handles one connection at a time. An idle connection blocked all other databases for 4.5 s in the test (as long as it stayed open). | Reads the whole request before connecting, reads the whole response before relaying it, never keeps idle connections. |
| At most `--sync-max-databases` (default 256) databases open; they are never closed, and the next one gets a 503. | Refuses to create tenants beyond the limit. |
| Ignores chunked bodies (500) and query strings (404). | Always sends `Content-Length` and a clean path. |
| Aborts the process on a panic (v0.9.0-pre.9). | Restarts managed upstreams with backoff. |

## Checked and found safe

- `ATTACH` needs `--experimental-attach`, which the gateway never passes.
- `load_extension()` is disabled; `readfile`, `writefile` and the `csv` module
  are not in the released binaries.
- Only the first statement of a multi-statement string runs.
- `server_query_selector` in the pull request is not executed as SQL by v0.8.4
  or v0.9.0-pre.9. **Re-check on upgrade**: if it ever is, it would bypass the
  SQL filter.
