# Releasing

Versions follow [Semantic Versioning](https://semver.org). Before 1.0, a minor
version may change the config, API or state.

1. Make sure CI passes on `main`. The commit you tag must not have `[skip ci]` in
   its message: GitHub would skip the release too.
2. Tag and push:

   ```sh
   git tag -a v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

The [release workflow](../.github/workflows/release.yml) then runs the tests,
builds all six targets with `make release`, and publishes a GitHub release with
the executables, `SHA256SUMS` and generated notes. A tag containing `-`, such as
`v0.1.0-rc.1`, becomes a pre-release.

`make release` builds the same files locally into `dist/`.

If the change touches tursodb's behaviour, first update
[the tested facts](tursodb-behaviour.md) and the version in
[`ci.yml`](../.github/workflows/ci.yml). If it changes the state schema, raise
`schemaVersion` in `internal/store` and add a migration.
