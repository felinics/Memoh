# Desktop App (apps/desktop)

## Overview

`@memohai/desktop` is the Memoh Electron Desktop client for a self-hosted Memoh server. It reuses the React 19 product UI, TanStack Router/Query
data layer, Paraglide i18n, and `@memohai/ui` design tokens from `@memohai/web`
through `@memohai/web/desktop-entry`, while owning the native Electron shell:
windows, tray, native menus, keyboard command ownership, preload IPC, and the
`HostBridge` adapter.

Desktop does not start a local server, package database files, embed Qdrant, or
install a companion CLI. It embeds the `@memohai/runtime` SDK so the Electron
main process can connect this computer to the hosted server as a trusted Remote
Runtime. Use `MEMOH_DESKTOP_BASE_URL` to point the app at the target server. The
default dev target is `http://localhost:18080`.

## Tech Stack

| Category | Technology |
|----------|-----------|
| Shell | Electron 42 |
| Bundler | electron-vite 4 |
| Renderer | React 19 + React Compiler + Vite 8 + Tailwind CSS 4 |
| Packager | electron-builder 26 |
| Reused packages | `@memohai/web`, `@memohai/ui`, `@memohai/core`, `@memohai/sdk`, `@memohai/icon`, `@memohai/config`, `@memohai/runtime` |
| Type checking | TypeScript (`tsc --noEmit`) |

## Directory Structure

```
apps/desktop/
├── electron.vite.config.ts        # main / preload / renderer Vite config
├── electron-builder.yml           # single Desktop package config
├── package.json
├── scripts/
│   ├── build.mjs                  # env + signing + electron-vite + electron-builder
│   └── build-icons.mjs            # checked-in app/tray icon generator
├── src/
│   ├── main/index.ts              # Electron main process and IPC handlers
│   ├── main/remote-runtime.ts     # safeStorage-backed Remote Runtime lifecycle
│   ├── preload/index.ts           # typed renderer bridge
│   ├── preload/global.d.ts        # renderer API typings
│   ├── shared/                    # narrow structured-clone IPC types & core command re-exports
│   └── renderer/
│       ├── index.html             # renderer HTML shell (#root)
│       └── src/
│           ├── main.tsx           # React 19 renderer bootstrap
│           ├── desktop-host-bridge.ts # Electron HostBridge (@memohai/core/host) adapter
│           ├── renderer-navigation.ts # main -> renderer navigation allowlist
│           ├── connect/           # self-hosted ConnectServer.tsx + navigation helpers
│           └── not-found/         # desktop NotFound.tsx fallback
├── resources/
│   ├── icon.png
│   └── tray-icon.png
└── build/                         # packager input icons
```

## Reuse from @memohai/web

The renderer consumes `@memohai/web` exclusively through its minimal desktop
entrypoint export (`@memohai/web/desktop-entry`, backed by
`apps/web/src/desktop-entry.tsx`):

- `mountDesktopWebApp(...)` / `DesktopWebRoot` — installs the Electron
  `HostBridge` via `setBrowserHost(host)` before rendering, creates the
  memory-history TanStack Router with optional `/connect` and `/not-found`
  routes, configures relative `/api` transport, and wires
  menu accelerator sync, keyboard commands, window navigate events, live tray
  bot sync, and macOS traffic-light fullscreen state.
- Shared helpers for Desktop-only routes (`ConnectServer.tsx`, `NotFound.tsx`):
  `DotMatrixBg`, `useMessages`, `getMessages`, `markAppEntryAnimation`,
  `notifyAuthSessionCleared`, `invalidateAccessSessionCache`, `setupApiClient`,
  and return-to sanitization helpers.

Do not import `apps/web/src/main.tsx` directly. Desktop owns its own bootstrap
(`src/renderer/src/main.tsx`) so it can construct `createDesktopHostBridge(...)`
from preload IPC, register `setBrowserHost(...)` before the first request or
render, and run the unmanaged server-connection gate without affecting the Web
bundle.

## HostBridge Contract

`src/renderer/src/desktop-host-bridge.ts` implements `HostBridge` from
`@memohai/core/host` over `window.api.desktop` and `window.api.window`:

