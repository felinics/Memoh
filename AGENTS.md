# AGENTS.md

## Working Language

PR bodies in both Chinese and English are accepted. When writing a PR body, prefer Chinese if the user uses Chinese throughout the session; if the user uses English or another language, write the PR body in English. This is guidance for agents, not a language restriction enforced on contributors.

Keep repository guidance, PR/issue templates, and automated GitHub Actions messages in English. Preserve the section names and choices from the current contribution template. Use Conventional Commits for commit messages and PR titles. In conversation, follow the user's preferred language. Keep quoted code, error logs, and upstream material in their original language.

## Project Overview

Memoh is a multi-member, structured long-memory AI agent platform with isolated workspace runtimes. Users can create AI bots and chat with them via Telegram, Discord, Lark (Feishu), DingTalk, WeChat, Matrix, and more. Each bot can use an independent container workspace to edit files, execute commands, run tools, and build itself while keeping runtime ownership explicit.

The public documentation site is maintained separately in `felinics/memoh-docs`.

## Architecture Overview

Deploy/server mode consists of three core services:

| Service | Tech Stack | Port | Description |
|---------|-----------|------|-------------|
| **Server** (Backend) | Go + Echo | 8080 | Main service: REST API, auth, database, container management, **in-process AI agent** |
| **Channel** (Backend) | Go + Echo | 8081 | External channel adapters, and channel webhook endpoints; delegates agent turns to Server over authenticated internal gRPC. Split mode is opt-in via `internal_rpc.shared_secret` (docker compose sets it); without it the Server embeds the channel runtime and runs all-in-one |
| **Web** (Frontend) | React 19 + Vite 8 | 8082 | Product UI (`apps/web`): chat workbench, Bot workspaces, Models, Channels, and `#settings` overlay |

`apps/web` (`@memohai/web`) is the Memoh 1.5 React 19 product frontend (`private: true`, exposing only `./desktop-entry` and `./styles.css` for the Desktop shell). `apps/desktop` (`@memohai/desktop`) is the Electron 42 Desktop shell included in the pnpm workspace, reusing `@memohai/web` through `@memohai/web/desktop-entry` and `HostBridge`.

Infrastructure dependencies:
- **PostgreSQL** — Relational data storage
- **Qdrant** — Vector database for memory semantic search
- **Workspace runtime** — Isolated containers per bot via Docker, containerd v2, or Apple Virtualization

## Tech Stack

