# Memoh Web (`apps/web`) Engineering Guidelines

`@memohai/web` is the React 19 + Vite product frontend (`private: true`, do not add `exports`).

## Look for prior implementations before adding or restoring features

This app was cut down heavily around the turn of 2027. A feature missing from the current tree may well have existed before.
Removed parts include terminal, usage and announcement screens with their copy, file, diff, document and browser previews, the workspace right panel, charts, generative UI, multi-bot management, context lifecycle diagnostics, media provider settings and legacy portal features.

1. Check that the current backend supports the feature.
2. Find the old code. `git log --stat --diff-filter=D -- apps/web` lists deleted files, and `git log -S'<keyword>' -- apps/web` finds removed lines and copy. The original 1.0 client lives in [`felinics/Memoh`](https://github.com/felinics/Memoh).
3. Check current design contracts, then reuse proven state semantics, interactions and edge-case handling instead of rewriting from scratch. Bring back only what the feature needs.

## 1. Directory Ownership & One-Way Dependencies

Upper layers may only call lower layers (enforced by the root `eslint.config.mjs`). Do not create global `stores/`, `components/`, `hooks/`, or `utils/`.

| Directory | Responsibility & State | Allowed Dependencies |
|---|---|---|
| `src/application/` | Top-level shell: `wide/` three-column, `compact/` single-screen, router & guards, app-level transient Zustand (`layout`, `shortcuts`) | All layers below + `@memohai/{ui,core}` |
| `src/pages/` | Self-contained pages (`chat/`, `settings/`, `auth/`), container-agnostic | `modules/`, `editions/`, `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/modules/` | Core business domains (`chat/`), including drafts and streaming buffers | `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/editions/` | Edition registration layer (`oss/` default; external editions injected via `setActiveEdition`) | `pages/`, `modules/`, `shared/`, `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/shared/` | Shared business utilities (Rule of Two) | `data/`, `infra/`, `@memohai/{ui,core}` |
| `src/data/` | Request headers, error unwrapping, 401 dedupe, WS/SSE, TanStack Query hooks | `infra/`, `@memohai/core` |
| `src/infra/` | Technical glue (BrowserHost, Paraglide i18n, Sentry, file drag guard, tab-isolated storage) | `@memohai/core` |

Horizontal packages:
- `packages/core` (`@memohai/core`): pure TS kernel (`host` / `commands` / `chat-engine`), **no `react` / `react-dom` / DOM**.
- `packages/ui` (`@memohai/ui`): Base UI + Tailwind v4 primitives and shells, **no business code, TanStack Query, or Zustand**.

## 2. Edition Injection

- The OSS tree defaults to `ossEdition` and contains zero proprietary code.
- Host apps register custom editions via `setActiveEdition(edition)` from `src/editions/index.ts`.
- Shared code must not branch on edition names; all differences go through the `Edition` interface.

## 3. React Compiler & `useEffect`

- `babel-plugin-react-compiler` and `eslint-plugin-react-hooks` are enabled: avoid manual `useMemo`, `useCallback`, and `React.memo` unless justified by profiling.
- Never use `useEffect` to fetch server data (use TanStack Query in `src/data/`).
- Use Base UI `render` prop, never Radix `asChild`. Consume `@memohai/ui/tokens` semantic tokens instead of hardcoded `#hex` / `rgb()`.
