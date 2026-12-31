/**
 * Framework-free HostBridge contract shared by Web, Desktop (Electron), and future Mobile hosts.
 * Zero React and zero DOM dependencies.
 */

export type EditionId = 'cloud' | 'oss'

export type HostKind = 'browser' | 'desktop' | 'mobile'

export type WsAuthMode = 'cookie' | 'ticket'

export type OsFamily = 'mac' | 'windows' | 'linux' | 'ios' | 'android' | 'unknown'

export interface HostCapabilities {
  /** Managed Cloud desktop build whose server endpoint is fixed by the host. */
  managedServer: boolean
  /** Host can run and report status for an embedded local Memoh runtime. */
  localRuntime: boolean
  /** Host renders native window chrome (e.g. macOS traffic lights inset). */
  nativeWindowChrome: boolean
  /** Host maintains native application/tray menus synchronized with shortcuts. */
  nativeMenus: boolean
  /** Host supports native browser preview panes (Electron BrowserView/WebContentsView). */
  browserPreview: boolean
  /** Host manages native application auto-updates. */
  desktopUpdates: boolean
  /** Host exposes a system tray menu that lists bots. */
  trayBots: boolean
}

export interface HostRuntimeConfig {
  edition: EditionId
  hostKind: HostKind
  /** Data-plane API prefix or absolute URL (default '/api/memoh'). */
  apiBaseUrl: string
  /** Control-plane API prefix or absolute URL (default '/api/v1'). */
  platformApiBaseUrl: string
  /** Real public deployment origin for WS URLs, OAuth callbacks, and invite links. */
  publicOrigin: string
  /** WebSocket auth transport policy ('ticket' for Cloud/Desktop, 'cookie' when same-origin cookie suffices). */
  wsAuthMode: WsAuthMode
  /** Whether data-plane requests require a non-empty team scope header/query. */
  requiresTeamScope: boolean
  osFamily: OsFamily
  capabilities: HostCapabilities
}

export interface HostNotificationPayload {
  title: string
  body?: string
  tag?: string
  botId?: string
  sessionId?: string
  attentionAt?: string
  /** The run notified the user: opening it scrolls to that notice. */
  notice?: boolean
  /** The session is a run of this schedule: opening it reveals the run in the schedule panel. */
  scheduleId?: string
  silent?: boolean
}

// Renderer-only lifecycle. Keep callbacks and cancellation out of the
// serializable payload forwarded to native notification hosts.
export interface HostNotificationActions {
  readonly signal: AbortSignal
  onClick(): void
  onClose(): void
}

export interface HostWindowControl {
  isFullScreen(): Promise<boolean>
  onFullScreenChanged(listener: (fullScreen: boolean) => void): () => void
  setIgnoreMenuShortcuts?(ignore: boolean): Promise<void>
  closeSelf?(): Promise<void>
  setBadgeCount?(count: number): Promise<void>
  onNavigate?(listener: (targetPath: string) => void): () => void
}

export interface HostShortcutsBridge {
  /** Push active keyboard shortcut overrides to native menus (no-op on pure browser hosts). */
  setMenuAccelerators?(overrides: Record<string, string>): Promise<void>
  /** Subscribe to native menu / global host keyboard commands. */
  onKeyboardCommand?(listener: (commandId: string) => void): () => void
}

export interface HostTrayBotItem {
  id: string
  displayName: string
}

export interface HostTrayBridge {
  setTrayBots(bots: HostTrayBotItem[]): Promise<void>
}

export type HostLocalRuntimeStatus =
  | 'disabled'
  | 'connecting'
  | 'connected'
  | 'disconnected'
  | 'stopped'
  | 'error'

export interface HostLocalRuntimeState {
  enabled: boolean
  runtimeId?: string
  runtimeName?: string
  status: HostLocalRuntimeStatus
  deviceName: string
  error?: string
}

export interface HostLocalRuntimeConfig {
  runtimeId: string
  name: string
  key: string
  teamId?: string
}

