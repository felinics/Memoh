# @memohai/config

Small TOML loader used by Vite/Electron development tooling.

This package intentionally models only the config fields needed by frontend dev
servers:

- `[web].host`
- `[web].port`
- `[server].addr`
- `[agent_gateway].server_addr`

The Go server remains the source of truth for backend configuration schema.
