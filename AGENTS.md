# Memoh Agent Guide

Standalone open-source module (`github.com/felinics/memoh/v2`, zero `replace` directives) for individuals and self-hosted teams across 8 top-level directories: `api / apps / cli / daemon / deploy / docs / packages / server`. Every `mise run` task sets `GOWORK=off` and `PAGER=cat`, and `pnpm-workspace.yaml` scopes frontend workspaces to `apps/*` and `packages/*`.

Compiler checks, `golangci-lint`, `migrationlint`, and `server/policy/` enforce Go/SQL syntax, layer imports, contract annotations, and binary hygiene automatically; those rules are not repeated here.

## Non-Negotiable Guardrails

1. **Pure-English & 3-Guide `docs/` Hygiene**: Keep source code, comments, logs, repository guidance, PR/issue templates, CI messages, and primary docs English-only (only `README_CN.md` is localized). Write self-contained code comments without internal tracking IDs or construction codenames. Keep `docs/` strictly scoped to the 3 self-hosting guides (`docs/self-hosting.md`, `docs/authentication.md`, `docs/notifications-and-inbox.md`); update existing docs in place and never create unsolicited `.md` files or hand-copy volatile `.proto`, SQL, config, or test filenames.
2. **Domain Decoupling & Runtime Boundaries**: Keep `server/domains/iam` completely decoupled from `server/domains/notifications` (integrate via `server/domains/iam/spi.OutboundMailer` and domain events), and keep `server/domains/notifications` strictly scoped to personal in-app inbox items and 4NF preferences. Access PostgreSQL 18 exclusively via `server/kernel/db` scoped helpers (`FORCE ROW LEVEL SECURITY` on every tenant table; zero cross-domain FKs or joins), and never gate dev-only logic with environment checks or build tags inside production packages (keep seeding and simulation in `server/cmd/seed` and `server/tools/devsim`).
3. **3-Strike Stop & Escalate**: If the same test or gate fails 3 consecutive fix attempts, stop and report the root cause to a human. Never add bare `//nolint`, `//nolint:all`, unreasoned `-- squawk-ignore`/`eslint-disable`/`@ts-ignore`/`@ts-expect-error`, or non-`-short` bare `t.Skip(`, weaken assertions, or loosen `server/policy/` checks.
4. **Commit & PR Hygiene**: Never add `Co-authored-by: <AI>`, `Assisted-by:`, or any other AI tool/model attribution trailers to Git commit messages, and never forge `Signed-off-by:`. Use English Conventional Commits `<type>(<scope>):` prefixes (never `wip:`), keep zero `- [ ]` checkboxes in PR descriptions, describe PRs strictly as final net changes against `main` (no drafting or splitting narratives; update open PRs in place instead of opening follow-up patch PRs, and avoid cross-PR ping-pong), list multiple file paths or commands one per line for human vertical scannability (front-load conclusions, collapse long logs in `<details>`, omit inapplicable template lines), and disclose AI assistance in plain text per [`CONTRIBUTING.md`](CONTRIBUTING.md).
5. **Independent Adversarial Review (Maker-Checker)**: Before human review, changes to migrations/RLS, auth/crypto, kernel boundaries, or CI/policy files require an independent adversarial assessment in a fresh context, using only the actual diff and module contracts, without author rationale. This is a repository review requirement, not authorization for an agent to initiate an additional review or multiple review rounds without explicit human authorization. Reuse a valid review for the same diff and scope; report missing reviews or evidence gaps to the maintainer rather than approving them.

## Shared client behavior

When changing shared behavior in Web TypeScript (`apps/web/src/data`) or mobile Rust (`packages/chat-core`), check both implementations against the Protobuf contract and update both in the same change. Exercise both with the same inputs and expected outcomes from `packages/chat-core/tests/fixtures`. Explain any intentional platform differences. UI-only changes stay with the affected client.

## Verification Anchors (`mise`)

All dev, seed, simulation, codegen, and verification tasks live in [`mise.toml`](mise.toml); run `mise tasks` for the live catalog. Git hooks and GitHub CI perform routine automated checks. Run local checks only within the agreed scope; a commit, delivery, or risk label does not by itself authorize a full local gate, isolated environment, end-to-end acceptance, or additional review. Report missing evidence honestly rather than assuming a check passed, and follow the contributor expectations in [`CONTRIBUTING.md`](CONTRIBUTING.md).

## Task-to-Truth Routing

| Task Area | Authoritative References |
| --- | --- |
| **Workflow, AI Policy & PR Rules** | [`CONTRIBUTING.md`](CONTRIBUTING.md) · [`mise.toml`](mise.toml) · [`SECURITY.md`](SECURITY.md) |
| **Self-Hosting, Auth & Inbox** | [`docs/self-hosting.md`](docs/self-hosting.md) · [`docs/authentication.md`](docs/authentication.md) · [`docs/notifications-and-inbox.md`](docs/notifications-and-inbox.md) |
| **Domain Layout & Scaffolding** | [`server/domains/_template/AGENTS.md`](server/domains/_template/AGENTS.md) |
| **IAM, Notifications, Site & Workspace Domains** | [`server/domains/iam/AGENTS.md`](server/domains/iam/AGENTS.md) · [`server/domains/notifications/AGENTS.md`](server/domains/notifications/AGENTS.md) · [`server/domains/site/AGENTS.md`](server/domains/site/AGENTS.md) · [`server/domains/workspace/AGENTS.md`](server/domains/workspace/AGENTS.md) |
| **Web Portal, SDK & Dev Fixtures** | [`apps/web/AGENTS.md`](apps/web/AGENTS.md) · [`packages/api-sdk/README.md`](packages/api-sdk/README.md) · [`deploy/dev/mock-oidc/config.template.yaml`](deploy/dev/mock-oidc/config.template.yaml) |
