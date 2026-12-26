# 11. One folder per instance, chosen by the user

Status: accepted, 2026-12-26

**Decision.** The user picks a folder. It holds the executables, the config, the
admin token and all data. `init` fills in the config and token, and `service-file`
prints a systemd or launchd file for that folder, run by the folder's owner.

**Why.** There is one place to look at, back up, move or delete, and it is the same
on a laptop and a server. A second app is a second folder.

**Rejected.** The usual Linux layout with files in `/usr/local/bin`, `/etc` and
`/var/lib` and a user of its own: more steps, all of them needing root, and other
paths on each system. A command that installs the service itself: people should be
able to read what they install as root.

**Consequences.**

- The config next to the executable is used before one in the current folder.
- Each instance has its own copy of the programs, so apps are upgraded one by one.
- The service runs as the folder's owner, who can also change the executable. The
  service file limits what it can write to. On a shared machine, use a separate user.
