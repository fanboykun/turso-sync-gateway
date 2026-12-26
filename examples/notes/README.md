# Notes example

Two devices share one database. See [the integration guide](../../docs/integration.md).

| Way | Files | Run |
| --- | --- | --- |
| Server to server | `backend.mjs` belongs on your server, `device.mjs` in your app | `npm run demo` |
| Direct clients | `direct.mjs` is all in your app | `npm run demo:direct` |

Start a gateway that allows both, with `turso-sync-gateway` and `tursodb` in `PATH`:

```sh
export GATEWAY_ADMIN_TOKEN=$(openssl rand -hex 32)
printf 'admin: {token_env: GATEWAY_ADMIN_TOKEN}\nsignup: {enabled: true}\n' > gateway.yaml
turso-sync-gateway serve --config gateway.yaml &

npm install
npm run demo
npm run demo:direct
```
