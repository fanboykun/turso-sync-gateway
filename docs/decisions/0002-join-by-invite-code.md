# 2. Clients join a tenant with an invite code

Status: accepted, 2026-12-26

**Decision.** A tenant owner (or admin) creates an invite with a role, an expiry
and a maximum number of uses. A new client exchanges the code at `POST /v1/join`
for its own token.

**Why.** Each client gets its own credential, so one lost device can be revoked
without touching the others, and no long-lived secret is passed around.

**Rejected.** Owner approval of each join (extra step; can be added later as an
invite option); admin-only assignment (no self-service).

**Consequences.** A leaked code works until it expires, is used up or is revoked,
so defaults are one use and 24 hours. Codes are stored hashed, shown once, and
all failures look the same to the caller.
