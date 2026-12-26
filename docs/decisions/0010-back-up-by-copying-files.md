# 10. Back up by copying the database files

Status: accepted, 2026-12-26

**Decision.** Once a day the gateway copies each database's files to a `.tar.gz`,
while it holds that database's write lock. It also copies its own state.

**Why.** tursodb writes only while it handles a request, and every request goes
through the gateway, so under the lock the files do not change. `VACUUM INTO` is
not used, because tursodb serves a database that is missing its log as empty.

**Consequences.** The gateway must see the files: always so for managed upstreams,
and for external ones only with `data_dir`. Nothing else may write to tursodb.
A push to a tenant waits while that tenant is copied.
