# Memoh 1.5 Web (`apps/web`) Engineering Guidelines

`@memohai/web` is the React 19 + Vite product frontend (`private: true`, do not add `exports`).

## Inspect Git history before adding or restoring features

Before adding or restoring a feature, you must inspect prior implementations in Git (`git log --stat --diff-filter=D`).
Removed modules include file, diff, document and browser previews, context lifecycle diagnostics, media provider settings and legacy portal features.
Check current design contracts and reuse proven state semantics, interactions and edge-case handling rather than rewriting from scratch.

## 1. Directory Ownership & One-Way Dependencies

Upper layers may only call lower layers (enforced by `eslint.config.mjs`). Do not create global `stores/`, `components/`, `hooks/`, or `utils/`.

| Directory | Responsibility & State | Allowed Dependencies |
|---|---|---|
| `src/application/` | Top-level shell: `wide/` three-column, `compact/` single-screen, router & guards, app-level transient Zustand (`layout`, `shortcuts`) | All layers below + `@memohai/{ui,core}` |
| `src/pages/` | Self-contained pages (`chat/`, `bot-settings/`, `settings/`, `auth/`), container-agnostic | `modules/`, `editions/`, `embeds/`, `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/modules/` | Core business domains (`chat/`, `bots/`); drafts and streaming buffers live in `modules/chat/` | `embeds/`, `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/editions/` | Edition registration layer (`oss/` default; external editions injected via `setActiveEdition`) | `pages/`, `modules/`, `embeds/`, `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/embeds/` | Lazy panels, charts, and file editing state | `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/shared/` | Shared business utilities (Rule of Two) | `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/data/` | Only layer allowed to import `@memohai/sdk`: request headers, error unwrapping, 401 dedupe, WS/SSE, TanStack Query hooks | `infra/`, `@memohai/{sdk,core}` |
| `src/infra/` | Technical glue (BrowserHost, Paraglide i18n, Sentry, file drag guard, tab-isolated storage) | `@memohai/core` |

Horizontal packages:
- `packages/core` (`@memohai/core`): pure TS kernel (`host` / `commands` / `chat-engine`), **no `react` / `react-dom` / DOM**.
- `packages/ui` (`@memohai/ui`): Base UI + Tailwind v4 primitives and shells, **no business code, `@memohai/sdk`, TanStack Query, or Zustand**.

## 2. Edition Injection

- The OSS tree defaults to `ossEdition` and contains zero proprietary code.
- Host apps register custom editions via `setActiveEdition(edition)` from `src/editions/index.ts`.
- Shared code must not branch on edition names; all differences go through the `Edition` interface.

## 3. React Compiler & `useEffect`

- `babel-plugin-react-compiler` and `eslint-plugin-react-hooks` are enabled: avoid manual `useMemo`, `useCallback`, and `React.memo` unless justified by profiling.
- Never use `useEffect` to fetch server data (use TanStack Query in `src/data/`).
- Use Base UI `render` prop, never Radix `asChild`. Consume `@memohai/ui/tokens` semantic tokens instead of hardcoded `#hex` / `rgb()`.
