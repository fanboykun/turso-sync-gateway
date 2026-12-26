# 6. Keep gateway state in SQLite, via a pure Go driver

Status: accepted, 2026-12-26

**Decision.** Tenants, clients and invites live in one SQLite file, using
`modernc.org/sqlite`.

**Why.** It needs no CGO, so every target cross-compiles from any machine. The
CLI can safely change state while the server is running, and changes apply on the
next request. Invite use is counted in a transaction, so a one-use code cannot be
redeemed twice.

**Rejected.** bbolt (one process at a time, which rules out the CLI while
serving); a JSON file (no safe concurrent writes); tursodb itself (beta, and a
circular dependency).