- `kind: 'desktop'`, `edition: 'oss'`. Route `/api` through the protocol handler and open WebSockets on the configured server.
- Capabilities: `managedServer`, `localRuntime`, `nativeWindowChrome` (macOS),
  `nativeMenus`, `browserPreview`, `desktopUpdates`, and `trayBots`.
- Sub-bridges: `window`, `shortcuts`, `tray`, `localRuntime`, `updates`,
  `browserPreview`, and `serverConnection`.

UI components in `apps/web` (`AboutCard`, `RuntimesSettingsPage`,
`KeyboardShortcutsDialog`, `LoginPage`, etc.) consume these capabilities
exclusively via `getBrowserHost()` without importing Electron.

## Main Process

`src/main/index.ts` owns:

- app identity and single-instance behavior
- BrowserWindow creation and macOS chrome (`titleBarStyle: 'hidden'`)
- tray creation and dock/menu focus behavior
- native menu accelerators synchronized from the renderer
- external URL handling
- renderer `/api` proxy target via `MEMOH_DESKTOP_BASE_URL`
- encrypted Remote Runtime configuration and `RuntimeSession` lifecycle
- sandboxed `WebContentsView` browser preview IPC (`desktop:browser-preview:*`)

Browser Preview uses a sandboxed `WebContentsView` for top-level
SameSite cookie isolation. The preload/main IPC, `HostBridge.browserPreview`,
and the React 19 `WebContentsView` layout coordinator in
`apps/web/src/embeds/browser/native-preview-coordinator.ts` (consumed by
`BrowserPreviewEmbed`) are wired end-to-end, while non-desktop hosts fall back
to an iframe.

The preload bridge is the only renderer API surface for Electron/main-process
behavior. Keep it small and typed in both `src/preload/index.ts` and
`src/preload/global.d.ts`.

Remote Runtime IPC is intentionally narrower than the SDK: the renderer may
only read status, pass `{ runtimeId, name, key, teamId? } | null`, or pause
and resume with a boolean. Server URL, workspace base, OS device name,
localhost policy, filesystem paths, and commands are owned by Main. Do not add
IPC for local database auth, project-folder picking, server lifecycle,
arbitrary filesystem/command access, or CLI installation.

### API transport security

`protocol.ts` forwards packaged renderer `/api/*` requests through
`api-transport.ts`. Only this
main-process transport may call `session.defaultSession.fetch` for authenticated
API requests. It pins the configured HTTP(S) deployment origin and `/api/` path
prefix, sets the upstream Origin and Fetch Metadata, forwards bearer authorization, and rejects redirects.

`protocol.ts` owns the session's **single** `webRequest.onBeforeRequest`
listener: custom-protocol API requests require both the requesting frame and its
top frame to have the browser-reported `memoh-app://app` security origin.
Forwarding responses strip `Set-Cookie`.

## Renderer Rules

- React 19 + React Compiler (`babel-plugin-react-compiler`): avoid unnecessary
  manual `useMemo` / `useCallback` / `React.memo`; extract `try/finally` async
  handlers out of components.
- `@memohai/ui` (Base UI `render` prop) and semantic design tokens ONLY — zero
  hardcoded `#hex` or `rgb()` colors in renderer source.
- Composer-First Entry: do not block the first render on a startup server probe;
  unmanaged self-hosted builds probe asynchronously after mount.

## Commands

```bash
pnpm --filter @memohai/desktop dev
pnpm --filter @memohai/desktop typecheck
pnpm --filter @memohai/desktop build:dir
pnpm --filter @memohai/desktop build
```

`build:dir` is the CI smoke path for an unpacked app. Packaged output goes to
`apps/desktop/dist/`.

## Packaging Rules

`electron-builder.yml` is the only Desktop packaging config. The product name is
`Memoh`, and packaged resources should only include the Electron application,
icons, compiled app bundles, and the `@memohai/runtime` JavaScript SDK/proto used
by Main. Build the Runtime package before Desktop and keep `bridge.proto`
unpacked for the gRPC loader.

`scripts/build.mjs` owns build-time environment loading and signing setup.
Process/CI values override `apps/desktop/.env`; it always passes
`--publish never`. A configured `MEMOH_DESKTOP_UPDATE_BASE_URL` enables generic
update metadata and the native updater.

## Icons

Checked-in icons live in `build/` and `resources/`. Regenerate them only when the
brand mark changes:

```bash
pnpm --filter @memohai/desktop icons
```
