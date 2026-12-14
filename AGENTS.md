# Memoh Agent Guide

Standalone open-source module (`github.com/felinics/memoh/v2`) for individuals and small self-hosted teams. Every `mise run` task automatically sets `GOWORK=off` and `PAGER=cat`.

## Architecture Map

- `api/{proto,proto-internal,gen}/` — ConnectRPC v2 / Protobuf (`memoh.*`) contracts and generated Go stubs.
- `apps/web/` & `packages/{api-sdk,ui,portal}/` — Open-source web portal host app (explicit TanStack Router and `AppShellFrame` composition), `@memoh/api-sdk`, `@memoh/ui`, and `@memoh/portal` under the root `pnpm-workspace.yaml` (`apps/*`, `packages/*`).
- `cli/{clikit,memohcli,memoh}/` — CLI layer: `cli/clikit` is the stdlib-only CLI toolkit (command tree on `flag`, `--output table|json`, sysexits codes, ConnectRPC error formatting, keyset pagination, XDG `0600` multi-profile store, browser opener, PKCE helpers); `cli/memohcli` lets host compositions mount extra subcommands; `cli/memoh` is the `memoh` CLI binary (RFC 8628 device login against `:18080`).
- `server/kernel/` — Zero-business-noun platform primitives (`app`, `apperr`, `authctx`, `buildinfo`, `circuitbreaker`, `config`, `crypto`, `db`, `events`, `flags`, `httpclient`, `httpkit`, `i18n`, `jobs`, `pagination`, `redis`, `rpckit`, `storage`, `telemetry`, `timewindow`, `typeid`).
- `server/domains/{iam,notifications,site,_template}/` — Domain modules following the 6-axis DAG: `config.go` + `module.go` + `public/` + optional `spi/` + `internal/{domain,ports,metrics,store,service/<feature>,transport,jobs}` (plus optional test-only `internal/integration/` for single-domain PostgreSQL integration tests).
- `server/bootstrap/` — Explicit constructor assembly (`server/kernel/app.Container`), orthogonal runtime listeners (`:18080` public browser/CLI/machine API enabled by default; `:19090` internal H2C `memoh.iam.authz.v1.AuthzService` disabled by default and opt-in), static signup admission (`iam.admission.*`), optional in-memory rate-limit fallback, and extension seams.
- `server/cmd/{memoh-oss,seed}/`, `server/db/`, & `server/tools/{bench,configschema,devsim,migrationlint,scaffold,schemadoc}/` — Runtime binary (including built-in `-healthcheck` probe and `reset-password` recovery command), PostgreSQL 18 `public.*` migrations, dev fixtures, benchmarks, and offline linters/generators.
- `server/e2e/` — Full-stack black-box PostgreSQL 18 + Redis 8 integration tests and shared `server/e2e/harness` test stack (with in-memory `server/domains/iam/spi.OutboundMailer` test capturer).
- `server/policy/` — Reusable AST/type-checked layer boundary engine (`package policy`), kernel noun guardrails, zero-reverse-coupling (`iam` -> `notifications`) and notifications purity checks, binary symbol hygiene, and English-only/link-checked docs policy.

## Golden Rules

1. **Database & FORCE RLS**: Access PostgreSQL 18 exclusively through `server/kernel/db` `db.Transactor` and `db.ScopedReader` (`WithinTeamTx`, `WithinTeamRead`, `WithinGlobalTx`, `WithinSystemRead`). Only `internal/store/` may import `server/kernel/db/raw`. Every tenant table with `team_id` must `ENABLE` and `FORCE ROW LEVEL SECURITY`; all runtime roles are `NOSUPERUSER NOBYPASSRLS`. Never add cross-domain FKs or joins.
2. **Domain Isolation**: `internal/domain/` stays pure Go (zero `pgx`, `connect`, `proto`, `httpkit`, or `river` imports). `internal/service/` root holds no non-test `.go` files (place code in `internal/service/<feature>/`). Never import raw `github.com/riverqueue/river` outside `server/kernel/jobs`; never export `internal/*` types from `module.go`, `config.go`, `public/`, or `spi/`.
3. **Go 1.27 & Linter Invariants**: Use `encoding/json/v2` + `encoding/json/jsontext` (v1 `encoding/json` is forbidden), `errors.AsType[T]` (`errors.As` is forbidden), explicit `uuid.NewV7()` / `uuid.NewV4()` (`uuid.New()` is forbidden), strict `sloglint` (`attr-only`, `static-msg`, `context: scope`, `snake_case`, no global logger), and `t.Context()` (`usetesting`).
4. **Zero `if dev` & Zero Build Tags**: Never branch on environment names or add build tags to hide dev logic inside production packages (`server/kernel/`, `server/domains/`, `server/bootstrap/`, `cli/`, `server/cmd/memoh-oss/`). Keep all dev seeding/simulation strictly in `server/cmd/seed` and `server/tools/devsim` (enforced by `server/policy/boundary_scan_test.go` and `server/policy/binary_hygiene_test.go`).
5. **Contracts & Docs Hygiene**: Annotate every ConnectRPC service/method with `memoh.common.v1.service_auth` / `method_auth`; avoid reserved keywords in proto package segments. Keep source code, comments, logs, repository guidance, PR/issue templates, CI messages, and primary docs English-only (only `README_CN.md` is localized), keep code comments self-contained (explain invariants directly without citing internal tracking IDs like `ADR`/`DR`/`INV`/`DEV` numbers or construction codenames), keep `docs/` strictly scoped to the 3 self-hosting guides (`docs/self-hosting.md`, `docs/authentication.md`, `docs/notifications-and-inbox.md`), never create unsolicited `.md` files or hand-copy volatile `.proto`/SQL/config/test filenames into docs, keep `server/domains/iam` completely decoupled from `server/domains/notifications` (use `server/domains/iam/spi.OutboundMailer` and domain events), and keep `server/domains/notifications` strictly scoped to personal in-app inbox + 4NF preferences.

