# Self-hosting guide

This guide shows you how to deploy standalone `memoh-oss` for yourself or a small team. It covers a 2-container Docker Compose setup and a hardened production deployment with separate PostgreSQL 18 roles, Redis 8, and strict TLS.

## Minimal 2-container Docker Compose deployment

By default, `memoh-oss` runs in single-tenant mode and exposes only port `:18080`. It includes Argon2id local password login, a first-run web setup flow, and an in-memory rate limiter. You do not need Redis, an SMTP server, or an external identity provider to start.

The 2-container Compose stack in [`deploy/compose.yaml`](../deploy/compose.yaml) runs only `memoh-oss` and `postgres:18-alpine`. On first database initialization, [`deploy/postgres/init-roles.sh`](../deploy/postgres/init-roles.sh) creates the least-privilege `NOSUPERUSER NOBYPASSRLS` roles (`role_migrator`, `role_app_tenant`, `role_worker`, `role_admin_ro`, `role_admin_rw`, and `role_system_ro`) so `memoh-oss` never connects as the PostgreSQL superuser and `FORCE ROW LEVEL SECURITY` stays active out of the box. It boots from environment variables, needs no YAML config file, and mounts a persistent `memoh_data` volume at `/var/lib/memoh` so local avatar uploads work out of the box without S3.

Follow these steps to start a 2-container instance:

1. Generate random credentials for PostgreSQL (`POSTGRES_PASSWORD`) and the master secret (`MEMOH_SECRET_KEY`):

   ```sh
   export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
   export MEMOH_SECRET_KEY="$(openssl rand -hex 32)"
   ```

   Docker Compose uses `POSTGRES_PASSWORD` for PostgreSQL bootstrap and defaults the passwords of `role_migrator`, `role_app_tenant`, and `role_worker` (which you can override independently via `MEMOH_DB_MIGRATOR_PASSWORD`, `MEMOH_DB_APP_PASSWORD`, and `MEMOH_DB_WORKER_PASSWORD`), and wires `MEMOH_SECRET_KEY` into `MEMOH_SECURITY__SECRET_KEY`. Because [`deploy/compose.yaml`](../deploy/compose.yaml) interpolates these password variables directly into PostgreSQL URI DSNs, use URL-safe values (such as hex from `openssl rand -hex 24`) and avoid unencoded URI-reserved characters (`@`, `:`, `/`, `?`, `#`, `%`, `+`).

2. Start PostgreSQL 18 and `memoh-oss`:

   ```sh
   docker compose -f deploy/compose.yaml up -d
   ```

3. Open your frontend URL (or API port `:18080`). On the first visit, `SiteService/GetSiteMeta` reports `needs_initial_setup: true`. Complete the setup flow to create the first `OWNER` account and default tenant (named `Memoh` by default).

