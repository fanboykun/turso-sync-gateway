# 4. Filter client SQL with an allowlist

Status: accepted, 2026-12-26

**Context.** A client could run `VACUUM INTO '<path>'` and write into another
tenant's storage (see [tursodb behaviour](../tursodb-behaviour.md)).

**Decision.** Tenants share a tursodb process, and the gateway checks every
statement in a pipeline request:

- Only known statement types pass. `ATTACH`, `DETACH`, `VACUUM`, `CREATE VIRTUAL
  TABLE` and anything unrecognised are refused.
- Only listed PRAGMAs pass, and only `user_version` and `application_id` may be
  assigned (the sync engine sets both).
- The request is decoded strictly and **re-encoded** before it is forwarded, so
  tursodb parses exactly what was checked. Forwarding the original bytes would
  let duplicate or oddly-cased JSON keys hide a statement.

The choice made was to "filter dangerous SQL"; an allowlist rather than a
blocklist is the implementation, so new tursodb features are refused by default.

**Two levels** (added 2026-12-26). `clients.sql: safe`, the default, is the list
above. `clients.sql: sync` accepts only what a sync client sends by itself:
inserts, updates and deletes, and additive schema changes. It suits gateways whose
clients are end-user devices, where even `DROP TABLE` should be out of reach.

**Rejected.** A process per tenant (more memory, sandboxing differs per OS);
trusting clients.

**Consequences.** A bug in tursodb itself can still cross tenants or crash the
shared process. A legitimate new statement type needs a gateway change.
