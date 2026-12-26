# 7. Serve direct clients and app servers with the same gateway

Status: accepted, 2026-12-26

**Context.** Some apps have a backend that knows its users. Others, such as the
laundry app this gateway is first used for, have none: the phones are all there is.

**Decision.** Both ways work, also at the same time.

- *Direct.* `signup.enabled` lets a client create a tenant without credentials. It
  becomes the owner and lets others in with a 6-digit code.
- *Server to server.* The app's backend holds the admin token. It creates tenants
  and gets a token for each device in one call.

**Consequences.**

- Signup is off by default. Anyone who can reach the gateway can use it, so it is
  limited per client address and by `max_databases`.
- A 6-digit code can be guessed, so it works once, for 10 minutes, one per tenant
  at a time. Attempts are limited per address, and to 100 wrong ones in 10 minutes
  by everyone together. The price: an attacker with many addresses can block
  pairing with short codes for a while. Long codes are not affected.
- Labels (`clients.labels`) exist because devices without a backend need someone to
  hand out a short name that is unique within the tenant, for example for receipt
  numbers made offline.
