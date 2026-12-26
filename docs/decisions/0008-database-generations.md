# 8. Number the generations of a tenant's database

Status: accepted, 2026-12-26

**Context.** A client that is ahead of a restored database is told "no changes"
for ever, without an error. Found by the laundry project.

**Decision.** The sync URL is `/db/{tenant}/{generation}`. Restoring a backup
creates a new database with the next generation. Requests for an older one get
`410 database_replaced`, and `GET /v1/me` gives the new address. There is no
address without a generation, because it would hide the problem.

**Consequences.** Apps must handle 410: open a fresh local copy from the new
address, and copy over what only the old one has. The replaced database stays on
disk until the operator deletes it.
