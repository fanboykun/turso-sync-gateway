# 3. The gateway issues its own opaque tokens

Status: accepted, 2026-12-26

**Decision.** Tokens are 256-bit random strings. Only their SHA-256 hash is
stored. Every request looks the token up, with no cache.

**Why.** Revocation takes effect on the next request and no other service is
needed. A fast hash is enough because the tokens are random, not passwords.

**Rejected for now.** External JWTs, or both at once: more configuration and
attack surface in the first version. Authentication sits behind one function, so
JWT can be added later.

**Consequences.** Tokens do not expire on their own; they last until revoked. A
lost token cannot be recovered, only replaced.