## Agent Execution Guardrails

1. **3-Strike Stop & Escalate**: If the same gate or test fails 3 consecutive fix attempts, stop and report the root cause to a human. Never add bare `//nolint`, `//nolint:all`, unreasoned `eslint-disable`/`@ts-ignore`, non-`-short` bare `t.Skip(`, weaken assertions, or loosen `server/policy/` checks to turn CI green.
2. **Commit & PR Hygiene**: Never write `Co-authored-by: <AI>`, `Assisted-by:`, or any other AI tool/model attribution trailers in Git commit messages, and never forge `Signed-off-by:`. PR titles and commit messages must use English Conventional Commits `<type>(<scope>):` prefixes (no `wip:`); commit summaries and PR bodies default to Chinese for Chinese-session and internal work (external community PRs and commits in either Chinese or English are accepted), and PR descriptions must keep zero template `- [ ]` checkboxes.
3. **Maker-Checker Adversarial Review**: Before human review on migrations/RLS, auth/crypto, kernel boundaries, or CI/policy files, run a fresh-context adversarial review with only `git diff` and module contracts (no author rationale).

## Verification & Dev Commands (`mise`)

### L0 — Fast Inner Loop (No Docker)
```sh
mise run test:fast     # -short -race unit, boundary policy & offline bootstrap tests
mise run lint:diff     # package-level golangci-lint v2 on changed Go packages
mise run fmt           # gofumpt/gci (golangci-lint fmt) + buf format -w
```

### L1 — Local Stack, DB & Simulation
```sh
mise run up:all        # start PG18/Redis/RustFS/Mock-OIDC, seed, Air backend & customer web portal (:3000)
mise run up            # start PG18/Redis/RustFS/Mock-OIDC, seed, run Air (OBS=1, WATCH=0, WEB=1)
mise run web           # start customer web portal dev server (default http://localhost:3000)
mise run dev:urls      # print local endpoints (honors .worktree.env)
mise run dev:totp      # compute live 6-digit TOTP code for admin-2 or any pasted Base32 / otpauth:// URI
mise run dev:otp       # fetch latest 6-digit Email OTP from local Mailpit (optional email filter)
mise run db:reset      # non-interactive volume wipe + migrate + seed
SQL='SELECT count(*) FROM public.iam_users;' mise run db:query
mise run jobs:status   # inspect public.river_job counts by queue and state
mise run sim           # run devsim scenarios (SCENARIO=all|auth-onboarding|security)
mise run gen           # regenerate Protobuf, Web SDK, sqlc & config schemas
```

### L2 — Pre-PR Full Gate
```sh
mise run lint          # migration:lint + golangci-lint v2 (including server/domains/_template)
mise run check         # mod-tidy, lint, proto, sqlc, config-schema, web, build & -race tests
mise run sec:secrets   # gitleaks scan against .gitleaks.toml
```

## Docs & Local Login Entrypoints

- Self-hosting guides (strictly 3 English files): [`docs/self-hosting.md`](docs/self-hosting.md) · [`docs/authentication.md`](docs/authentication.md) · [`docs/notifications-and-inbox.md`](docs/notifications-and-inbox.md)
- Local dev interactive credentials (local passwords, TOTP MFA, pending invite link, and Mock OIDC users): run `mise run seed` (Cheat Sheet or `JSON=1`) or inspect [`deploy/dev/mock-oidc/config.template.yaml`](deploy/dev/mock-oidc/config.template.yaml).
