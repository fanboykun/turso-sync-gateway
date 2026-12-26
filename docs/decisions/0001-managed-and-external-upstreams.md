# 1. Support managed and external upstreams

Status: accepted, 2026-12-26

**Decision.** By default the gateway starts, health-checks and restarts tursodb
itself on a random loopback port. Config can instead list tursodb servers that
are run separately. Both can be mixed, and each tenant is pinned to one upstream.

**Why.** Managed mode makes a single-machine install one command and guarantees
the unauthenticated server is not exposed. External mode fits containers and
separate database hosts.

**Rejected.** Managed only (awkward in containers); external only (every user
would have to secure and supervise tursodb themselves).

**Consequences.** Several managed upstreams act as shards, which also gets past
v0.8.4 handling one request at a time. External upstreams must be firewalled by
the operator. Any local user on the gateway's machine can reach a managed
upstream's loopback port, so do not run it on a machine shared with untrusted users.