export interface HostLocalRuntimeBridge {
  getState(): Promise<HostLocalRuntimeState>
  configure(config: HostLocalRuntimeConfig | null): Promise<HostLocalRuntimeState>
  setPaused(paused: boolean): Promise<HostLocalRuntimeState>
  onStateChanged(listener: (state: HostLocalRuntimeState) => void): () => void
}

export type HostUpdateStatus =
  | 'idle'
  | 'checking'
  | 'up-to-date'
  | 'installing'
  | 'downloading'
  | 'downloaded'
  | 'error'
  | 'unavailable'

export interface HostUpdateInfo {
  version: string
  platform: string
  enabled: boolean
}

export interface HostUpdateState {
  status: HostUpdateStatus
  autoUpdate: boolean
  currentVersion: string
  latestVersion: string | null
  progress: number | null
  error: string | null
  releaseNotes: string | null
}

export interface HostUpdateBridge {
  getInfo(): Promise<HostUpdateInfo>
  getState(): Promise<HostUpdateState>
  check(): Promise<HostUpdateState>
  setAutoUpdate(enabled: boolean): Promise<HostUpdateState>
  install(): Promise<HostUpdateState>
  onStateChanged(listener: (state: HostUpdateState) => void): () => void
}

export interface HostBrowserPreviewBounds {
  x: number
  y: number
  width: number
  height: number
}

export interface HostBrowserPreviewSuspension {
  revision: number
  ids: string[]
}

export interface HostBrowserPreviewBridge {
  open(id: string, url: string): Promise<void>
  layout(id: string, bounds: HostBrowserPreviewBounds | null): Promise<void>
  close(id: string): Promise<void>
  suspend(paused: boolean): Promise<HostBrowserPreviewSuspension>
  snapshot(revision: number, id: string): Promise<string>
}

export type HostServerConnectionErrorCode =
  | 'required'
  | 'invalid-url'
  | 'unsupported-protocol'
  | 'timeout'
  | 'unreachable'
  | 'http-error'
  | 'invalid-response'

export type HostServerConnectionResult =
  | { ok: true, baseUrl: string }
  | { ok: false, baseUrl: string, error: HostServerConnectionErrorCode, status?: number }

export type HostServerConnectResult =
  | { ok: true, baseUrl: string, changed: boolean }
  | { ok: false, baseUrl: string, error: HostServerConnectionErrorCode, status?: number }

export interface HostServerStatus {
  baseUrl: string
  publicOrigin: string
  managed: boolean
}

export interface HostServerConnectionBridge {
  /** Deployment origin and API path, without URL credentials. */
  readonly storageScope: string
  getStatus(): Promise<HostServerStatus>
  probe(): Promise<HostServerConnectionResult>
  connect(baseUrl: string): Promise<HostServerConnectResult>
}

export interface HostBridge {
  readonly edition: EditionId
  readonly kind: HostKind
  getRuntimeConfig(): HostRuntimeConfig
  openExternal(url: string): Promise<void>
  notify(payload: HostNotificationPayload, actions?: HostNotificationActions): Promise<void>
  loadRemoteIcon(url: string): Promise<string>
  readonly window: HostWindowControl
  readonly shortcuts: HostShortcutsBridge
  readonly tray?: HostTrayBridge
  readonly localRuntime?: HostLocalRuntimeBridge
  readonly updates?: HostUpdateBridge
  readonly browserPreview?: HostBrowserPreviewBridge
  readonly serverConnection?: HostServerConnectionBridge
}

export interface NavigatorIdentityLike {
  platform?: string
  userAgent?: string
}

export const DEFAULT_HOST_CAPABILITIES: Readonly<HostCapabilities> = Object.freeze({
  managedServer: false,
  localRuntime: false,
  nativeWindowChrome: false,
  nativeMenus: false,
  browserPreview: false,
  desktopUpdates: false,
  trayBots: false,
})

export function normalizeOrigin(rawOrigin?: string): string {
  const trimmed = rawOrigin?.trim() ?? ''
  return trimmed.replace(/\/+$/, '')
}

