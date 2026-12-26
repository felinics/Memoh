# Memoh Agent Guide

Standalone open-source module (`github.com/felinics/memoh/v2`, zero `replace` directives) for individuals and self-hosted teams across 8 top-level directories: `api / apps / cli / daemon / deploy / docs / packages / server`. Every `mise run` task sets `GOWORK=off` and `PAGER=cat`, and `pnpm-workspace.yaml` scopes frontend workspaces to `apps/*` and `packages/*`.

Compiler checks, `golangci-lint`, `migrationlint`, and `server/policy/` enforce Go/SQL syntax, layer imports, contract annotations, and binary hygiene automatically; those rules are not repeated here.

## Non-Negotiable Guardrails

1. **Pure-English & 3-Guide `docs/` Hygiene**: Keep source code, comments, logs, repository guidance, PR/issue templates, CI messages, and primary docs English-only (only `README_CN.md` is localized). Write self-contained code comments without internal tracking IDs or construction codenames. Keep `docs/` strictly scoped to the 3 self-hosting guides (`docs/self-hosting.md`, `docs/authentication.md`, `docs/notifications-and-inbox.md`); update existing docs in place and never create unsolicited `.md` files or hand-copy volatile `.proto`, SQL, config, or test filenames.
2. **Domain Decoupling & Runtime Boundaries**: Keep `server/domains/iam` completely decoupled from `server/domains/notifications` (integrate via `server/domains/iam/spi.OutboundMailer` and domain events), and keep `server/domains/notifications` strictly scoped to personal in-app inbox items and 4NF preferences. Access PostgreSQL 18 exclusively via `server/kernel/db` scoped helpers (`FORCE ROW LEVEL SECURITY` on every tenant table; zero cross-domain FKs or joins), and never gate dev-only logic with environment checks or build tags inside production packages (keep seeding and simulation in `server/cmd/seed` and `server/tools/devsim`).
3. **3-Strike Stop & Escalate**: If the same test or gate fails 3 consecutive fix attempts, stop and report the root cause to a human. Never add bare `//nolint`, `//nolint:all`, unreasoned `-- squawk-ignore`/`eslint-disable`/`@ts-ignore`/`@ts-expect-error`, or non-`-short` bare `t.Skip(`, weaken assertions, or loosen `server/policy/` checks.
4. **Commit & PR Hygiene**: Never add `Co-authored-by: <AI>`, `Assisted-by:`, or any other AI tool/model attribution trailers to Git commit messages, and never forge `Signed-off-by:`. Use English Conventional Commits `<type>(<scope>):` prefixes (never `wip:`), keep zero `- [ ]` checkboxes in PR descriptions, describe PRs strictly as final net changes against `main` (no drafting or splitting narratives; update open PRs in place instead of opening follow-up patch PRs, and avoid cross-PR ping-pong), list multiple file paths or commands one per line for human vertical scannability (front-load conclusions, collapse long logs in `<details>`, omit inapplicable template lines), and disclose AI assistance in plain text per [`CONTRIBUTING.md`](CONTRIBUTING.md).
5. **Maker-Checker Adversarial Review**: Before human review on migrations/RLS, auth/crypto, kernel boundaries, or CI/policy files, run a fresh-context adversarial review using only `git diff` and module contracts (no author rationale).

## Verification Anchors (`mise`)

All dev, seed, simulation, codegen, and verification tasks live in [`mise.toml`](mise.toml); run `mise tasks` for the live catalog (or `mise run seed` for local dev credentials). Core verification loop:

```sh
mise run migration:new -- <slug>  # Scaffold a UTC YYYYMMDDHHMMSS Goose SQL migration (never hand-type counters)
mise run test:fast                # L0 -short -race unit, policy & offline bootstrap tests (no Docker)
mise run lint:diff                # L0 golangci-lint v2 on changed Go packages
mise run gen                      # Regenerate Protobuf, Web SDK, sqlc & config JSON schemas
mise run check                    # L2 full pre-PR gate (mod-tidy, fmt, lint, proto, sqlc, web & -race tests)
```

## Task-to-Truth Routing

| Task Area | Authoritative References |
| --- | --- |
| **Workflow, AI Policy & PR Rules** | [`CONTRIBUTING.md`](CONTRIBUTING.md) · [`mise.toml`](mise.toml) · [`SECURITY.md`](SECURITY.md) |
| **Self-Hosting, Auth & Inbox** | [`docs/self-hosting.md`](docs/self-hosting.md) · [`docs/authentication.md`](docs/authentication.md) · [`docs/notifications-and-inbox.md`](docs/notifications-and-inbox.md) |
| **Domain Layout & Scaffolding** | [`server/domains/_template/AGENTS.md`](server/domains/_template/AGENTS.md) |
| **IAM, Notifications, Site & Workspace Domains** | [`server/domains/iam/AGENTS.md`](server/domains/iam/AGENTS.md) · [`server/domains/notifications/AGENTS.md`](server/domains/notifications/AGENTS.md) · [`server/domains/site/AGENTS.md`](server/domains/site/AGENTS.md) · [`server/domains/workspace/AGENTS.md`](server/domains/workspace/AGENTS.md) |
| **Web Portal, SDK & Dev Fixtures** | [`packages/api-sdk/README.md`](packages/api-sdk/README.md) · [`deploy/dev/mock-oidc/config.template.yaml`](deploy/dev/mock-oidc/config.template.yaml) |
