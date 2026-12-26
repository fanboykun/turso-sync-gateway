# Contributing

Bug reports, fixes and documentation are welcome. For a larger change, open an
issue first so we can agree on the approach.

Report security problems [privately](SECURITY.md), not in an issue.

## Set up

You need the Go version in `go.mod` and `make`. For the end-to-end tests you also
need a [`tursodb`](https://github.com/tursodatabase/turso/releases) executable.

```sh
make build
make test                            # vet, unit and HTTP tests, race detector
make e2e TURSODB=/path/to/tursodb    # real tursodb and SDK; Linux or macOS
```

Read [CONTEXT.md](CONTEXT.md) for the goals and vocabulary, then the
[architecture](docs/architecture.md).

## Pull requests

- Keep each one to a single change, with a test that fails without it.
- Format with `gofmt`. Update the docs if behaviour, config or the API changes.
- Avoid new dependencies, and never add one that needs CGO: every target must
  build from any machine.
- Record a choice that is hard to reverse in `docs/decisions/`, in the style of
  the ones there.

CI does not run for changes to docs and examples only. To skip **all workflows** for
any other push or pull request, put `[skip ci]` in the message of its last commit:

```sh
git commit -m "chore: rename a variable in a comment [skip ci]"
```

GitHub does this itself, so it also works for workflows added later. Use it only if
the change cannot break the build, and never on a commit you tag as a release.

By contributing, you agree that your work is published under the
[MIT License](LICENSE).

## Rules that protect tenants

Changes that weaken these need a very good reason:

- Nothing reaches tursodb before the token, tenant and role are checked.
- `internal/sqlguard` is an allowlist. When adding to it, show that the statement
  cannot touch files, other databases, or state shared by the connection.
- The gateway forwards the request it decoded and checked, never the original bytes.
- Tokens and invite codes are never logged or stored in plain text.
- Text from tursodb's 5xx errors is logged, not returned.
