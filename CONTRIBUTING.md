# Contributing to Memoh

Thank you for your interest in contributing to Memoh. This guide describes the local development setup, repository standards, AI contribution policy, and pull request expectations. See [AGENTS.md](AGENTS.md) for a concise architecture and command quick reference.

## Prerequisites

- **[mise](https://mise.jdx.dev/)** — installs and pins Go 1.27, Node.js 26, pnpm 12, Buf, sqlc, golangci-lint v2, Air, and govulncheck from [`mise.toml`](mise.toml)
- **Docker** with Compose — runs PostgreSQL 18 (6 roles), Redis 8, Mailpit, RustFS S3, Mock OIDC, and optional Grafana OTEL-LGTM

## Local Development Workflow

1. Install pinned tools and verify your environment:

   ```sh
   mise install
   mise run setup
   ```

2. Start local dependencies, seed deterministic dev fixtures, and launch `memoh-oss` with hot reload:

   ```sh
   mise run up
   ```

   Use `OBS=1 mise run up` to include Grafana OTEL-LGTM, `WATCH=0 mise run up` to run without Air, or `mise run worktree:env` to isolate ports for parallel Git worktrees.

3. Inspect local endpoints or run scenarios:

   ```sh
   mise run dev:urls
   mise run sim
   ```

4. After modifying `.proto` files, SQL queries, or configuration structs, regenerate derived artifacts offline:

   ```sh
   mise run gen
   ```

5. Optional local commands when reproducing checks locally:

   ```sh
   mise run test:fast    # fast -short -race unit & policy tests (no Docker)
   mise run check        # reproduce the full gate locally (mod-tidy, lint, proto, sqlc, config-schema, web, build & -race tests)
   ```

## Repository Standards

### English-Only Source & Documentation Policy

- All source files (`.go`, `.proto`, `.sql`, `.ts`, `.tsx`, `.yaml`, `.yml`, `mise.toml`), code comments, and runtime log messages must be written in **English** (excluding localized message/template bundles under `locales/` or `dist/`).
- All repository guidance, PR/issue templates, CI messages, and primary documentation files (`*.md`) must be written in **English**, except explicit localized mirrors such as `README_CN.md`.
- Keep `docs/` strictly scoped to the 3 self-hosting guides ([`docs/self-hosting.md`](docs/self-hosting.md), [`docs/authentication.md`](docs/authentication.md), and [`docs/notifications-and-inbox.md`](docs/notifications-and-inbox.md)); do not add extra guides or generated schema dictionaries into `docs/`. The repository ships `server/tools/schemadoc` (`go run ./server/tools/schemadoc`) as a standalone pure-Go SQL schema dictionary and ERD generator when you want to inspect or validate migration schemas offline.
- Automated checks in `server/policy/docs_policy_test.go` enforce language hygiene and zero broken relative Markdown links.

### Architecture & Boundary Guardrails

- **Domain Layering**: Keep domain logic pure in `internal/domain/`, repository/external contracts in `internal/ports/`, orchestration in `internal/service/<feature>/`, SQL adapters in `internal/store/`, ConnectRPC/HTTP handlers in `internal/transport/`, background workers in `internal/jobs/`, and optional single-domain integration tests in test-only `internal/integration/`.
- **Database Safety**: Access PostgreSQL only through `server/kernel/db` opaque helpers (`WithinTenantTx`, `WithinTenantRead`, `WithinGlobalTx`, `WithinSystemRead`). Never add cross-domain foreign keys or joins; every tenant-scoped table must enforce `ENABLE` and `FORCE ROW LEVEL SECURITY`.
- **Zero `if dev` & Zero Build Tags**: Never guard dev logic with build tags or environment-name checks inside production packages. Keep seeding and simulation strictly in `server/cmd/seed` and `server/tools/devsim`.
- **Protobuf Contracts**: Declare packages under `memoh.<domain>.v1` in `api/proto/` (and cluster-internal S2S protos under `api/proto-internal/memoh/<domain>/<capability>/v1`). Avoid cross-language reserved keywords (`internal`, `private`, `public`, etc.) as package segments and annotate every service/RPC with `memoh.common.v1.service_auth` and `memoh.common.v1.method_auth`.
- **Testing**: Include unit tests for pure domain logic and PostgreSQL-backed integration tests for store, RLS, and service invariants. Run applicable tests with `-race` via CI or targeted local runs when reproducing.

## AI Contribution & Comprehension Policy

We welcome thoughtful contributions regardless of whether you used AI coding tools, provided every submission meets human-grade ownership and verification standards:

- **100% Author Comprehension & Accountability**: You must read, understand, and verify every line you submit, and be able to answer review questions about design tradeoffs, edge cases, and failure modes. Do not submit unreviewed or unverified AI-generated dump PRs; maintainers may close PRs whose author cannot explain or stand behind the diff.
- **Plain-Text PR Disclosure**: Disclose tool usage in the PR description using the plain-text `AI Assistance` field (`None`, `Partial (<tool>)`, or `Agent-authored (<tool>)`)—do not use checkboxes.
- **Commit Attribution Boundary**: Never add AI tool or model attribution trailers (`Co-authored-by:`, `Assisted-by:`, etc.) or forged `Signed-off-by:` trailers to Git commit messages; keep any AI usage disclosure in the PR description field above.
- **No Verification Theater**: Never bypass linters or test failures with bare `//nolint`, `//nolint:all`, unreasoned `eslint-disable`/`@ts-ignore`, or non-`-short` `t.Skip(`; CI rejects unreasoned escape hatches on added lines.

## Pull Request Expectations

- `mise run gen` produces zero uncommitted diff on generated files (Protobuf, Web SDK, `sqlc`, and config JSON schemas).
- Required CI checks pass (linters, migration lint, architecture boundary tests, docs policy tests, web checks, binary hygiene, and `-race` Go tests). Use `mise run check` locally when reproducing the full gate.
- New configuration keys include validation in `Validate()` and safe fail-closed defaults.
- Relevant self-hosting guides under `docs/` are updated when user-facing behavior or configuration changes (while keeping `docs/` strictly to its 3 guides).
- PR titles and commit messages use English Conventional Commits `<type>(<scope>):` prefixes (`feat(iam): ...`, `fix(notifications): ...`, `docs: ...`; never prefix PR titles with `wip:`). Commit summaries and PR bodies default to Chinese for Chinese-session and internal work, while external community PRs and commits in either Chinese or English are accepted.
- The PR description includes `Verified at: <7-char HEAD SHA>`, the actual checks observed (or `No local checks run` with the corresponding CI status when no local commands were run), and any uncovered scope; do not run or fabricate commands just to fill the template, and never commit binary screenshots into Git history.
