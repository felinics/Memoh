# Memoh

[Chinese (Simplified)](README_CN.md)

Memoh is a self-hosted open-source platform for identity, tenant access control, and personal in-app notifications. It targets individuals and small self-hosted teams. The single `memoh-oss` binary needs only **PostgreSQL 18** (Redis is optional) and serves browsers, the `memoh` management CLI, and machine credentials on one public listener (`:18080`). It runs in single-tenant mode by default, and you can opt into multi-tenant deployments and an internal workload RPC listener (`:19090`).

## Highlights

- **Self-hosting with flexible sign-in**: Built-in Argon2id local passwords and first-run owner setup (no SMTP or external IdP required), WebAuthn passkeys, TOTP MFA with recovery codes, Google, GitHub, and Apple OAuth, generic customer OIDC (Keycloak, Authelia, Pocket ID, Zitadel), optional host-injected Email OTP (`iam/spi.OutboundMailer`), and copyable `MANUAL_LINK` tenant invitations.
- **Static signup admission**: Two config switches (`iam.admission.open_signup`, `iam.admission.allow_tenant_invite_signup`) make the instance invite-only by default after the first owner signs up.
- **Single-tenant and multi-tenant without RLS shortcuts**: Defaults to one shared default tenant (`public.iam_instance_state`, named `Memoh` by default) with full PostgreSQL 18 `FORCE ROW LEVEL SECURITY` and least-privilege roles (zero `BYPASSRLS`). Switch to multi-tenant mode with zero data migration.
- **Zero-Redis, zero-file boot**: Boots from `MEMOH_*` environment variables (only `MEMOH_DB__DSN` and `MEMOH_SECURITY__SECRET_KEY` are required), derives sub-keys via HKDF, and falls back to in-memory rate limiting when `redis.addrs` is empty.
- **`memoh` and machine credentials**: Browser-based RFC 8628 device login, scoped personal access tokens (`mc_pat_*`), tenant API keys (`mc_tk_*`), rotation grace windows, `--output table|json`, and sysexits-style exit codes. The CLI is built on the stdlib-only `cli/clikit` toolkit.
- **Personal inbox and 4NF preferences**: Actor-scoped `FORCE RLS` personal inbox (`public.notif_inbox_items`), per-channel preference inheritance (`public.notif_preferences`), plain-text `text/template` and `server/kernel/i18n` localization, runtime overrides, and open `spi.Extension` hooks.
- **Type-safe contracts**: ConnectRPC v2 and Protobuf contracts (`memoh.*`) with deterministic local code generation for Go and TypeScript (`@memoh/api-sdk`).

## Quick start with Docker Compose

Run Memoh with two containers (`memoh-oss` and PostgreSQL 18, with no Redis, SMTP, or config file) via [`deploy/compose.yaml`](deploy/compose.yaml):

```sh
export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
export MEMOH_SECRET_KEY="$(openssl rand -hex 32)"
docker compose -f deploy/compose.yaml up -d
```

Open the frontend and complete first-run setup to create the owner account. See the [Self-hosting guide](docs/self-hosting.md) for `strict_tls`, custom domains, optional Redis, multi-tenant opt-in, and `memoh-oss reset-password`.

## Sign in with memoh

Use `memoh` for account and team management. It keeps your existing profiles in `$XDG_CONFIG_HOME/memoh/config.json`.
Put the signed bundle’s `bin` directory on your path and sign in through your browser:

```sh
memoh --server http://127.0.0.1:18080 auth login
memoh auth whoami
memoh team list --output json
```

`memoh auth login` opens the `/device` approval page and saves credentials with mode `0600`. Set `--server` or `MEMOH_SERVER` for remote instances. See [CLI sign-in with memoh](docs/authentication.md#cli-sign-in-with-memoh) for headless login, terminal prompts, and CI tokens.

To [connect this machine](docs/self-hosting.md#save-a-machine-pairing), run the installation command from **Settings → Workspaces** in your project. It saves the credential and starts your background service. Inside a [managed workspace terminal](docs/self-hosting.md#check-tools-inside-a-workspace-command), `memoh tool list` shows the commands available to the execution. It never uses your personal login.

## Quick start for local development

Prerequisites: **[mise](https://mise.jdx.dev/)** (installs pinned Go 1.27, Node.js 26, pnpm, Buf, sqlc, golangci-lint v2, Air, and govulncheck from [`mise.toml`](mise.toml)) and **Docker with Compose**.

Use a Git clone for frontend development. `mise run setup` initializes `packages/ui` at the pinned commit before installing dependencies. Source archives omit submodules.

```sh
mise install
mise run setup
mise run up
```

`mise run up` starts PostgreSQL 18 (pre-initialized with least-privilege roles), Redis 8, Mailpit (`http://127.0.0.1:18025`), RustFS S3 (`http://127.0.0.1:19000`, console `:19001`), and Mock OIDC (`http://127.0.0.1:18095/default`). It then runs migrations and idempotent dev fixtures, and launches `memoh-oss` with Air hot reload. Set `OBS=1` to include Grafana OTEL-LGTM, or `WATCH=0` to run without Air.

Useful development commands:

```sh
mise run up:all         # start local infra, seed, Air backend, and customer web portal (:3000)
mise run web            # start the customer web portal dev server (default http://localhost:3000)
mise run dev:urls       # print all local endpoints (honors .worktree.env)
mise run dev:totp       # compute live 6-digit TOTP code for admin-2 or any pasted Base32 / otpauth:// URI
mise run dev:otp        # fetch latest 6-digit Email OTP from local Mailpit (optional email filter)
mise run seed           # load deterministic dev fixtures incl. local passwords, TOTP MFA & invite link (PROFILE=rich|minimal, JSON=1)
mise run sim            # run local devsim onboarding & security scenarios
mise run gen            # regenerate Protobuf, Web SDK, sqlc & config schemas
mise run check          # run linters, drift checks, web checks, build & race-enabled tests
mise run worktree:env   # generate isolated ports in .worktree.env for parallel Git worktrees
mise run dev:down       # stop local Docker Compose containers
```

## Documentation

- **[Self-hosting guide](docs/self-hosting.md)**: 2-container Docker Compose deployment, zero-file environment boot, `private_network` vs `strict_tls`, listeners, optional Redis, single-tenant and multi-tenant modes, emergency password reset, and PostgreSQL 18 hardening.
- **[Authentication and access control](docs/authentication.md)**: `SiteService/GetSiteMeta` capabilities, local passwords and first-run setup, signup admission, `MANUAL_LINK` invitations, generic customer OIDC, passkeys, TOTP MFA, host-injected Email OTP, machine credentials, and `memoh`.
- **[Personal inbox, preferences, and localization](docs/notifications-and-inbox.md)**: Actor-scoped inbox, per-channel preference inheritance, plain-text templates, runtime overrides, and adding new locales.

## Community, agents, and security

- **[Contributing guide](CONTRIBUTING.md)**: Development workflow, testing expectations, and pull request checklist.
- **[Agent guide](AGENTS.md)**: Repository map, architectural invariants, and L0/L1/L2 `mise` verification commands.
- **[Security policy](SECURITY.md)**: Vulnerability reporting process and security posture.
