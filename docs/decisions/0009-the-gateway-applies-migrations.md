# 9. The gateway applies the app's migrations

Status: accepted, 2026-12-26

**Context.** Without a shared schema, the first device to connect defines it, and
history cannot be replayed through sync.

**Decision.** `migrations_dir` names the app's migrations: a Drizzle folder as it
is, or numbered SQL files. The gateway applies them when it creates a database and,
for existing ones, at startup and before the first request. Each database is
migrated in one transaction. The gateway records them in Drizzle's own table, so
the app's migrator finds nothing to do.

**Consequences.**

- Deploy the gateway with the new migration before the app that needs it.
- Devices on the old app keep syncing, so migrations should only add: new tables,
  columns and indexes. The gateway does not check this.
- A database whose migration fails keeps working on its old schema. The failure is
  logged and tried again after 10 minutes. A new tenant is refused instead.
