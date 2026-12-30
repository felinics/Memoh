import { loadRemoteIcon } from './remote-icon'
import {
  app,
  Menu,
  nativeTheme,
  Notification,
  shell,
  BrowserWindow,
  ipcMain,
  nativeImage,
  safeStorage,
  session,
  Tray,
  screen,
  type BrowserWindowConstructorOptions,
  type IpcMainInvokeEvent,
  type MenuItemConstructorOptions,
} from 'electron'
import { join } from 'node:path'
import { chmodSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { homedir, hostname } from 'node:os'
import { electronApp, is } from '@electron-toolkit/utils'
import iconPng from '../../resources/icon.png?asset'
import trayIconPng from '../../resources/tray-icon.png?asset'
import { acceleratorForCommand, appKeyboardCommands, type AppKeyboardCommand } from '../shared/keyboard-commands'
import { attachMenuShortcutOwnership } from './menu-shortcuts'
import { dispatchFocusedWindowCommand } from './window-commands'
import { confirmDiscardChanges, confirmWindowLeave } from './window-leave'
import {
  createRendererNavigationQueue,
  RENDERER_NAVIGATION_READY_CHANNEL,
} from './window-navigation'
import { createAttentionNotifications } from './attention-notifications'
import { attachDevelopmentWindowShortcuts } from './window-shortcuts'
import { macWindowChromeOptions } from './window-chrome'
import {
  maybeSelfInstallMacOS,
  shouldPromptRunningInstall,
  showQuitRunningInstancePromptDetached,
} from './self-install'
import { maybePromptAppleSiliconBuild } from './arch-check'
import { installMainProcessErrorHandlers } from './main-process-errors'
import { desktopMenuStrings, resolveMainLocale } from './desktop-locale'
import { DesktopRemoteRuntimeManager } from './remote-runtime'
import { createUtilityRuntimeSession } from './runtime-utility-session'
import {
  assertTrustedIpcSender,
  isAllowedMainFramePermissionCheck,
  isAllowedMainFramePermissionRequest,
  isTrustedRendererUrl,
  type RendererTrustOptions,
} from './renderer-trust'
import { attachGuestWindowOpenGuard, createExternalWindowOpenHandler, isInternalAppApiUrl, normalizeExternalUrl, resolveNavigationGuardAction } from './external-links'
import { registerDesktopUpdates, installDesktopUpdate, installDesktopUpdateOnQuit, recoverDesktopUpdate } from './updates'
import {
  APP_ORIGIN,
  abortLiveUpstreamRequests,
  installAppProtocol,
  originOf,
  registerAppSchemePrivileges,
  resolveUpstreamTarget,
} from './protocol'
import {
  normalizeBaseUrl,
  normalizeServerInput,
  probeServerBaseUrl,
  resolveDesktopBaseUrl,
  type ServerConnectResult,
  type ServerConnectionResult,
} from '../shared/server-connection'
import type { DesktopRuntimeConfig } from '../shared/remote-runtime'
import { DesktopBrowserPreviews } from './browser-preview'

const browserPreviews = new DesktopBrowserPreviews()

const DESKTOP_PRODUCT_NAME = 'Memoh'
const DEFAULT_BASE_URL = is.dev ? 'http://localhost:18082' : 'http://localhost:8082'
const guardedExternalLinkWebContents = new WeakSet<Electron.WebContents>()

// Must run before anything resolves `app.getPath('userData')`.
app.setName(DESKTOP_PRODUCT_NAME)
// Right after setName so the error log lands under the Memoh logs directory,
// and before anything that can throw asynchronously.
installMainProcessErrorHandlers()

// 必须早于 app ready:此后 Electron 会用默认(受限、不能 fetch/不能流式)权限
// 注册该 scheme,protocol.handle 再怎么装都拿不到需要的能力。
registerAppSchemePrivileges()

const hasSingleInstanceLock = app.requestSingleInstanceLock()
// 例外:第二实例若是一次 DMG 安装/更新尝试(打包态、不在 /Applications、
// 与已装版本不同),静默退出会把更新意图无声吞掉 —— 需要提示用户退出旧版。
const pendingInstallConflictPrompt = !hasSingleInstanceLock && shouldPromptRunningInstall()
if (!hasSingleInstanceLock) {
  // 经 LaunchServices 拉起的锁失败实例永远等不到 ready(实测 isReady 一直
  // 为 false),Electron dialog 在 ready 前又不可用 —— 提示交给独立的
  // osascript 进程显示(它在本进程退出后仍存活),本进程随即退出。
  if (pendingInstallConflictPrompt) showQuitRunningInstancePromptDetached()
  app.quit()
}

const CHAT_DEFAULTS = { width: 1280, height: 800, minWidth: 960, minHeight: 600 }
type WindowDefaults = {
  width: number
  height: number
  minWidth: number
  minHeight: number
}
type StoredWindowState = {
  width?: number
  height?: number
  maximized?: boolean
}
type StoredWindowStates = {
  chat?: StoredWindowState
}
type TrayBot = {
  id: string
  displayName: string
}
type TraySettingsKey = keyof ReturnType<typeof desktopMenuStrings>['traySettingsLabels']
type TraySettingsItem = {
  key: TraySettingsKey
  target: string
}

let chatWindow: BrowserWindow | null = null
const rendererNavigation = createRendererNavigationQueue()
const attentionNotifications = createAttentionNotifications({
  show(payload, onClick) {
    if (!Notification.isSupported()) return null
    const notification = new Notification({ title: payload.title, body: payload.body })
    notification.on('click', onClick)
    notification.show()
    return () => notification.close()
  },
  navigate(path) {
    if (!chatWindow || chatWindow.isDestroyed()) chatWindow = createChatWindow()
    if (chatWindow.isMinimized()) chatWindow.restore()
    chatWindow.show()
    chatWindow.focus()
    rendererNavigation.dispatch(chatWindow, path)
  },
})
let menuShortcuts: ReturnType<typeof attachMenuShortcutOwnership> | null = null
let appTray: Tray | null = null
let trayUpdateVersion: string | null = null
let isQuitting = false
let windowStatesCache: StoredWindowStates | null = null
let profileBaseUrlCache: string | null = null
let sessionBaseUrlOverride = ''
let rendererBaseUrl = ''
let remoteRuntimeManager: DesktopRemoteRuntimeManager | null = null
let quitCleanupFinished = false
let quitCleanupPromise: Promise<void> | null = null

function windowStatePath(): string {
  return join(app.getPath('userData'), 'window-state.json')
}

function readWindowStates(): StoredWindowStates {
  if (windowStatesCache) return windowStatesCache
  const path = windowStatePath()
  if (!existsSync(path)) {
    windowStatesCache = {}
    return windowStatesCache
  }
  try {
    const parsed = JSON.parse(readFileSync(path, 'utf8')) as StoredWindowStates
    windowStatesCache = typeof parsed === 'object' && parsed !== null ? parsed : {}
  } catch (error) {
    console.error('failed to read desktop window state', error)
    windowStatesCache = {}
  }
  return windowStatesCache
}

function writeWindowState(state: StoredWindowState): void {
  const states = {
    ...readWindowStates(),
    chat: state,
  }
  windowStatesCache = states
  mkdirSync(app.getPath('userData'), { recursive: true })
  writeFileSync(windowStatePath(), `${JSON.stringify(states, null, 2)}\n`, { mode: 0o600 })
}

function clampWindowDimension(raw: unknown, fallback: number, minimum: number, maximum: number): number {
  const value = typeof raw === 'number' && Number.isFinite(raw) ? Math.round(raw) : fallback
  return Math.min(Math.max(value, minimum), maximum)
}

function rememberedWindowOptions(defaults: WindowDefaults): BrowserWindowConstructorOptions {
  const state = readWindowStates().chat ?? {}
  const area = screen.getPrimaryDisplay().workAreaSize
  const maxWidth = Math.max(defaults.minWidth, area.width)
  const maxHeight = Math.max(defaults.minHeight, area.height)
  return {
    ...defaults,
    width: clampWindowDimension(state.width, defaults.width, defaults.minWidth, maxWidth),
    height: clampWindowDimension(state.height, defaults.height, defaults.minHeight, maxHeight),
  }
}

function attachWindowStatePersistence(window: BrowserWindow, defaults: WindowDefaults): void {
  let timer: ReturnType<typeof setTimeout> | null = null
  const save = (): void => {
    if (window.isDestroyed()) return
    const bounds = window.isMaximized() ? window.getNormalBounds() : window.getBounds()
    const area = screen.getDisplayMatching(window.getBounds()).workAreaSize
    const maxWidth = Math.max(defaults.minWidth, area.width)
    const maxHeight = Math.max(defaults.minHeight, area.height)
    writeWindowState({
      width: clampWindowDimension(bounds.width, defaults.width, defaults.minWidth, maxWidth),
      height: clampWindowDimension(bounds.height, defaults.height, defaults.minHeight, maxHeight),
      maximized: window.isMaximized(),
    })
  }
  const scheduleSave = (): void => {
    if (timer) clearTimeout(timer)
    timer = setTimeout(save, 300)
  }

  window.on('resize', scheduleSave)
  window.on('maximize', save)
  window.on('unmaximize', save)
  window.on('close', save)
  window.on('closed', () => {
    if (timer) clearTimeout(timer)
  })
}

function restoreWindowMaximized(window: BrowserWindow): void {
  if (readWindowStates().chat?.maximized) {
    window.maximize()
  }
}

function desktopProfilePath(): string {
  return join(app.getPath('userData'), 'remote-profile.json')
}

// Every forwarded /api request resolves the upstream base URL, so the profile
// is read from disk once and then served from memory; this process is its only
// writer.
function readProfileBaseUrl(): string {
  if (profileBaseUrlCache !== null) return profileBaseUrlCache
  const path = desktopProfilePath()
  if (!existsSync(path)) {
    profileBaseUrlCache = ''
    return ''
  }
  try {
    const parsed = JSON.parse(readFileSync(path, 'utf8')) as { baseUrl?: unknown }
    profileBaseUrlCache = typeof parsed.baseUrl === 'string' && parsed.baseUrl.trim()
      ? normalizeBaseUrl(parsed.baseUrl)
      : ''
  } catch (error) {
    console.error('failed to read remote desktop profile', error)
    profileBaseUrlCache = ''
  }
  return profileBaseUrlCache
}

function writeProfileBaseUrl(baseUrl: string): void {
  mkdirSync(app.getPath('userData'), { recursive: true })
  const path = desktopProfilePath()
  writeFileSync(path, `${JSON.stringify({ baseUrl }, null, 2)}\n`, { mode: 0o600 })
  chmodSync(path, 0o600)
  profileBaseUrlCache = normalizeBaseUrl(baseUrl)
}

function getDesktopApiBaseUrl(): string {
  return resolveDesktopBaseUrl({
    session: sessionBaseUrlOverride,
    // Bracket access is deliberate: electron-vite must leave this as a real
    // launch-time environment lookup instead of replacing it during build.
    desktop: process.env['MEMOH_DESKTOP_BASE_URL'],
    build: process.env.MEMOH_DESKTOP_BUILD_BASE_URL,
    proxy: process.env.MEMOH_WEB_PROXY_TARGET,
    vite: process.env.VITE_API_URL,
    profile: is.dev && process.env.ELECTRON_RENDERER_URL ? '' : readProfileBaseUrl(),
    fallback: DEFAULT_BASE_URL,
  })
}

function upstreamBaseUrl(): string {
  return getDesktopApiBaseUrl().replace(/\/api$/, '')
}

function upstreamOrigin(): string {
  return originOf(upstreamBaseUrl())
}


function getDesktopServerStatus() {
  const baseUrl = getDesktopApiBaseUrl()
  return {
    baseUrl,
    publicOrigin: upstreamOrigin(),
    managed: Boolean(
      (is.dev && process.env.ELECTRON_RENDERER_URL)
      || process.env['MEMOH_DESKTOP_BASE_URL']?.trim()
      || process.env.MEMOH_DESKTOP_BUILD_BASE_URL?.trim()
      || process.env.MEMOH_WEB_PROXY_TARGET?.trim()
      || process.env.VITE_API_URL?.trim(),
    ),
  }
}

async function probeConfiguredServer(): Promise<ServerConnectionResult> {
  return probeServerBaseUrl(getDesktopApiBaseUrl())
}

async function connectToServer(rawBaseUrl: unknown): Promise<ServerConnectResult> {
  const previousBaseUrl = getDesktopApiBaseUrl()
  if (getDesktopServerStatus().managed) return { ok: false, baseUrl: previousBaseUrl, error: 'invalid-url' }
  const normalized = normalizeServerInput(rawBaseUrl)
  if (!normalized.ok) return normalized
  const result = await probeServerBaseUrl(normalized.baseUrl)
  if (!result.ok) return result
  writeProfileBaseUrl(result.baseUrl)
  sessionBaseUrlOverride = result.baseUrl
  const changed = result.baseUrl !== previousBaseUrl
  if (changed) {
    abortLiveUpstreamRequests('server changed')
    await remoteRuntimeManager?.restore()
  }
  return {
    ...result,
    changed,
  }
}

function finishQuitCleanup(): Promise<void> {
  if (quitCleanupPromise) return quitCleanupPromise
  // Once confirmed, do not accept new edits while shutdown or the installer
  // waits for the runtime. A failed installation re-enables the same window.
  chatWindow?.setEnabled(false)
  quitCleanupPromise = (remoteRuntimeManager?.stop() ?? Promise.resolve())
    .catch(error => console.warn('failed to stop desktop runtime during quit', error))
    .then(() => {
      quitCleanupFinished = true
    })
  return quitCleanupPromise
}

async function requestQuit(): Promise<void> {
  if (!await confirmWindowLeave(chatWindow)) return
  isQuitting = true
  await finishQuitCleanup()
  if (!await installDesktopUpdateOnQuit() && quitCleanupFinished) app.quit()
}

app.on('before-quit', (event) => {
  if (quitCleanupFinished) return
  event.preventDefault()
  if (!quitCleanupPromise) void requestQuit()
})

function applyExternalLinkHandler(window: BrowserWindow): void {
  attachExternalLinkGuards(window.webContents)
}

function productionRendererEntry(): string {
  return join(__dirname, '../renderer/index.html')
}

function rendererTrustOptions(): RendererTrustOptions {
  return {
    devBaseUrl: is.dev ? process.env.ELECTRON_RENDERER_URL : undefined,
    productionEntry: productionRendererEntry(),
    hostedOrigin: APP_ORIGIN,
  }
}

function isTrustedRendererNavigation(url: string): boolean {
  return isTrustedRendererUrl(url, rendererTrustOptions())
}

function assertTrustedRenderer(event: IpcMainInvokeEvent): void {
  const senderWindow = BrowserWindow.fromWebContents(event.sender)
  const senderFrame = event.senderFrame
  assertTrustedIpcSender(
    {
      hasChatWindow: Boolean(chatWindow),
      isChatWindowSender: Boolean(chatWindow && senderWindow === chatWindow),
      hasSenderFrame: Boolean(senderFrame),
      isMainFrame: Boolean(senderFrame && senderFrame === event.sender.mainFrame),
      senderUrl: senderFrame?.url ?? '',
    },
    rendererTrustOptions(),
  )
}

const openExternalFromWindowOpen = (url: string): Promise<void> =>
  shell.openExternal(url).catch(error => console.error('failed to open external URL', url, error))
const warnBlockedWindowOpen = (url: string): void => console.warn('blocked unsupported window.open URL', url)

function resolveInternalApiDownloadUrl(rawURL: string): string | null {
  const devOrigin = is.dev && process.env.ELECTRON_RENDERER_URL
    ? originOf(process.env.ELECTRON_RENDERER_URL)
    : ''
  const allowedOrigins = devOrigin ? [APP_ORIGIN, devOrigin] : [APP_ORIGIN]
  if (!isInternalAppApiUrl(rawURL, allowedOrigins)) return null
  try {
    const parsed = new URL(rawURL)
    if (originOf(rawURL) === APP_ORIGIN) {
      return resolveUpstreamTarget(rendererBaseUrl, parsed.pathname, parsed.search)
    }
    return parsed.href
  } catch {
    return null
  }
}

function attachExternalLinkGuards(webContents: Electron.WebContents): void {
  if (guardedExternalLinkWebContents.has(webContents)) return
  guardedExternalLinkWebContents.add(webContents)

  const externalWindowOpenHandler = createExternalWindowOpenHandler(openExternalFromWindowOpen, warnBlockedWindowOpen)
  webContents.setWindowOpenHandler((details) => {
    if (webContents === chatWindow?.webContents) {
      const downloadUrl = resolveInternalApiDownloadUrl(details.url)
      if (downloadUrl) {
        webContents.downloadURL(downloadUrl)
        return { action: 'deny' }
      }
    }
    return externalWindowOpenHandler(details)
  })

  // `will-navigate` only ever fires for the main frame, but `will-redirect` fires
  // for every frame — so this handler must check `isMainFrame` itself. Without it,
  // a 3xx from a page embedded in the workspace browser panel's <iframe> is read as
  // an untrusted top-level navigation, and the panel pops out into the OS browser.
  const guardNavigation = (
    details: Electron.Event & { url?: string, isMainFrame?: boolean },
    url: string,
  ): void => {
    const targetURL = details.url ?? url
    const isMainFrame = details.isMainFrame ?? true

    if (isMainFrame && webContents === chatWindow?.webContents) {
      const downloadUrl = resolveInternalApiDownloadUrl(targetURL)
      if (downloadUrl) {
        details.preventDefault()
        webContents.downloadURL(downloadUrl)
        return
      }
    }

    const action = resolveNavigationGuardAction({
      url: targetURL,
      isMainFrame,
      isTrustedRenderer: isTrustedRendererNavigation(targetURL),
    })
    if (action.kind === 'allow') return
    details.preventDefault()
    if (action.kind === 'block') {
      console.warn('blocked untrusted navigation URL', action.url)
      return
    }
    void shell.openExternal(action.url).catch((error) => {
      console.error('failed to open external navigation URL', action.url, error)
    })
  }
  webContents.on('will-navigate', guardNavigation)
  webContents.on('will-redirect', guardNavigation)
  webContents.on('will-frame-navigate', (details) => {
    if (details.isMainFrame) return
    let frameUrl = ''
    let initiatorUrl = ''
    const ancestorFrameUrls: string[] = []
    try {
      frameUrl = details.frame?.url ?? ''
      for (let p = details.frame?.parent, d = 0; p && p !== webContents.mainFrame && d < 16; p = p.parent, d++) {
        ancestorFrameUrls.push(p.url ?? '')
      }
    } catch { /* detached frame */ }
    try { initiatorUrl = details.initiator?.url ?? '' } catch { /* detached initiator */ }
    const action = resolveNavigationGuardAction({
      url: details.url,
      isMainFrame: false,
      isTrustedRenderer: isTrustedRendererNavigation(details.url),
      frameUrl,
      initiatorUrl,
      ancestorFrameUrls,
    })
    if (action.kind === 'allow') return
    details.preventDefault()
    if (action.kind === 'block') console.warn('blocked untrusted subframe navigation URL', action.url)
    else void shell.openExternal(action.url).catch(err => console.error('failed to open external subframe navigation URL', action.url, err))
  })
}

async function openExternalUrl(rawURL: unknown): Promise<void> {
  const external = normalizeExternalUrl(rawURL)
  if (!external.supported) {
    const blockedURL = external.url || String(rawURL ?? '')
    console.warn('blocked unsupported external URL', blockedURL)
    throw new Error(`Unsupported external URL: ${blockedURL || 'empty URL'}`)
  }
  await shell.openExternal(external.url)
}

function loadRendererEntry(window: BrowserWindow, entry: 'index'): void {
  const base = process.env.ELECTRON_RENDERER_URL
  if (is.dev && base) {
    // dev 走 vite dev server(它自带 /api 代理),不经 memoh-app://。
    window.loadURL(`${base}/${entry}.html`)
    return
  }
  // 打包形态:同一份 out/renderer 产物,改由 memoh-app:// 供应而不是 loadFile。
  // 换供应方式的原因是会话凭据 —— 见文件顶部说明。渲染层用 memory history,
  // 路径不参与路由,所以这里只加载源根;要落到具体页面走 IPC
  // (rendererNavigation.dispatch),不能靠 URL。
  void window.loadURL(`${APP_ORIGIN}/`)
}

function createTrayIcon(): Electron.NativeImage {
  const image = nativeImage.createFromPath(trayIconPng)
  if (process.platform === 'darwin') {
    const trayImage = image.resize({ width: 18, height: 18 })
    trayImage.setTemplateImage(true)
    return trayImage
  }
  return image.resize({ width: 24, height: 24 })
}

function revealChatWindow(): void {
  const window = ensureChatWindow()
  focusWindow(window)
}

function openBotWorkspace(botId: string): void {
  const id = botId.trim()
  if (!id) return
  const window = ensureChatWindow()
  focusWindow(window)
  const target = `/@${encodeURIComponent(id)}`
  rendererNavigation.dispatch(window, target)
}

// Mirrors the 1.5 SettingsOverlay sidebar: same order, labels, and groups,
// one separator per group. Legacy aliases (/settings/people, /settings/profile,
// /settings/keyboard) also remain supported by the renderer's route normalizer.
const SETTINGS_TRAY_GROUPS: TraySettingsItem[][] = [
  [
    { key: 'providers', target: '/settings/providers' },
    { key: 'runtimes', target: '/settings/runtimes' },
    { key: 'supermarket', target: '/settings/supermarket' },
  ],
  [
    { key: 'usage', target: '/settings/usage' },
  ],
  [
    { key: 'account', target: '/settings/account' },
    { key: 'appearance', target: '/settings/appearance' },
    { key: 'keyboard', target: '/settings/keyboard' },
    { key: 'about', target: '/settings/about' },
  ],
]

function openSettingsRoute(target?: string): void {
  const window = ensureChatWindow()
  focusWindow(window)
  if (target?.startsWith('/settings')) {
    rendererNavigation.dispatch(window, target)
  }
}

function openMemohSettings(): void {
  openSettingsRoute('/settings')
}

function quitFromTray(): void {
  app.quit()
}

function buildTrayMenu(bots: TrayBot[] = []): Electron.Menu {
  const strings = desktopMenuStrings()
  const botItems: MenuItemConstructorOptions[] = bots.length > 0
    ? bots.map((bot) => ({
        label: bot.displayName,
        click: () => openBotWorkspace(bot.id),
      }))
    : [{ label: strings.noBots, enabled: false }]
  const updateItems: MenuItemConstructorOptions[] = trayUpdateVersion === null ? [] : [
    {
      label: strings.restartToUpdate(trayUpdateVersion),
      click: () => { void installDesktopUpdate() },
    },
    { type: 'separator' },
  ]

  return Menu.buildFromTemplate([
    {
      label: strings.showApp,
      click: revealChatWindow,
    },
    ...updateItems,
    { type: 'separator' },
    {
      label: strings.bots,
      enabled: false,
    },
    ...botItems,
    { type: 'separator' },
    {
      label: strings.settings,
      submenu: [
        {
          label: strings.allSettings,
          click: () => openSettingsRoute('/settings'),
        },
        ...SETTINGS_TRAY_GROUPS.flatMap((group): MenuItemConstructorOptions[] => [
          { type: 'separator' },
          ...group.map((item) => ({
            label: strings.traySettingsLabels[item.key],
            click: () => openSettingsRoute(item.target),
          })),
        ]),
      ],
    },
    { type: 'separator' },
    {
      label: desktopRuntimeTrayLabel(),
      enabled: false,
    },
    { type: 'separator' },
    {
      // 与 self-install.ts 的"请先退出"提示文案保持一致。
      label: strings.quitApp,
      click: quitFromTray,
    },
  ])
}

function desktopRuntimeTrayLabel(): string {
  const strings = desktopMenuStrings()
  const locale = resolveMainLocale()
  const state = remoteRuntimeManager?.runtimeState()
  if (!state?.enabled) return strings.computerAccessOff
  // A stopped session with a stored credential is a computer the user paused.
  const status = state.status === 'stopped' ? 'paused' : state.status
  const label = strings.runtimeStatus(status)
  const sep = locale === 'en' ? ': ' : '：'
  return `${state.runtimeName || strings.computerAccessLabel}${sep}${label}`
}

// The main process has no credentials of its own, so it never fetches bots
// from the server. The renderer — which owns the authenticated SDK session —
// pushes its bot list over `desktop:set-tray-bots`; main keeps the last
// pushed list and rebuilds the tray menu from it.
let trayBots: TrayBot[] = []

function normalizeTrayBots(payload: unknown): TrayBot[] {
  if (!Array.isArray(payload)) return []
  return payload.flatMap((item): TrayBot[] => {
    if (!item || typeof item !== 'object') return []
    const record = item as { id?: unknown, displayName?: unknown }
    const id = typeof record.id === 'string' ? record.id.trim() : ''
    if (!id) return []
    const displayName = (typeof record.displayName === 'string' ? record.displayName.trim() : '') || id
    return [{ id, displayName }]
  })
}

function setTrayMenu(): void {
  appTray?.setContextMenu(buildTrayMenu(trayBots))
}

function showTrayMenu(): void {
  if (!appTray) return
  const menu = buildTrayMenu(trayBots)
  appTray.setContextMenu(menu)
  appTray.popUpContextMenu(menu)
}

function createAppTray(): void {
  if (appTray) return

  appTray = new Tray(createTrayIcon())
  appTray.setToolTip(DESKTOP_PRODUCT_NAME)
  setTrayMenu()
  appTray.on('click', () => {
    showTrayMenu()
  })
  appTray.on('right-click', () => {
    showTrayMenu()
  })
}

// `electron-vite` emits the preload bundle as `index.mjs` because the
// package is ESM (`"type": "module"`). Electron silently no-ops if this
// path doesn't exist — keeping the file name in sync with the build
// output is what wires the IPC bridge into the renderer.
const PRELOAD_FILE = '../preload/index.mjs'

function createChatWindow(): BrowserWindow {
  const window = new BrowserWindow({
    ...rememberedWindowOptions(CHAT_DEFAULTS),
    ...macWindowChromeOptions(process.platform, 'memoh-chat'),
    // Match the renderer's --page token (packages/ui tokens.css) so the window
    // does not flash white before the first frame. Main cannot read the saved
    // in-app theme, so this follows the system appearance.
    backgroundColor: nativeTheme.shouldUseDarkColors ? '#0c0c0c' : '#fcfcfc',
    show: false,
    // Electron's auto-hide mode lets a single Alt press reveal the menu.
    autoHideMenuBar: process.platform !== 'win32',
    title: DESKTOP_PRODUCT_NAME,
    icon: iconPng,
    webPreferences: {
      preload: join(__dirname, PRELOAD_FILE),
      sandbox: false,
      contextIsolation: true,
      nodeIntegration: false,
    },
  })
  if (process.platform === 'win32') window.setMenuBarVisibility(false)
  menuShortcuts = attachMenuShortcutOwnership(
    window.webContents,
    () => effectiveMenuAccelerator(appKeyboardCommands.closeCurrentWorkspaceTab),
    process.platform === 'darwin' ? 'mac' : process.platform === 'win32' ? 'win' : 'linux',
  )
  attachWindowStatePersistence(window, CHAT_DEFAULTS)

  // macOS hides the traffic lights in fullscreen — the renderer drops its
  // traffic-light reserve (sidebar gutter / drag strips) on these events.
  const notifyFullScreenChanged = () => {
    if (!window.isDestroyed()) {
      window.webContents.send('desktop:fullscreen-changed', window.isFullScreen())
    }
  }
  window.on('enter-full-screen', notifyFullScreenChanged)
  window.on('leave-full-screen', notifyFullScreenChanged)

  window.once('ready-to-show', () => {
    restoreWindowMaximized(window)
    window.show()
  })
  window.on('close', (event) => {
    if (isQuitting || quitCleanupPromise) return
    event.preventDefault()
    window.hide()
  })
  // Electron cancels unload silently. Quit already asked before stopping the
  // runtime. For a reload, ask here before overriding the renderer's veto.
  window.webContents.on('will-prevent-unload', (event) => {
    if (isQuitting || quitCleanupPromise || confirmDiscardChanges(window)) event.preventDefault()
  })
  window.on('closed', () => {
    rendererNavigation.clear(window)
    chatWindow = null
  })

  rendererNavigation.track(window)
  // Requests from the outgoing document must never reach a newly selected server.
  window.webContents.on('did-navigate', () => {
    rendererBaseUrl = upstreamBaseUrl()
  })
  applyExternalLinkHandler(window)
  window.webContents.on('did-start-navigation', (details) => {
    // 新文档开始加载 = 旧页面生命周期终结。protocol.handle 在 Electron 42
    // 下不会因渲染层取消而触发 request.signal,旧页面的长流式请求(SSE 带
    // 心跳,空闲看门狗永远不触发)会把上游连接永久占住,几次整页流转就能
    // 耗尽 HTTP/1.1 每 host 6 个连接槽 —— 在此统一回收(机制详见
    // protocol.ts liveUpstreamControllers 注释)。isSameDocument 过滤掉
    // SPA 前端路由,只响应真正的整页流转:Cmd+R、登录/登出、深链后重载。
    if (!details.isMainFrame || details.isSameDocument) return
    rendererNavigation.markNotReady(window)
    abortLiveUpstreamRequests()
  })
  loadRendererEntry(window, 'index')
  return window
}

function ensureChatWindow(): BrowserWindow {
  if (!chatWindow || chatWindow.isDestroyed()) chatWindow = createChatWindow()
  return chatWindow
}

function focusWindow(window: BrowserWindow): void {
  if (window.isMinimized()) window.restore()
  window.show()
  window.focus()
}

app.on('second-instance', () => {
  if (app.isReady()) revealChatWindow()
})

const menuAcceleratorOverrides = new Map<string, string>()

function effectiveMenuAccelerator(command: AppKeyboardCommand): string | undefined {
  return menuAcceleratorOverrides.get(command) ?? acceleratorForCommand(command)
}

function closeWindowMenuItem(label: string): MenuItemConstructorOptions {
  return {
    label,
    accelerator: effectiveMenuAccelerator(appKeyboardCommands.closeCurrentWorkspaceTab),
    click: () => {
      dispatchFocusedWindowCommand(
        chatWindow,
        BrowserWindow.getFocusedWindow(),
        appKeyboardCommands.closeCurrentWorkspaceTab,
      )
    },
  }
}

async function rebuildAppMenu(): Promise<void> {
  const strings = desktopMenuStrings()
  const template: MenuItemConstructorOptions[] = []
  if (process.platform === 'darwin') {
    template.push({
      label: app.name,
      submenu: [
        { role: 'about' },
        { type: 'separator' },
        {
          label: strings.appSettingsMenu,
          accelerator: menuAcceleratorOverrides.get(appKeyboardCommands.openSettings) ?? 'CmdOrCtrl+,',
          click: openMemohSettings,
        },
        { type: 'separator' },
        { role: 'services' },
        { type: 'separator' },
        { role: 'hide' },
        { role: 'hideOthers' },
        { role: 'unhide' },
        { type: 'separator' },
        { role: 'quit' },
      ],
    })
  }
  template.push(
    {
      label: strings.editMenu,
      submenu: [
        { role: 'undo' },
        { role: 'redo' },
        { type: 'separator' },
        { role: 'cut' },
        { role: 'copy' },
        { role: 'paste' },
        { role: 'selectAll' },
      ],
    },
    {
      label: strings.viewMenu,
      submenu: [
        { role: 'reload' },
        { role: 'forceReload' },
        { role: 'toggleDevTools' },
        { type: 'separator' },
        { role: 'resetZoom' },
        { role: 'zoomIn' },
        // The zoomIn role defaults to CommandOrControl+Plus. On US layouts Plus
        // is Shift+=, and Windows/Linux match accelerator modifiers exactly, so
        // Ctrl+= would not zoom in. macOS already re-dispatches Cmd+= to the
        // menu (electron/electron#27701), so only add the alias elsewhere.
        ...(process.platform === 'darwin'
          ? []
          : [{ role: 'zoomIn', accelerator: 'CommandOrControl+=', visible: false } satisfies MenuItemConstructorOptions]),
        { role: 'zoomOut' },
        { type: 'separator' },
        { role: 'togglefullscreen' },
      ],
    },
    {
      label: strings.windowMenu,
      submenu: [
        { role: 'minimize' },
        closeWindowMenuItem(strings.closeWindow),
      ],
    },
  )

  Menu.setApplicationMenu(Menu.buildFromTemplate(template))
  // Keep native accelerators registered while hiding the Windows menu bar,
  // including after renderer shortcut changes rebuild the application menu.
  if (process.platform === 'win32') {
    for (const window of BrowserWindow.getAllWindows()) {
      window.setMenuBarVisibility(false)
    }
  }
}

app.whenReady().then(async () => {
  // 没抢到单实例锁 = 深链已转交给在运行的实例,本进程正在退出,不要再建窗口。
  // (安装尝试的提示已在上方经独立 osascript 进程显示,走不到这里。)
  if (!hasSingleInstanceLock) return
  // Apple 芯片上误装 Intel 包先于搬家提示:换装会重新安装,搬家没有意义。
  if (await maybePromptAppleSiliconBuild()) return
  if (maybeSelfInstallMacOS()) return

  electronApp.setAppUserModelId(process.env.MEMOH_DESKTOP_APP_ID?.trim() || 'ai.memoh.desktop')

  // 渲染层产物就在 out/renderer(__dirname 是 out/main),与 loadFile 时代同一份
  // electron-vite 产物,只是改由协议层供应。
  installAppProtocol({ baseUrl: () => rendererBaseUrl, rendererDir: join(__dirname, '../renderer') })

  // Default-deny permissions across the shared session (especially workspace
  // preview / browser iframes); only grant narrow main-frame capabilities
  // (clipboard write, fullscreen, microphone dictation) to the trusted chat shell.
  // Preview native views have a top-level document, unlike a cross-origin
  // iframe; the chat-window check keeps them from gaining desktop permissions.
  const ses = session.defaultSession
  ses.setPermissionRequestHandler((contents, permission, callback, details) => {
    callback(isAllowedMainFramePermissionRequest(
      {
        isChatWindowContents: contents === chatWindow?.webContents,
        isMainFrame: details.isMainFrame,
        permission,
        mediaTypes: 'mediaTypes' in details ? details.mediaTypes : undefined,
        requestingUrl: details.requestingUrl,
      },
      rendererTrustOptions(),
    ))
  })
  ses.setPermissionCheckHandler((contents, permission, _requestingOrigin, details) => {
    return isAllowedMainFramePermissionCheck(
      {
        isChatWindowContents: Boolean(contents && contents === chatWindow?.webContents),
        isMainFrame: details.isMainFrame,
        permission,
        mediaType: details.mediaType,
        requestingUrl: details.requestingUrl ?? contents?.mainFrame.url ?? '',
      },
      rendererTrustOptions(),
    )
  })
  // UA 标记必须在任何页面加载之前种下:共享 Web 组件用它识别桌面布局,
  // 包括整页重载后不再携带 desktopShell query 的页面。publicOrigin 与 WS
  // 鉴权策略由 preload IPC 注入,不以 UA 作为安全配置通道。
  ses.setUserAgent(`${ses.getUserAgent()} MemohDesktop/${app.getVersion()}`)

  if (process.platform === 'darwin' && app.dock && is.dev) {
    app.dock.setIcon(iconPng)
  }

  app.on('browser-window-created', (_, window) => {
    attachDevelopmentWindowShortcuts(window)
    attachExternalLinkGuards(window.webContents)
  })
  app.on('web-contents-created', (_event, contents) => {
    attachGuestWindowOpenGuard(contents, openExternalFromWindowOpen, warnBlockedWindowOpen)
  })

  remoteRuntimeManager = new DesktopRemoteRuntimeManager({
    configPath: join(app.getPath('userData'), 'remote-runtime.json'),
    currentServerUrl: getDesktopApiBaseUrl,
    workspaceBase: homedir(),
    deviceName: hostname(),
    createSession: createUtilityRuntimeSession,
    encryption: {
      isAvailable: () => safeStorage.isEncryptionAvailable(),
      encrypt: value => safeStorage.encryptString(value),
      decrypt: value => safeStorage.decryptString(value),
    },
    warn: (message, error) => console.warn(message, error),
  })
  remoteRuntimeManager.onStateChanged((state) => {
    setTrayMenu()
    for (const window of BrowserWindow.getAllWindows()) {
      if (!window.isDestroyed()) {
        window.webContents.send('desktop:runtime-state-changed', state)
      }
    }
  })

  ipcMain.handle('window:close-self', (event) => {
    assertTrustedRenderer(event)
    const sender = BrowserWindow.fromWebContents(event.sender)
    sender?.close()
  })
  ipcMain.handle(RENDERER_NAVIGATION_READY_CHANNEL, (event) => {
    assertTrustedRenderer(event)
    const senderWindow = BrowserWindow.fromWebContents(event.sender)
    if (senderWindow && senderWindow === chatWindow) {
      rendererNavigation.markReady(senderWindow)
    }
  })
  ipcMain.handle('desktop:browser-preview:suspend', (event, paused: unknown) => {
    assertTrustedRenderer(event)
    if (typeof paused !== 'boolean') throw new Error('invalid browser preview suspension')
    return browserPreviews.suspend(chatWindow!, paused)
  })
  ipcMain.handle('desktop:browser-preview:snapshot', (event, revision: unknown, id: unknown) => {
    assertTrustedRenderer(event)
    if (typeof revision !== 'number' || !Number.isSafeInteger(revision)) throw new Error('invalid browser preview revision')
    if (typeof id !== 'string') throw new Error('invalid browser preview ID')
    return browserPreviews.snapshot(chatWindow!, revision, id)
  })
  ipcMain.handle('desktop:browser-preview:open', (event, id: string, url: unknown) => {
    assertTrustedRenderer(event)
    const extraBaseUrls = is.dev && process.env.ELECTRON_RENDERER_URL
      ? [process.env.ELECTRON_RENDERER_URL]
      : []
    return browserPreviews.open(chatWindow!, upstreamBaseUrl(), id, url, extraBaseUrls)
  })
  ipcMain.handle('desktop:browser-preview:layout', (event, id: string, bounds: unknown) => {
    assertTrustedRenderer(event)
    browserPreviews.layout(chatWindow!, id, bounds)
  })
  ipcMain.handle('desktop:browser-preview:close', (event, id: string) => {
    assertTrustedRenderer(event)
    browserPreviews.close(id)
  })
  ipcMain.handle('desktop:load-remote-icon', (event, url: unknown) => {
    assertTrustedRenderer(event)
    return loadRemoteIcon(url)
  })
  ipcMain.handle('desktop:is-fullscreen', (event) => {
    assertTrustedRenderer(event)
    const sender = BrowserWindow.fromWebContents(event.sender)
    return sender ? sender.isFullScreen() : false
  })
  ipcMain.handle('desktop:server-status', (event) => {
    assertTrustedRenderer(event)
    return getDesktopServerStatus()
  })
  ipcMain.handle('desktop:probe-server', (event) => {
    assertTrustedRenderer(event)
    return probeConfiguredServer()
  })
  ipcMain.handle('desktop:connect-server', (event, baseUrl: unknown) => {
    assertTrustedRenderer(event)
    return connectToServer(baseUrl)
  })
  ipcMain.handle('desktop:runtime-state', (event) => {
    assertTrustedRenderer(event)
    return requireRemoteRuntimeManager().settledRuntimeState()
  })
  ipcMain.handle('desktop:configure-runtime', (event, config: unknown) => {
    assertTrustedRenderer(event)
    return requireRemoteRuntimeManager().configure(normalizeDesktopRuntimeConfig(config))
  })
  ipcMain.handle('desktop:set-runtime-paused', (event, paused: unknown) => {
    assertTrustedRenderer(event)
    if (typeof paused !== 'boolean') throw new Error('paused must be a boolean')
    return requireRemoteRuntimeManager().setPaused(paused)
  })
  ipcMain.handle('window:ignore-menu-shortcuts', (event, ignore: unknown) => {
    assertTrustedRenderer(event)
    menuShortcuts?.setCapture(event.sender, ignore)
  })
  ipcMain.handle('desktop:set-menu-accelerators', async (event, rawPayload: unknown) => {
    assertTrustedRenderer(event)
    if (!rawPayload || typeof rawPayload !== 'object') return
    const incoming = new Map<string, string>()
    for (const [command, accelerator] of Object.entries(rawPayload as Record<string, unknown>)) {
      if (typeof accelerator !== 'string' || !accelerator) continue
      incoming.set(command, accelerator)
    }
    let changed = incoming.size !== menuAcceleratorOverrides.size
    if (!changed) {
      for (const [command, accelerator] of incoming) {
        if (menuAcceleratorOverrides.get(command) !== accelerator) {
          changed = true
          break
        }
      }
    }
    if (!changed) return
    menuAcceleratorOverrides.clear()
    for (const [command, accelerator] of incoming) {
      menuAcceleratorOverrides.set(command, accelerator)
    }
    await rebuildAppMenu()
  })
  ipcMain.handle('desktop:open-external-url', (event, rawURL: unknown) => {
    assertTrustedRenderer(event)
    return openExternalUrl(rawURL)
  })
  ipcMain.handle('desktop:notify', (event, payload: unknown) => {
    assertTrustedRenderer(event)
    attentionNotifications.notify(payload)
  })
  ipcMain.handle('desktop:set-badge-count', (event, count: unknown) => {
    assertTrustedRenderer(event)
    if (typeof count !== 'number' || !Number.isSafeInteger(count) || count < 0) return
    app.setBadgeCount(count)
  })
  ipcMain.handle('desktop:set-tray-bots', (event, payload: unknown) => {
    assertTrustedRenderer(event)
    const next = normalizeTrayBots(payload)
    const unchanged = next.length === trayBots.length
      && next.every((bot, idx) => bot.id === trayBots[idx]!.id && bot.displayName === trayBots[idx]!.displayName)
    if (unchanged) return
    trayBots = next
    setTrayMenu()
  })
  registerDesktopUpdates({
    assertTrustedRenderer,
    onStateChanged: (state) => {
      const version = state.status === 'downloaded' ? (state.latestVersion ?? '') : null
      if (version === trayUpdateVersion) return
      trayUpdateVersion = version
      setTrayMenu()
    },
    installFailed: () => {
      isQuitting = false
      quitCleanupFinished = false
      quitCleanupPromise = null
      chatWindow?.setEnabled(true)
      void remoteRuntimeManager?.restore().catch(error => console.warn('failed to restore desktop runtime after update failure', error))
      revealChatWindow()
    },
    markQuitting: () => {
      isQuitting = true
    },
    prepareToInstall: async () => {
      isQuitting = true
      await finishQuitCleanup()
    },
  })

  if (!await recoverDesktopUpdate()) ensureChatWindow()

  app.on('activate', () => {
    revealChatWindow()
  })

  // Tray icon resizing and the keychain decrypt in restore run after the window
  // has started loading the renderer. Server switches and failed updates still
  // restore immediately; the manager skips this deferred restore once any such
  // explicit operation, or the quit-time stop of an update install, came first.
  setImmediate(() => {
    createAppTray()
    void remoteRuntimeManager?.restoreOnStartup().catch((error) => {
      console.warn('failed to restore desktop runtime on startup', error)
    })
  })

  await rebuildAppMenu()
})

app.on('window-all-closed', () => {
  if (process.platform !== 'darwin') app.quit()
})

function requireRemoteRuntimeManager(): DesktopRemoteRuntimeManager {
  if (!remoteRuntimeManager) throw new Error('desktop runtime manager is not ready')
  return remoteRuntimeManager
}

function normalizeDesktopRuntimeConfig(value: unknown): DesktopRuntimeConfig | null {
  if (value === null) return null
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new Error('runtime configuration must contain runtimeId, name, and key')
  }
  const record = value as Record<string, unknown>
  if (typeof record.runtimeId !== 'string' || typeof record.name !== 'string' || typeof record.key !== 'string') {
    throw new Error('runtime configuration must contain runtimeId, name, and key')
  }
  if (record.teamId !== undefined && typeof record.teamId !== 'string') {
    throw new Error('runtime configuration teamId must be a string')
  }
  const name = record.name.trim()
  if (!name) throw new Error('runtime configuration name is required')
  return {
    runtimeId: record.runtimeId,
    name,
    key: record.key,
    teamId: record.teamId,
  }
}