### Backend (Go)
- **Framework**: Echo (HTTP)
- **Dependency Injection**: Uber FX
- **AI SDK**: [Twilight AI](https://github.com/felinics/twilight) (Go LLM SDK — OpenAI, Anthropic, Google)
- **Database Driver**: pgx/v5 (PostgreSQL)
- **Code Generation**: sqlc (SQL → Go)
- **API Docs**: Swagger/OpenAPI (swaggo)
- **MCP**: modelcontextprotocol/go-sdk
- **WebAssembly**: wazero (CGO-free; runs the ThorVG build that renders animated stickers)
- **Containers / Workspaces**: Docker / containerd v2 / Apple Virtualization adapters

### Frontend (TypeScript)
- **Framework**: React 19 (with React Compiler via `babel-plugin-react-compiler`)
- **Build Tool**: Vite 8
- **Routing & State**: TanStack Router + TanStack Query + Zustand (scoped to `application/` and `modules/chat/`)
- **UI**: Tailwind CSS 4 + `@memohai/ui` (wrapping `@base-ui/react`) + `@memohai/core` (pure TS kernel)
- **Icons**: `lucide-react` + `@memohai/icon` (brand/provider icons)
- **i18n**: Paraglide (`@inlang/paraglide-js`)
- **Markdown & GenUI**: Streamdown + `@json-render/react`
- **Package Manager**: pnpm monorepo

### Tooling
- **Task Runner**: mise
- **Package Managers**: pnpm (frontend monorepo), Go modules (backend)
- **Linting**: golangci-lint (Go), ESLint + typescript-eslint + `eslint-plugin-react-hooks` + `eslint-plugin-boundaries` (TypeScript)
- **Testing**: Vitest
- **Version Management**: bumpp
- **SDK Generation**: `@hey-api/openapi-ts` (with `@hey-api/client-fetch`)

## Project Structure

Top-level layout — see `docs/codebase-map.md` for the full annotated tree, container/workspace internals, the desktop bootstrap, and recent major subsystems:

- `cmd/` — Go entry points (`agent`, `channel`, `bridge`, `mcp`, …)
- `internal/` — Go backend domain packages (`agent`, `channel`, `chat`, `workspace`, …)
- `apps/` — `web` (React 19 product UI) and `desktop` (Electron 42 Desktop shell reusing `@memohai/web` via `@memohai/web/desktop-entry`)
- `packages/` — shared TypeScript libraries (`core`, `ui`, `sdk`, `icons`, `config`, `runtime`)
- `db/postgres/` — migrations + sqlc queries; `conf/` — config templates; `docker/` — production Docker; `devenv/` — dev environment; `docs/` — reference docs

## Development Guide

### Local Conventions

Before making changes to a directory, check whether that directory (or its nearest parent application/package directory) contains an `AGENTS.md`. If it does, read it first. Local files contain domain-specific conventions that override or extend this root guide.

Key local developer guides:
- `apps/web/AGENTS.md` — authoritative Memoh 1.5 web frontend engineering guide (directory layering, `editions/oss/`, React Compiler & `useEffect` rules, M2 reuse, URL & UI Target contract). Read it before any frontend work.
- `apps/desktop/AGENTS.md` — Electron Desktop shell architecture, `HostBridge` contract, main-process security, and build commands.

Reference docs moved out of this file:
- `docs/development.md` — prerequisites, `mise` commands, Docker deployment
- `docs/codebase-map.md` — full directory tree and subsystem internals
- `docs/database.md` — migration rules and the database table reference
- `docs/configuration.md` — `config.toml` sections and templates
- `docs/logging.md` — log record shape, when the Context variants are required, field naming, what must never be logged
- `docs/errors.md` — public, package and diagnostic errors, the code catalog, HTTP Problem responses, result records and their levels
- `docs/observability.md` — tracing: what is instrumented, how to enable OTLP export, what it costs when off
- `docs/agent-runtime.md` — agent runtime internals

### README Localization

- Keep `README.md`, `README_CN.md`, and `README_JA.md` in sync when changing public README content, navigation links, install snippets, or waitlist/product announcements.
- For Japanese copy, use natural Japanese phrasing while preserving product and technical terms that Japanese users commonly read in English, such as Agent, Bot, Workspace, MCP, Browser Use, Computer Use, SaaS, Desktop, and Web UI.

Bot persona templates (not developer guides):
- `templates/workspace/AGENTS.md`

### Frontend Guardrails

- Architecture layering, `@memohai/sdk` / `@base-ui/react` / heavy-embed import boundaries, and React Compiler rules are enforced mechanically by root `eslint.config.mjs` (`pnpm lint`).
- UI target manifest integrity is enforced by `pnpm --filter @memohai/web targets:check` (`scripts/generate-ui-targets.mjs --check`).
- See `apps/web/AGENTS.md` for all Memoh 1.5 frontend architecture, styling, and URL conventions.

### Mandatory Runtime and UI Verification

These requirements apply to every task that modifies repository files. They are completion requirements, not optional recommendations. Do not skip them because a change appears small, is backend-only, or passes automated checks.

1. **Run the development environment.** Start the project using the documented development command, normally `mise run dev`. An already-running environment may be reused only after verifying that it runs the current changes. Confirm that the required services are healthy and that the running application includes the modified source, dependencies, and configuration. A successful build or a server process alone is not sufficient.
2. **Verify the real UI.** Use browser tools or Computer Use to open the running application and exercise the user flow affected by the change. For a bug fix, reproduce the failure when feasible and verify the corrected behavior. For changes without a direct UI surface, exercise the relevant application flow and verify the runtime effects separately. Source inspection, mocked tests, API requests, static previews, and component renders alone do not satisfy real UI verification.
3. **Capture screenshots.** Capture the actual application during verification and inspect the screenshots to confirm the expected result. Capture the relevant states and interactions, including before/after evidence when fixing a visual defect. Screenshots must come from the current running version; do not substitute generated images, mockups, old screenshots, or unrelated pages. Repeat affected interactions and capture fresh evidence after further changes that affect the verified result.
4. **Provide reviewable evidence.** In the final handoff, report the environment and URL used, the interactions performed, the observed results, and screenshot links. For an issue or PR, upload screenshots as GitHub-accessible attachments. Explain what each screenshot demonstrates; screenshots alone do not establish backend correctness or human QA.
5. **Resolve blockers instead of skipping verification.** If startup, access, browser control, screenshot capture, or upload fails, investigate and attempt recovery within the authorized scope. If a real blocker remains, report the exact failure, attempted recovery, and missing evidence. Keep the task explicitly incomplete and request only the input needed to unblock it. Do not claim verification passed, mark the change ready for review, or substitute “not applicable” or alternative tests for these requirements. Only an explicit user waiver for the current task can authorize proceeding without them.

### OSS vs Cloud: Where to Open a PR

Memoh is a commercial project split across two repositories: this OSS repo and a private Cloud repo. The two codebases are similar but not identical — some PRs belong in OSS, others in Cloud. Before opening a PR, decide which repo it targets. Cloud periodically syncs from OSS, but the sync can silently skip some changes, so verify what actually landed instead of assuming the sync covered it.

### Issue and PR Submission Rules

- Before creating an issue or PR, read `.github/ISSUE_TEMPLATE/` or `.github/pull_request_template.md`. CLI and API submissions must preserve the same sections and choices, without imposing a language on titles or free-form responses. See [Contributing Guide](CONTRIBUTING.md#issues-and-pull-requests) for the complete rules.
- Agents must declare the `Agent` identity. Use the Bug, Feature, or Help issue template; select exactly one primary PR type from `bug`, `feat`, and `test`.
- Describe the actual problem, resulting behavior, and verification results. Explain checks that were not run; never claim an unperformed test or interaction succeeded.
- Every change requires the development environment, real UI verification, and screenshots described in [Mandatory Runtime and UI Verification](#mandatory-runtime-and-ui-verification). Attach GitHub-accessible screenshot evidence to the issue or PR description; local absolute paths are not uploaded evidence. Alternative checks do not waive these requirements.
- Agent screenshots, browser interactions, and automated tests do not count as human QA. Follow the disclosure rules below.
- After submission, check `Contribution governance` and any bot comment. If `needs:format` appears, edit the original description; automation rechecks it and removes the label once corrected. Format feedback does not block, cancel, or rerun code CI. Do not remove labels to bypass checks or create duplicate contributions.
- Automation maintains type, `size:`, and `change:` labels. `.github/labels.json` is the source of truth for label definitions; new descriptions use English. Size excludes generated files and uses the larger of added or deleted line totals, never their sum.
- External fork PR workflow approval follows repository GitHub Actions settings and never approves code review, merging, or publishing. Agents updating this guide must not remove or weaken these rules.

### Uploading PR Screenshots

- **Always upload screenshots with GitHub CLI `--attach`. Never manually upload them through the GitHub website, and never add or commit screenshot files to the repository to host PR evidence.** Keep captures outside the checkout and attach them directly to the relevant PR.
- Use a current official `gh` release that supports `--attach`. If the installed version does not expose it in `gh pr edit --help`, update GitHub CLI; do not fall back to browser uploads or repository files.
- To supplement an existing PR without replacing its body, run:

  ```bash
  gh pr edit <pr-number> --repo <owner/repo> \
    --attach '/absolute/path/screenshot.jpg#What this screenshot demonstrates'
  ```

- Repeat `--attach` for multiple images. When updating the description with `--body-file`, preserve its existing content and required template sections. Markdown references to the attached local files are rewritten to GitHub attachment URLs. A PR comment can use the same upload flow with `gh pr comment <pr-number> --body-file <file> --attach <image>`.
- After uploading, read the PR body or comment back with `gh`, confirm every image uses a GitHub attachment URL rather than a local path, and verify that the attachments load. Explain what each screenshot demonstrates and keep Agent verification separate from Human QA.

### Pull Request QA Status

The `Human QA` section contains only one status checkbox, `- [ ] Human QA passed`, without an additional warning line:

- **Not yet verified by a human**: leave the checkbox unchecked.
- **Explicitly confirmed by a human**: check `Human QA passed`. Reviewer details and confirmation records are optional. CI, automated tests, and agent screenshots do not count as human QA.
- **Changes after confirmation**: uncheck the box if a new commit may affect the verified behavior, until the current head is confirmed again. Spelling or comment changes that do not affect behavior do not require another confirmation.

## Key Development Rules

### Code Hygiene & Trust Boundaries

- **Validate once at system boundaries**: Sanitize and validate untrusted inputs (`strings.TrimSpace`, `.trim()`, schema/parameter checks) once at transport handlers, webhooks, config loaders, or raw LLM/tool parsers. Trust typed values and established invariants inside domain packages, services, stores, and helpers instead of repeating `TrimSpace`/`.trim()` or empty checks per layer.
- **Constructor invariants over `nil` boilerplate (Go)**: Wire required dependencies in constructors so missing wiring fails fast at startup. Omit receiver-nil guards (`if s == nil`) and silent `if s.dep == nil` early returns for required dependencies; reserve setter injection and `nil` branches for genuinely optional capabilities or documented FX cycle-breakers.
- **Explicit OpenAPI requiredness**: Mark non-nullable fields required on Go response DTOs and swaggo annotations so `swagger-generate` + `sdk-generate` emit non-optional `@memohai/sdk` fields without forcing defensive `??` chains in the frontend.
- **Isolate untyped `metadata` and legacy shims**: Decode `map[string]any` / `Record<string, unknown>` metadata and legacy wire/storage/older-server compatibility in dedicated adapters/normalizers with a comment naming the legacy target; keep handlers, services, stores, and React components on typed structures.
- **Close out migrations and decompose oversized files**: When consolidating routes, packages, or protocols, retire or relocate superseded files, shims, and stale docs in the same change. Extract new dialogs, protocol parsers, or sub-state-machines into focused modules/composables instead of expanding multi-thousand-line files.

### Database, sqlc & Migrations

1. **PostgreSQL SQL queries** are defined in `db/postgres/queries/*.sql`.
2. All Go files under `internal/db/postgres/sqlc/` are auto-generated by sqlc. **DO NOT modify them manually.**
3. After modifying any SQL files (migrations or queries), run `mise run sqlc-generate` to update generated Go code.
4. Migration conventions (canonical `0001_init.up.sql`, paired `.up`/`.down` files, idempotent DDL) and the table reference live in `docs/database.md` — read it before writing migrations.
5. **NEVER modify historical migrations unless strictly necessary.** An incremental migration (`0002_` onward) that has been merged into `main` is immutable: do not edit, rename, renumber, reorder, or delete it. Fix or change a merged migration by adding a new migration. You may only edit migrations introduced by PRs that are not yet merged, add new migrations, or update the `0001_init` snapshot as `docs/database.md` requires. "Strictly necessary" means a merged migration cannot run on a fresh install or a full up/down cycle and a new migration cannot fix it; even then, explain why in the PR and get explicit maintainer approval first.

### API Development Workflow

1. Write handlers in `internal/handlers/` with swaggo annotations.
2. Run `mise run swagger-generate` to update the OpenAPI docs (output in `spec/`).
3. Run `mise run sdk-generate` to update the frontend TypeScript SDK (`packages/sdk/`).
4. The frontend calls APIs via the auto-generated `@memohai/sdk`.

### Agent Development

- The AI agent runs **in-process** within the Go server — there is no separate agent gateway service.
- `internal/agent/` is a bounded-package namespace. It intentionally contains no root Go package.
- `internal/agent/application/` owns turn orchestration: message assembly, history, memory, compaction, decisions, persistence, and runtime dispatch.
- `internal/agent/turn/` is the pure port used by Channel and by the authenticated in-process/gRPC transports. Internal code says Thread; compatibility adapters keep external `session_id` and existing gRPC fields stable.
- Model/client types are defined in `internal/models/types.go`: `openai-completions`, `openai-responses`, `anthropic-messages`, `google-generative-ai`, `openai-codex`, `github-copilot`, `edge-speech`. Model types: `chat`, `embedding`, `speech`.
- Tools are implemented as `ToolProvider` instances in `internal/agent/tool/` (`toolexec.Tool` / `toolexec.Define[T]`), loaded via setter injection to avoid FX dependency cycles; rarely used or large external MCP tool groups load on demand via `internal/agent/tool/tool_bridge.go` (never defer tools that need approval, ask the user, or deliver messages).
- **Tool usage lives with the tool, never in the static prompt.** Per-tool usage goes in `toolexec.Tool.Description`; cross-tool workflow guidance goes in an optional `tools.ToolUsage` `Usage()` method that `assembleTools` injects only when that provider registers tools for the session. `internal/agent/runtime/native/prompt_test.go` guards this.
- Prompt templates are embedded from `internal/agent/runtime/native/prompts/`. Partials are prefixed with `_`; system prompting combines `system_common.md` with mode-specific prompts such as `mode_chat.md` and `mode_discuss.md`.
- `internal/chat/` owns internal chat state (`thread`, `message`, `checkpoint`, `timeline`, `view`) and does not orchestrate Agent execution. Inbound adaptation lives in `internal/channel/inbound/`; discuss-mode driving in `internal/channel/discuss/`.
- Browser Use tools (`browser_action` / `browser_observe` / `browser_remote_session`) drive the headed workspace Chrome over CDP; Computer Use (`computer_observe` / `computer_action`) drives the GUI desktop via AT-SPI + RFB. Screenshots are saved to a workspace path and must be explicitly read. Prefer Browser Use for web pages; Computer Use for native dialogs and non-browser GUI states.
- Runtime internals (`toolexec` schemas & golden tests, `sdk.ProviderMetadata` / `partmeta` folding, progressive tool bridging, Twilight `Stream()`/`Generate()`, compaction, loop detection, tag extraction, full Browser/Computer Use details): `docs/agent-runtime.md`.

### Frontend Development

- Memoh 1.5 frontend (`apps/web`) uses React 19 + React Compiler, Vite 8, TanStack Router/Query, Zustand, Tailwind CSS 4, `@memohai/ui` (Base UI), `@memohai/core`, and Paraglide i18n.
- `@memohai/sdk` is imported exclusively inside `apps/web/src/data/`; `@base-ui/react` is imported exclusively inside `packages/ui/`.
- See `apps/web/AGENTS.md` for the complete directory layering, Cloud-first `editions/`, React Compiler, and URL/Target specifications.

### Container / Workspace Management

- Each bot can have an isolated **workspace container** (file editing, exec, MCP tool hosting, optional headed browser/display); host↔container communication is a **gRPC bridge over Unix Domain Sockets**, not TCP.
- The canonical workspace image is built from `docker/Dockerfile.workspace`; per-bot managed dependencies install into `/data` via `internal/workspacedeps/`.
- `internal/container/` provides the runtime abstraction (`docker`, `containerd`, `apple` adapters). Snapshot/storage semantics differ by backend; do not assume containerd-style snapshot lineage for Docker or archive-backed flows.
- Workspace dependencies (`internal/workspacedeps/`): launcher resolution is read-only — discover existing CLIs without a warm Supermarket cache; chat and device-code login never authorize installation — a Manage-authorized action confirms a frozen recipe revision; App and dependency management only use the bot-owned native workspace; direct Codex/Claude Code also requires a native workspace. Upgrade boundary: `docs/workspace-dependencies-upgrade.md`.
- Bridge layout, image contract, and display stack details: `docs/codebase-map.md`.

## Database Tables

The canonical source of truth for the full PostgreSQL schema is `db/postgres/migrations/0001_init.up.sql`. Table reference by domain: `docs/database.md`.

## Configuration

`config.toml` section reference and the available templates (`conf/`, `devenv/`): `docs/configuration.md`.

## Web Design

Please refer to `./apps/web/AGENTS.md`.