export function resolvePublicOrigin(configuredOrigin?: string, fallbackOrigin?: string): string {
  const configured = normalizeOrigin(configuredOrigin)
  if (configured) return configured
  return normalizeOrigin(fallbackOrigin)
}

/**
 * Identify the client OS family from a navigator-like identity object.
 * Omitting the argument reads `globalThis.navigator` when present; passing
 * `undefined` explicitly returns `'unknown'`.
 *
 * Mobile families (`android`, `ios`) are checked before `linux` / `mac`
 * because Android UAs contain `Linux` and iOS UAs contain `like Mac OS X`.
 * `/\bwin/i` avoids false-matching `darwin`.
 */
export function detectOsFamily(
  ...args: [navigatorLike?: NavigatorIdentityLike]
): OsFamily {
  const globalNav = (globalThis as { navigator?: NavigatorIdentityLike }).navigator
  const nav = args.length > 0 ? args[0] : globalNav
  const haystack = `${nav?.platform ?? ''} ${nav?.userAgent ?? ''}`
  if (/android/i.test(haystack)) return 'android'
  if (/iphone|ipad|ipod/i.test(haystack)) return 'ios'
  if (/mac/i.test(haystack)) return 'mac'
  if (/\bwin/i.test(haystack)) return 'windows'
  if (/linux/i.test(haystack)) return 'linux'
  return 'unknown'
}

/**
 * Boot-time desktop shell detection. The UA marker survives full-page
 * navigations; the `desktopShell` query param covers the initial shell boot URL.
 */
export function isDesktopShell(search: string, userAgent: string): boolean {
  return new URLSearchParams(search).has('desktopShell')
    || userAgent.includes('MemohCloudDesktop')
}

export function parseSafeHttpUrl(rawUrl: string, errorCode = 'INVALID_EXTERNAL_URL'): string {
  let parsed: URL
  try {
    parsed = new URL(rawUrl)
  } catch {
    throw new Error(errorCode)
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    throw new Error(errorCode)
  }
  return parsed.toString()
}

export function createDefaultRuntimeConfig(
  overrides: Partial<Omit<HostRuntimeConfig, 'capabilities'>> & {
    capabilities?: Partial<HostCapabilities>
  } = {},
): HostRuntimeConfig {
  const edition = overrides.edition ?? 'cloud'
  return {
    edition,
    hostKind: overrides.hostKind ?? 'browser',
    apiBaseUrl: overrides.apiBaseUrl?.trim() || '/api/memoh',
    platformApiBaseUrl: overrides.platformApiBaseUrl?.trim() || '/api/v1',
    publicOrigin: normalizeOrigin(overrides.publicOrigin),
    wsAuthMode: overrides.wsAuthMode ?? (edition === 'oss' ? 'cookie' : 'ticket'),
    requiresTeamScope: overrides.requiresTeamScope ?? edition !== 'oss',
    osFamily: overrides.osFamily ?? 'unknown',
    capabilities: {
      ...DEFAULT_HOST_CAPABILITIES,
      ...overrides.capabilities,
    },
  }
}

export function createNoopHostBridge(
  configOverrides?: Parameters<typeof createDefaultRuntimeConfig>[0],
): HostBridge {
  const config = createDefaultRuntimeConfig(configOverrides)
  return {
    edition: config.edition,
    kind: config.hostKind,
    getRuntimeConfig: () => config,
    openExternal: async (url: string) => {
      parseSafeHttpUrl(url)
    },
    notify: async () => {},
    loadRemoteIcon: async (url: string) => parseSafeHttpUrl(url),
    window: {
      isFullScreen: async () => false,
      onFullScreenChanged: () => () => {},
      setIgnoreMenuShortcuts: async () => {},
      closeSelf: async () => {},
      setBadgeCount: async () => {},
      onNavigate: () => () => {},
    },
    shortcuts: {
      setMenuAccelerators: async () => {},
      onKeyboardCommand: () => () => {},
    },
  }
}