4. Optionally, sign in from a terminal with the `memoh` CLI. See [CLI sign-in with memoh](authentication.md#cli-sign-in-with-memoh).

### Required environment settings

When you start `memoh-oss` without a YAML file, it overlays `MEMOH_*` environment variables onto its built-in defaults. Only two runtime settings are required:

| Setting | Environment variable | Purpose |
| --- | --- | --- |
| PostgreSQL DSN | `MEMOH_DB__DSN` | Connection string for PostgreSQL 18. When you omit `migrator.dsn` or `worker_db.dsn`, `memoh-oss` falls back to `db.dsn` automatically. |
| Master secret key | `MEMOH_SECURITY__SECRET_KEY` | High-entropy secret of at least 32 bytes. `memoh-oss` derives omitted internal sub-keys (such as `iam.totp_encryption_key`) with Go 1.27 `crypto/hkdf` and SHA-256. |

For Docker, home-lab, or LAN deployments, [`deploy/compose.yaml`](../deploy/compose.yaml) sets `MEMOH_ENV=production` and `MEMOH_SECURITY__TRANSPORT_MODE=private_network`. For YAML-based setups, see the commented production template at [`deploy/configs/oss.selfhost.example.yaml`](../deploy/configs/oss.selfhost.example.yaml) and the local 6-role development config at [`deploy/configs/oss.yaml`](../deploy/configs/oss.yaml).

## Built-in container healthcheck probe

The official `memoh-oss` image uses `gcr.io/distroless/static-debian13:nonroot` (UID `65532`) and contains no shell, `curl`, or `wget`. Use the built-in `-healthcheck` flag so container orchestrators can probe readiness directly.

When you run `memoh-oss -healthcheck`, the binary sends an HTTP `GET` request to `/readyz` with a 2-second timeout. It does not follow redirects, open database pools, or run full configuration validation. The command exits `0` only on HTTP `200 OK`, and exits `1` with an error on stderr for any other status or connection failure.

The `/readyz` endpoint checks active pools (`db`, plus `redis`, `worker_db`, and `agent_worker_db` when configured) under a 2-second deadline. It returns `503 Service Unavailable` immediately when shutdown draining begins. Use `/healthz` or `/livez` for liveness probes.

`memoh-oss -healthcheck` resolves the probe target URL in this order:

1. The explicit `-healthcheck-url` flag value (`http://` or `https://`).
2. The `MEMOH_PUBLIC_HTTP__ADDR` environment variable, converted to `http://host:port/readyz`.
3. The `public_http.addr` value inside the YAML file passed to `-config`.
4. The default listener address `:18080` (`http://127.0.0.1:18080/readyz`).

Empty, wildcard (`*`, `0.0.0.0`, `[::]`), and `localhost` bind hosts normalize to `127.0.0.1`.

The container image defines a default Docker `HEALTHCHECK` in `Dockerfile`:

```dockerfile
HEALTHCHECK --interval=30s --timeout=3s --start-period=15s --retries=3 \
  CMD ["/usr/local/bin/memoh-oss", "-healthcheck"]
```

To configure the same probe in Docker Compose, add a `healthcheck` block to the `memoh-oss` service:

```yaml
healthcheck:
  test: ["CMD", "/usr/local/bin/memoh-oss", "-healthcheck"]
  interval: 30s
  timeout: 3s
  start_period: 15s
  retries: 3
```

If you change `public_http.addr` only inside a YAML file (without setting `MEMOH_PUBLIC_HTTP__ADDR`), pass `-config` or `-healthcheck-url` to the probe command:

```sh
/usr/local/bin/memoh-oss -healthcheck -config /etc/memoh/oss.yaml
/usr/local/bin/memoh-oss -healthcheck -healthcheck-url http://127.0.0.1:28080/readyz
```

In Kubernetes, prefer native `httpGet` probes against `/readyz` (readiness) and `/healthz` (liveness) on port `18080`. Use an `exec` probe with `["/usr/local/bin/memoh-oss", "-healthcheck"]` only when HTTP probes cannot reach the pod directly.

## Listeners and deployment architecture

`memoh-oss` runs HTTP ConnectRPC servers and River background workers inside one binary. It has one public listener and one optional internal listener:

| Default port | Config switch | Default in `memoh-oss` | Exposure and purpose |
| --- | --- | --- | --- |
| `:18080` | `public_http` | Enabled | Browser, CLI, and machine-credential ConnectRPC APIs (`memoh.{iam,notifications,site}.v1.*`), server-sent events, OAuth and OIDC callbacks, and `/healthz`, `/livez`, and `/readyz` probes. |
| `:19090` | `internal_rpc.enabled` | Disabled (`false`) | Opt-in cluster-internal H2C service-to-service RPC (`memoh.iam.authz.v1.AuthzService/ResolveAccess`) authenticated with `X-Memoh-Internal-Token`. |

**Warning:** Never expose `:19090` to the public internet. Keep it on a private network that only trusted workloads can reach.

When `internal_rpc.enabled` is `false`, `memoh-oss` does not bind `:19090` and does not require `internal_rpc.shared_secret`. When you enable it, set `internal_rpc.shared_secret` (or `MEMOH_INTERNAL_RPC__SHARED_SECRET_FILE`). Startup rejects a missing or weak secret outside development.

## Tenancy mode, transport security, and optional Redis

You can start with single-tenant private-network defaults and opt into multi-tenant mode, strict TLS, and Redis later without migrating your database.

### Single-tenant default and multi-tenant opt-in

Review how tenancy and signup admission settings interact:

- Single-tenant mode (`iam.tenancy.mode: single_tenant`) is the default. `memoh-oss` creates one shared default tenant, recorded in `public.iam_instance_state`, with display name `Memoh` (`iam.tenancy.single_tenant.default_tenant_name`) and slug `default` (`default_tenant_slug`). The customer UI and `memoh team` CLI present tenants as teams.
- Authenticated requests in single-tenant mode may omit `X-Memoh-Tenant-ID`. The server resolves requests to `default_tenant_id` under full PostgreSQL 18 `FORCE ROW LEVEL SECURITY` and membership checks, and rejects any foreign `tenant_id` with `PermissionDenied`.
- Multi-tenant mutation RPCs (`CreateTenant`, `ScheduleTenantDeletion`, `RestoreTenant`, and `LeaveTenant`) return `iam.single_tenant_mode` while single-tenant mode is active.
- After first-run owner setup, signups are invite-only by default (`iam.admission.open_signup: false`, `iam.admission.allow_tenant_invite_signup: true`). Owners issue copyable `MANUAL_LINK` invitations when no outbound mailer is wired. Set `open_signup: true` to add new signups to the default tenant as `MEMBER`.
- Admission switches are static configuration. To change them, edit the YAML file or `MEMOH_IAM__ADMISSION__*` environment variables and restart `memoh-oss`. See [Signup admission](authentication.md#signup-admission).
- Switch to `iam.tenancy.mode: multi_tenant` (or `MEMOH_IAM__TENANCY__MODE=multi_tenant`) at any time with zero data migration, because `default_tenant_id` is already a standard `public.iam_tenants` row. Setting `max_tenants_per_user > 0` is valid only in `multi_tenant` mode.

### Transport security modes

`security.transport_mode` separates transport TLS enforcement from the `env` label:

| Mode | Intended topology | Behavior outside dev (`env: production`) |
| --- | --- | --- |
| `private_network` | Docker Compose, LAN, NAS, home-lab, or private VPC HTTP | Allows `http://` base URLs, non-TLS internal PostgreSQL and Redis links, and plain-HTTP cookies on loopback, private, and local hosts. Public FQDNs behind a reverse proxy keep `Secure` and `__Host-` cookies. Weak `dev-*` secrets are still rejected and public gRPC reflection stays disabled. |
| `strict_tls` | Internet-facing production behind HTTPS | Requires `https://` base URLs, non-loopback hosts, PostgreSQL TLS (`sslmode=require`, `verify-ca`, or `verify-full`), Redis TLS, and `Secure` `__Host-memoh_sid` cookies. |

### Optional Redis fallback

Redis is optional for single-node self-hosted deployments. Leave `redis.addrs` empty to run without Redis. `memoh-oss` wires `MemoryRateLimiter` and an in-memory OAuth link store automatically, and logs `redis_mode=in_memory_fallback` at startup.

Configure Redis 8 (`redis.addrs`) when you run multiple replicas or want shared rate-limit counters and negative credential caches. Select the deployment topology explicitly with `redis.mode`:

- `standalone` (default): connects to a single Redis/Valkey node or transparent proxy without issuing `CLUSTER SLOTS` (requires a single address).
- `cluster`: enables native cluster slot discovery and `MOVED`/`ASK` redirects, supporting both single discovery/configuration endpoints (such as AWS ElastiCache Cluster/Serverless, GCP Memorystore Cluster, and Azure Managed Redis OSS Cluster) and multi-seed address lists (requires `redis.db: 0`).
- `sentinel`: follows the primary via Sentinel endpoints (requires `redis.master_name`; configure `redis.sentinel_username` and `redis.sentinel_password` independently when Sentinel authentication or ACLs are enabled).

### Avatar storage and CDN delivery

`iam.avatar_storage` selects the avatar storage driver through `driver`:

| Driver | Default use case | Behavior |
| --- | --- | --- |
| `none` | Go binary default when omitted | Disables avatar uploads (`SiteCapabilities.features` omits `iam.avatar_upload`, read RPCs omit `avatar_url`, and upload or delete RPCs return `iam.avatar_upload_disabled`). |
| `local` | Default in `deploy/compose.yaml`, `deploy/configs/oss.selfhost.example.yaml`, and `deploy/configs/oss.yaml` | Stores sanitized WebP avatars under `iam.avatar_storage.local.dir` using atomic `os.Root` writes and empty parent-directory cleanup. Use `local` only on single-node deployments where API and workers share one filesystem. |
| `s3` | Multi-replica or split API and worker deployments | Stores avatars in a dedicated S3-compatible bucket (`iam.avatar_storage.s3.*`) on AWS S3, Cloudflare R2, MinIO, or RustFS. |

The official container image pre-creates `/var/lib/memoh/avatars` owned by UID and GID `65532` so fresh Docker volumes mounted at `/var/lib/memoh` work with the nonroot distroless user. Startup fails fast if `iam.avatar_storage` mixes settings from different drivers, omits required driver fields, sets invalid limits (`max_upload_bytes < 2 MiB` or disallowing `image/webp`), or uses plain HTTP or weak dev credentials under `strict_tls`.

When using `driver: s3`, grant the bucket credentials `s3:ListBucket`, `s3:GetObject`, `s3:PutObject`, and `s3:DeleteObject` so missing keys return `404 NoSuchKey` instead of `403 AccessDenied`. In split API and worker deployments, configure the same `s3` block on both processes so durable `iam.avatar.delete` jobs and `PurgeExpiredTenant` delete old objects reliably. Active avatars and crash-window orphans share the `users/` and `tenants/` prefixes, so do not configure blind bucket TTL expiration rules on the avatar bucket. If you switch `deploy/compose.yaml` from `local` to `s3` or `none`, remove `MEMOH_IAM__AVATAR_STORAGE__LOCAL__DIR` because cross-driver fields fail startup validation.

Avatar serving supports two delivery modes:

- **Direct CDN origin (set `iam.avatar_storage.public_base_url`)**: Read RPCs emit `<public_base_url>/<object_key>` directly, and the API disables the `/auth/v1/avatars/*` proxy route (`404` with `Cache-Control: no-store`). Uploads stamp `Content-Type: image/webp`, `Cache-Control: public, max-age=31536000, immutable`, and `Content-Disposition: inline` onto S3-compatible objects. Use a dedicated cookie-less domain (such as `https://avatars.example.com`) and configure your CDN (for example Cloudflare R2 Custom Domain with `r2.dev` disabled, or AWS CloudFront Origin Access Control with S3 Block Public Access enabled and `s3:GetObject` only) to add `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'; sandbox`, and `Cross-Origin-Resource-Policy: cross-origin` while keeping error-caching TTL low (`0–5 s`).
- **API origin proxy (omit `iam.avatar_storage.public_base_url`)**: Read RPCs emit `<iam.public_base_url>/auth/v1/avatars/<object_key>`, served by unauthenticated `GET` and `HEAD /auth/v1/avatars/{kind}/{id}/{file}`. The endpoint skips cookie session lookups, omits `Set-Cookie`, `Vary: Origin`, and credentialed CORS headers, supports `If-None-Match` (`304 Not Modified`), sends `Cache-Control: public, max-age=31536000, immutable` and the full security headers on `200` and `304`, and sends `Cache-Control: no-store` on all error responses (`404`, `503`, `401`). When placing a CDN or reverse proxy (Cloudflare, CloudFront, Nginx, or Caddy) in front of the API, add a cache rule for `/auth/v1/avatars/*` that ignores or strips incoming `Cookie` headers so signed-in browsers share one cache entry.

When avatar storage is enabled:

- Every uploaded avatar is capped at `2 MiB` and sniffed by magic bytes to allow only PNG, JPEG, GIF, and WebP (rejecting SVG, HTML, XML, and PDF payloads).
- Every image is bounds-checked before decoding (`<= 4096x4096`, `<= 16,777,216` pixels, and `<= 64 MiB` estimated pixel footprint, counted three times for animated WebP). The sanitizer reads EXIF Orientation (`1..8`) from JPEG APP1 and WebP EXIF chunks (falling back to normal orientation if malformed). Exact `256x256` square inputs copy pixels directly without resampling, while other sizes are center-cropped to a square and resized to `256x256`. All outputs are re-encoded as metadata-free static WebP (lossy quality `90` or lossless, whichever is smaller). Multi-frame GIF and WebP uploads keep only the first frame.
- Avatars are stored under random versioned object keys (`users/<user_id>/<uuidv7>.webp` and `tenants/<tenant_id>/<uuidv7>.webp`). Replacing an avatar schedules a `10 min` delayed `iam.avatar.delete` job inside the committing transaction instead of deleting the previous object synchronously. The old key stays readable across that grace window to prevent `404` flashes in concurrent sessions. Explicit avatar deletion, account erasure (`DeleteMyAccount`), expired tenant purges (`PurgeExpiredTenant`), and commit-failure rollbacks delete objects immediately.
- During new-account OIDC, Google One Tap, or GitHub signup, `memoh-oss` performs best-effort HTTPS-only avatar ingestion through an SSRF-hardened client (`5 s` timeout, `2 MiB` cap, up to 3 HTTPS redirects with `Referer` stripped, private and loopback addresses blocked, and signed query strings redacted from errors and telemetry). Third-party avatar URLs are never persisted in PostgreSQL, and fetch or sanitization errors never block signup.
- In `multi_tenant` mode, initial personal team creation (`CREATE_PERSONAL`) writes an independent copy of the ingested avatar under `tenants/<tenant_id>/<uuidv7>.webp`. Single-tenant `BOOTSTRAP_INSTANCE` and manual `CreateTenant` calls never copy a user's avatar.

## Configuration loading and YAML reference

`memoh-oss` loads configuration in four layers, where later layers override earlier ones:

1. Built-in defaults (`env: production`, `security.transport_mode: private_network`, `iam.tenancy.mode: single_tenant`, `iam.admission.open_signup: false`, `iam.admission.allow_tenant_invite_signup: true`, `iam.local_password.enabled: true`, `internal_rpc.enabled: false`, empty `redis.addrs`).
2. Optional YAML file passed with `-config`.
3. `MEMOH_*` environment variables, using double underscores (`__`) to separate nested keys.
4. `MEMOH_*_FILE` environment variables pointing to mounted secret files.

`-config` defaults to an empty string for zero-file environment boot. If you pass an explicit `-config` path that does not exist, `memoh-oss` fails immediately instead of ignoring the missing file.

**Warning:** In Kubernetes, set `enableServiceLinks: false` on your pod spec. Configuration decoding rejects unknown `MEMOH_*` keys. A Service named `memoh` or `memoh-*` in the same namespace injects `MEMOH_*_SERVICE_HOST` and `MEMOH_*_PORT` variables that fail startup.

The following example from [`deploy/configs/oss.selfhost.example.yaml`](../deploy/configs/oss.selfhost.example.yaml) shows a minimal production YAML file:

```yaml
env: production

security:
  # Inject secret_key (>= 32 bytes) via MEMOH_SECURITY__SECRET_KEY or MEMOH_SECURITY__SECRET_KEY_FILE.
  transport_mode: private_network # private_network | strict_tls

db:
  # Inject credentials via MEMOH_DB__DSN or MEMOH_DB__DSN_FILE.
  dsn: "postgres://memoh:your_strong_password@postgres:5432/memoh?sslmode=disable"
  max_conns: 28

iam:
  public_base_url: "http://localhost:18080"
  frontend_base_url: "http://localhost:3000"
  tenancy:
    mode: single_tenant # single_tenant | multi_tenant
  admission:
    open_signup: false
    allow_tenant_invite_signup: true
  local_password:
    enabled: true
  avatar_storage:
    driver: local
    local:
      dir: "/var/lib/memoh/avatars"
```

`memoh-oss` runs 24 shared River worker slots by default. Enabling Redis alone does not start the embedded agent worker or require changing `db.max_conns: 28`.

To enable the embedded worker and watchdog, set `agent_worker.enabled: true` and configure `redis.addrs`. They use the first configured DSN in this order: `agent_worker_db.dsn`, `worker_db.dsn`, `db.dsn`.

Use `role_worker` for a dedicated worker pool. The watchdog checks each claimed session within its tenant in PostgreSQL.

The watchdog finds interrupted turns only through the Redis recovery index. If you lose that index, the watchdog cannot rediscover those turns from PostgreSQL. Committed conversation history remains available.

The isolated `agentcore_jobs` worker adds `agent_worker.wakeup_workers` slots (default `16`). Startup also checks pool capacity:

- A shared `db` pool needs `db.max_conns >= ceil(total_workers * 0.6) + 8` outside development. At default concurrency, set at least `23` without the agent worker or `32` with it.
- A separate `worker_db` needs `worker_db.max_conns >= ceil(platform_workers * 0.6)`. Set at least `15` for 24 platform slots or `24` if all 40 worker slots share this pool.
- A dedicated `agent_worker_db` needs `agent_worker_db.max_conns >= ceil(wakeup_workers * 0.6)`. Set at least `10` for 16 wakeup slots.

### Check worker settings before upgrading

Review YAML, environment variables and file overrides on every replica. Invalid settings also block recovery commands and development seeding, even when the embedded worker is disabled.

- Keep `worker.schema` and `worker.periodic_schema` out of `agentcore_jobs`, even with periodic scheduling disabled. Correcting these settings does not move existing jobs.
- Set 1 to 8 total attempts per new wakeup job, including the first attempt. Existing jobs keep their original limits.
- Omit `agent_worker.wakeup_max_attempts` to inherit a positive `llm_requests.wakeup_max_attempts`. A missing or zero `llm_requests.wakeup_max_attempts` leaves the limit unset. If neither key sets a limit, new jobs get 5 attempts.
- When `agent_worker.enabled` is `true`, positive values on both keys must match. Remove an explicit worker value of `5` from older configs to inherit a different limit. When `agent_worker.enabled` is `false`, both keys may hold different valid positive values, while invalid values still fail validation.

## Emergency password recovery

**Warning:** Never pass a password as a command-line argument. Arguments appear in `ps aux` output and shell history. Always pipe the password through `-password-stdin`.

An operator with host or container access can reset any local user password with `memoh-oss reset-password`. The command uses the same `-config` and `MEMOH_*` settings as the server and revokes all active sessions for that user atomically.

To reset a password on a host binary, prompt silently and pipe the password to stdin:

```sh
read -r -s -p "New password: " NEW_PW && printf '\n'
printf '%s\n' "$NEW_PW" | memoh-oss reset-password -email admin@example.com -password-stdin
unset NEW_PW
```

To reset a password inside the 2-container Docker Compose stack, run the subcommand with `exec -T`:

```sh
read -r -s -p "New password: " NEW_PW && printf '\n'
printf '%s\n' "$NEW_PW" | docker compose -f deploy/compose.yaml exec -T memoh-oss \
  memoh-oss reset-password -email admin@example.com -password-stdin
unset NEW_PW
```

## Local development Docker Compose stack

For local development, [`deploy/dev/compose.yaml`](../deploy/dev/compose.yaml) provides PostgreSQL 18 with pre-initialized least-privilege roles, Redis 8, Mailpit, RustFS S3, Mock OIDC (Dex), and an optional Grafana OTEL-LGTM profile.

Install the pinned toolchain and start the local stack with hot reload:

```sh
mise install
mise run up
```

To start only container dependencies, run `mise run dev` (or `mise run dev:obs` to include Grafana OTEL-LGTM). Run `mise run dev:urls` to print active endpoints.

The local development stack exposes these default endpoints:

| Service | Default endpoint | Notes |
| --- | --- | --- |
| PostgreSQL 18 | `127.0.0.1:15432` | Least-privilege roles pre-initialized via `deploy/dev/postgres/init-roles.sql`. |
| Redis 8 | `127.0.0.1:16379` | Used for rate limiting and negative credential cache testing. |
| Mailpit | SMTP `127.0.0.1:11025`, UI `http://127.0.0.1:18025` | Local mail catcher for extension testing. |
| RustFS S3 | API `http://127.0.0.1:19000`, Console `http://127.0.0.1:19001` | Auto-creates buckets listed in `DEV_S3_BUCKETS` (defaults to `memoh-avatars`) at startup. |
| Mock OIDC (Dex) | `http://127.0.0.1:18095/default` | Includes the pre-configured `memoh-customer-dev` customer OIDC client. |
| Grafana OTEL-LGTM | UI `http://127.0.0.1:13000`, OTLP gRPC `:14317`, HTTP `:14318` | Enabled by the `obs` profile (`mise run dev:obs` or `OBS=1 mise run up`). |

When working across parallel Git worktrees, run `mise run worktree:env` to generate deterministic, non-overlapping port overrides in `.worktree.env`.

## Connect a user machine

Workspace access lets a user machine connect outbound to your `memoh-oss` instance over WebSocket using `memohd`.

### Enable workspace access

Workspace access is off by default. On a single `memoh-oss` instance, register the owner first.

Set `workspace.enabled_tenant_ids` in the server YAML to a list containing the active tenant ID returned at sign-in, then restart the server. Use the full `tnt_` ID, not the name or slug. Unlisted tenants stay disabled.

To disconnect a machine, revoke its credential while the tenant is still enabled. Removing a tenant from `workspace.enabled_tenant_ids` does not revoke credentials or stop running commands.

### Register and run memohd

The daemon connects to the public listener over WebSocket. Use HTTPS except for a loopback test.

1. Use the customer `WorkspaceService` to create a workspace or select an existing ID with `ListWorkspaces`.
   The list returns only registrations you can access, including offline machines. `workspace:read` permits discovery, not command execution.
2. With `workspace:manage`, call `IssueWorkspaceCredential` for the selected workspace ID. Store the one-time token in a secret manager.
   Pass the token to the daemon through `MEMOHD_TOKEN`, never as a command argument. A machine credential cannot list workspaces.
3. Build `memohd` from the matching source release. Set `MEMOHD_SERVER`, `MEMOHD_WORKSPACE`, and `MEMOHD_STATE_DIR` for the service account.
   Use a private state directory outside the project. Keep it across restarts and never share it between machines.

```sh
go build -o ./memohd ./daemon/memohd
./memohd --workdir "$PROJECT_DIR"
```

Set `PROJECT_DIR` to an absolute directory on the machine. `--workdir` alone does not enable file access.

To allow project file operations, add `--file-root "$PROJECT_DIR"`. Keep the daemon profile and state directory outside this tree. **The file root is not a sandbox.** Commands run with the service account's operating system permissions.

Check `GetWorkspace` for connectivity and capabilities. With `workspace:execute`, run a short command and inspect its result using the returned process reference. Set output limits and retention to match available disk space. Run `./memohd --help` to list all supported flags.

Process references use the `security.workspace_process_ref` keyring (derived automatically from `security.secret_key` when omitted). When rotating explicit keys, assign a new `key_id` and keep the old key in `previous_keys` while existing process references remain needed. Removing a key makes those references unreadable even if the server still stores the results, without stopping running processes.

### Access model and lifecycle

**Personal workspaces cannot be shared.** Every new registration defaults to personal ownership. Only the signed-in owner with active membership in that tenant can see, use, or manage it. Neither tenant owners nor administrators can access another member's personal workspace.

Leaving a team, being removed, or deleting an account revokes the member's personal machine credentials and removes the member's team grants. Rejoining does not restore them. The service requests termination for unfinished processes, though an offline machine may keep running. Team credentials and recorded results are unaffected.

Select tenant ownership explicitly when creating a team machine. The tenant owner and administrators keep team-wide access by default. A signed-in user with both `workspace:team` and `workspace:manage` can grant individual members access to a single team machine with `SetWorkspaceAccess`. For example, grant a member `write_execute` on one machine and `read` on another. Other team machines stay hidden unless the member already has team-wide access. Individual grants never allow changing credentials or sharing access. Use `none` to deny access and `inherit` to restore the role default.

Pass a user ID from the same tenant. Choose `read` for project files. Grant file modifications with `write`, process access with `execute`, or both with `write_execute`. All three levels include reading files. Execution includes process control and saved output. Commands can still modify files without file-service write access, and removing a grant does not stop a running process.

**Only the tenant owner can restrict a team administrator.** An explicit grant replaces the administrator's default access on that machine, including management. Explicit grants never restrict the tenant owner.

A tenant API key or personal access token needs `workspace:team` alongside the required action scope. The portal requires both when selecting workspace permissions. Neither inherits individual grants or manages machine credentials. Personal tokens respect the holder's current team limits. Tenant keys respect the limits of the user who issued or rotated the key, so removing or demoting the issuer can interrupt workspace automation.

**Manage the registration separately from the connection.** Only a signed-in personal owner or a team manager can change a registration. A file or process grant is not enough. An offline machine is not a disabled registration.

| Operation | Effect |
| --- | --- |
| Rename | Changes the display name without interrupting work. |
| Disable | Keeps the registration visible to authorized users but blocks use, credential issuance, and new grants. Existing grants can still be revoked. Valid credentials and connections remain usable by the daemon, and running commands can still change files and report results. Revoke the credential separately to request termination. |
| Enable | Restores use under the remaining grants. Open a new handle and reuse valid credentials; revoked credentials stay revoked. Previously confirmed results remain available until retention expires. |
| Delete | Hides the registration, revokes access, and removes grants. The ID cannot be enabled again. Deletion does not erase files on the machine or purge historical records. |

### Troubleshooting

| Observation | Action |
| --- | --- |
| Registered but offline | Check the server URL, workspace ID, and WebSocket support. Offline commands are not queued. |
| Startup reply missing | Check the original process reference or the command's side effects. Do not automatically start the command again. |
| Output missing | Query the process result separately. A missing output file does not change the exit status. |
| Result still pending | Check connectivity and delivery diagnostics. Stop the daemon before running `memohd quarantine list --state-dir "$MEMOHD_STATE_DIR"`. |
| Access revoked | Verify the machine locally. Revocation does not prove the process stopped. Issue a new credential before reconnecting. |

## Production hardening with separate PostgreSQL 18 roles

For multi-tenant or high-assurance production deployments, split database access into dedicated PostgreSQL 18 roles as shown in [`deploy/dev/postgres/init-roles.sql`](../deploy/dev/postgres/init-roles.sql). Every runtime role is `NOSUPERUSER NOBYPASSRLS`, and tenant tables enforce `ENABLE` and `FORCE ROW LEVEL SECURITY`. `memoh-oss` uses three login roles and one scoped read-only role:

| Role | Config block | Purpose |
| --- | --- | --- |
| `role_migrator` | `migrator.dsn` | Schema DDL owner that runs Goose and River migrations on startup or in a dedicated init job. |
| `role_app_tenant` | `db.dsn` | Public API connection pool constrained by transaction-local `app.tenant_id` and `app.actor_id` RLS policies. |
| `role_worker` | `worker_db.dsn` and optional `agent_worker_db.dsn` | Background River workers and tenant-scoped session recovery. |
| `role_system_ro` | Granted `INHERIT FALSE` to `role_worker` (`NOLOGIN`) | Scoped `SET LOCAL ROLE role_system_ro` inside `READ ONLY` transactions for cross-tenant background scans and event consumers. Excludes `password_hash`. |

Assign a unique random password to each login role and enforce `sslmode=verify-full` (or your managed PostgreSQL CA policy).

Configure `worker_db.dsn` with `role_worker` to remove records of workspace processes that finished more than 30 days ago.
With only `db.dsn`, the server skips this cross-tenant cleanup and keeps completed records.

### Multi-tenant production YAML reference

This example configures multi-tenant mode, `strict_tls`, Redis 8, separate PostgreSQL roles, and the optional internal listener:

```yaml
env: production
cell_id: "" # optional in standalone self-hosted deployments

security:
  transport_mode: strict_tls

telemetry:
  service_name: memoh-oss
  log_level: info
  log_format: json

public_http:
  addr: ":18080"
internal_rpc:
  enabled: true
  http:
    addr: ":19090"
  shared_secret: "" # inject via MEMOH_INTERNAL_RPC__SHARED_SECRET_FILE

edge:
  trusted_origins:
    - "https://app.example.com"
  trusted_proxy_cidrs:
    - "10.0.0.0/8"

db:
  dsn: "postgres://role_app_tenant@db.internal:5432/memoh?sslmode=verify-full"
  max_conns: 40
worker_db:
  dsn: "postgres://role_worker@db.internal:5432/memoh?sslmode=verify-full"
  max_conns: 24
migrator:
  dsn: "postgres://role_migrator@db.internal:5432/memoh?sslmode=verify-full"

redis:
  addrs:
    - "redis.internal:6379"
  tls_enabled: true
  key_prefix: "memoh:"

i18n:
  default_locale: "en-US"
  supported_locales: ["en-US", "zh-CN"]

iam:
  public_base_url: "https://api.example.com"
  frontend_base_url: "https://app.example.com"
  tenancy:
    mode: multi_tenant
  admission:
    open_signup: true
    allow_tenant_invite_signup: true
  local_password:
    enabled: false # set false when using OIDC, social OAuth, or host-injected OutboundMailer
  session_cookie_name: "__Host-memoh_sid"
  session_idle_ttl_hours: 168
  session_max_ttl_hours: 720
  webauthn:
    rp_id: "example.com"
    rp_display_name: "Memoh"
    rp_origins: ["https://app.example.com"]
  # Optional dedicated S3-compatible bucket for user and team avatars (omitting or driver: none disables avatar upload):
  # avatar_storage:
  #   driver: s3
  #   public_base_url: "https://avatars.example.com" # optional external CDN origin (disables /auth/v1/avatars/* proxy)
  #   s3:
  #     endpoint: "https://s3.us-east-1.amazonaws.com"
  #     bucket: "memoh-avatars"
  #     region: "us-east-1"
  #     access_key_id: "" # inject via MEMOH_IAM__AVATAR_STORAGE__S3__ACCESS_KEY_ID_FILE
  #     secret_access_key: "" # inject via MEMOH_IAM__AVATAR_STORAGE__S3__SECRET_ACCESS_KEY_FILE
  # Provision individual keys via *_FILE for independent rotation,
  # or set MEMOH_SECURITY__SECRET_KEY_FILE for HKDF derivation.

notifications:
  default_page_size: 50 # default: 50
  max_page_size: 200 # default: 200
  app_name: "Memoh"
  # Optional runtime overrides for plain-text inbox templates and i18n JSON bundles:
  # templates_override_dir: "/etc/memoh/inbox-overrides"
  # locale_override_dir: "/etc/memoh/locales"
```

### Secret injection with mounted files

Inject secrets with `MEMOH_*_FILE` environment variables pointing to mounted secret files (such as Kubernetes Secrets or Docker Secrets) instead of storing plaintext credentials in YAML:

| Environment variable | Purpose |
| --- | --- |
| `MEMOH_SECURITY__SECRET_KEY_FILE` | Master secret of at least 32 bytes for HKDF sub-key derivation. |
| `MEMOH_DB__DSN_FILE` | Primary PostgreSQL DSN. Set `MEMOH_WORKER_DB__DSN_FILE` and `MEMOH_MIGRATOR__DSN_FILE` when separating roles. |
| `MEMOH_IAM__TOTP_ENCRYPTION_KEY_FILE` | Optional 32+ byte override when rotating TOTP encryption keys independently of `security.secret_key`. |
| `MEMOH_IAM__OTP_PEPPER_FILE` | Optional override when a host `OutboundMailer` enables Email OTP and you rotate the pepper independently. |
| `MEMOH_INTERNAL_RPC__SHARED_SECRET_FILE` | Shared secret required when `internal_rpc.enabled` is `true`. |

## TLS, post-quantum key exchange, and shutdown behavior

`memoh-oss` enforces fail-closed security defaults outside development (`dev`, `development`, `local`, and `test`):

- Startup fails if any `dev-*` placeholder secret remains configured, even in `private_network` mode. In `strict_tls` mode, startup also rejects `http://` URLs and non-TLS database or Redis links.
- Both `diagnostics.pprof_enabled` (bound to loopback `diagnostics.pprof_addr`, default `127.0.0.1:6060`) and per-listener `grpc_reflection_enabled` stay disabled by default. Public gRPC reflection is rejected outside dev.
- Built with Go 1.27, TLS 1.3 connections prioritize `X25519MLKEM768` hybrid post-quantum key exchange with compatible peers. They also negotiate `X25519`, `CurveP256`, and `CurveP384` with standard reverse proxies (Envoy, Nginx, Caddy).
- On `SIGTERM` or `SIGINT`, `/readyz` returns `503` immediately. Drain hooks release open-ended session observations. The platform River worker drains (`worker.drain_timeout`, default `15s`) in parallel with HTTP. HTTP listeners wait `drain_delay` (default `3s`) for load balancers to stop routing, then shut down within `shutdown_timeout` (default `20s`). Background collectors stop next, and Redis and PostgreSQL pools close last.
- If `agent_worker.enabled` is `true`, the watchdog and isolated AgentCore worker share `agent_worker.drain_timeout` (default `15s`). The watchdog stops first. The worker then stops intake and lets active turns finish, reserving `agent_worker.turn_handoff_timeout` for lease release and wakeup dispatch. The reserve defaults to the smaller of `5s` and the drain timeout. An explicit value must be positive and no larger than the drain timeout. It does not change normal recovery timeouts.
- Check `agent_worker_drained` for the final result. `handed_off` confirms wakeup dispatch, not completion of the next turn. On `failed` or `timeout`, check the lease, pending input and wakeup queue. Lease expiration alone does not guarantee another wakeup.

## Backup, point-in-time recovery, and failed migrations

PostgreSQL 18 holds all authoritative state (`public.*` tables `iam_*`, `notif_*`, `agent_*`, `llm_*`, `sys_*`, `river_*`, `goose_db_version`, plus `agentcore_jobs.river_*`). When avatar storage is enabled, back up either the local `memoh_data` volume (`iam.avatar_storage.local.dir`) or each configured S3 bucket as well. Redis stores only ephemeral rate limits, control intents, and ceremony state.

**Warning:** Never restore a Redis snapshot after rolling back PostgreSQL. Stale leases, caches, and pending ceremonies may conflict with the restored database.

Restoring without the Redis recovery index leaves turns that were open at the restore point without an owner. Those conversations may reject new messages and stop requests. Read the committed history and continue in a new conversation.

### Recommended backup baseline

For production instances, enable continuous WAL archiving alongside encrypted daily physical snapshots (`pg_basebackup` or managed database snapshots) for point-in-time recovery (PITR). For small single-node deployments, pair scheduled `pg_dump --format=custom` backups with `pg_dumpall --globals-only` to capture role definitions. Test restores regularly in an isolated environment.

### Point-in-time restore checklist

**Warning:** Always restore into a fresh PostgreSQL 18 instance. Never overwrite a live primary database in place.

1. Restore your snapshot and WAL archive into a new PostgreSQL 18 instance.
2. In multi-role deployments, verify that every runtime role is `NOSUPERUSER NOBYPASSRLS` and that `role_system_ro` is granted to `role_worker` with `INHERIT FALSE`. Confirm tenant tables retain `ENABLE` and `FORCE ROW LEVEL SECURITY` and exclude `password_hash` from read-only roles on `public.iam_user_passwords`.
3. Before starting `memoh-oss`, inspect `public.river_job` for rows where `state IN ('available', 'running', 'retryable')` so you do not replay stale background jobs.
4. If you use Redis, point the restored instance at an empty, isolated Redis namespace before routing traffic.

### Handling failed migrations

**Warning:** Production schema upgrades are forward-only. Never run `goose down`.

Standard transactional migrations roll back automatically without leaving a dirty version row. If a `-- +goose NO TRANSACTION` migration (such as `CREATE INDEX CONCURRENTLY`) fails mid-way, follow these steps:

1. Query `pg_index WHERE NOT indisvalid` to find any invalid index.
2. Drop each invalid index as `role_migrator` with `DROP INDEX CONCURRENTLY IF EXISTS index_name`.
3. Re-run migrations.

## Next steps

- Configure local passwords, signup admission, generic customer OIDC, passkeys, TOTP MFA, tenant invitations, and the `memoh` CLI in [Authentication and access control](authentication.md).
- Configure personal inbox preferences, plain-text templates, and locales in [Personal inbox, preferences, and localization](notifications-and-inbox.md).
