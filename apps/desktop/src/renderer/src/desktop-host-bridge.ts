import {
  createDefaultRuntimeConfig,
  detectOsFamily,
  normalizeOrigin,
  parseSafeHttpUrl,
  type EditionId,
  type HostBridge,
  type HostNotificationPayload,
  type HostRuntimeConfig,
  type HostServerStatus,
  type WsAuthMode,
} from '@memohai/core/host'
import type { MemohApi } from '../../preload/index'

export interface CreateDesktopHostBridgeOptions {
  readonly api?: MemohApi
  readonly serverStatus: HostServerStatus
  readonly edition?: EditionId
  readonly wsAuthMode?: WsAuthMode
}

function readEditionFromEnv(): EditionId {
  return 'oss'
}

function createBufferedNavigateChannel(api: MemohApi): (listener: (targetPath: string) => void) => () => void {
  const listeners = new Set<(targetPath: string) => void>()
  const pendingTargets: string[] = []
  let attached = false

  const attachOnce = () => {
    if (attached) return
    attached = true
    api.window.onNavigate((target) => {
      if (listeners.size === 0) {
        pendingTargets.push(target)
        return
      }
      for (const listener of listeners) {
        listener(target)
      }
    })
  }

  attachOnce()

  return (listener) => {
    listeners.add(listener)
    if (pendingTargets.length > 0) {
      for (const queued of pendingTargets.splice(0)) {
        listener(queued)
      }
    }
    return () => {
      listeners.delete(listener)
    }
  }
}

function serverConfig(status: HostServerStatus) {
  const url = status.baseUrl ? new URL(status.baseUrl) : null
  return {
    managed: status.managed,
    publicOrigin: normalizeOrigin(status.publicOrigin),
    storageScope: url ? url.origin + url.pathname : '',
  }
}

export function createDesktopHostBridge(options: CreateDesktopHostBridgeOptions): HostBridge {
  const api = options.api ?? window.api
  const edition = options.edition ?? readEditionFromEnv()
  const osFamily = detectOsFamily()
  let currentStatus = serverConfig(options.serverStatus)

  async function refreshStatus() {
    const next = await api.desktop.getServerStatus()
    currentStatus = serverConfig(next)
    return next
  }

  const subscribeNavigate = createBufferedNavigateChannel(api)

  function getRuntimeConfig(): HostRuntimeConfig {
    const wsAuthMode: WsAuthMode =
      options.wsAuthMode ?? 'cookie'
    return createDefaultRuntimeConfig({
      edition,
      hostKind: 'desktop',
      apiBaseUrl: '/api',
      platformApiBaseUrl: '/api',
      publicOrigin: currentStatus.publicOrigin,
      wsAuthMode,
      requiresTeamScope: edition !== 'oss',
      osFamily,
      capabilities: {
        managedServer: currentStatus.managed,
        localRuntime: true,
        nativeWindowChrome: osFamily === 'mac',
        nativeMenus: true,
        browserPreview: true,
        desktopUpdates: true,
        trayBots: true,
      },
    })
  }

  return {
    edition,
    kind: 'desktop',
    getRuntimeConfig,
    openExternal: async (url: string) => {
      const safeUrl = parseSafeHttpUrl(url)
      await api.desktop.openExternalUrl(safeUrl)
    },
    notify: async (payload: HostNotificationPayload) => {
      if (payload.botId && payload.sessionId) {
        await api.desktop.notify({
          botId: payload.botId,
          sessionId: payload.sessionId,
          attentionAt: payload.attentionAt ?? new Date().toISOString(),
          title: payload.title,
          body: payload.body ?? '',
          notice: payload.notice,
          scheduleId: payload.scheduleId,
        })
        return
      }
      if (typeof Notification !== 'undefined' && Notification.permission === 'granted') {
        new Notification(payload.title, {
          body: payload.body,
          tag: payload.tag,
          silent: payload.silent,
        })
      }
    },
    loadRemoteIcon: async (url: string) => {
      const safeUrl = parseSafeHttpUrl(url)
      return api.desktop.loadRemoteIcon(safeUrl)
    },
    window: {
      isFullScreen: () => api.desktop.isFullScreen(),
      onFullScreenChanged: (listener) => api.desktop.onFullScreenChanged(listener),
      setIgnoreMenuShortcuts: (ignore) => api.window.setIgnoreMenuShortcuts(ignore),
      closeSelf: () => api.window.closeSelf(),
      setBadgeCount: (count) => api.desktop.setBadgeCount(count),
      onNavigate: subscribeNavigate,
    },
    shortcuts: {
      setMenuAccelerators: (overrides) => api.desktop.setMenuAccelerators(overrides),
      onKeyboardCommand: (listener) =>
        api.window.onKeyboardCommand((command) => {
          listener(command)
        }),
    },
    tray: {
      setTrayBots: (bots) => api.desktop.setTrayBots(bots),
    },
    localRuntime: {
      getState: () => api.desktop.runtimeState(),
      configure: (config) => api.desktop.configureRuntime(config),
      setPaused: (paused) => api.desktop.setRuntimePaused(paused),
      onStateChanged: (listener) => api.desktop.onRuntimeStateChanged(listener),
    },
    updates: {
      getInfo: () => api.desktop.updates.getInfo(),
      getState: () => api.desktop.updates.getState(),
      check: () => api.desktop.updates.check(),
      setAutoUpdate: (enabled) => api.desktop.updates.setAutoUpdate(enabled),
      install: () => api.desktop.updates.install(),
      onStateChanged: (listener) => api.desktop.updates.onStateChanged(listener),
    },
    browserPreview: {
      open: (id, url) => api.desktop.browserPreview.open(id, url),
      layout: (id, bounds) => api.desktop.browserPreview.layout(id, bounds),
      close: (id) => api.desktop.browserPreview.close(id),
      suspend: (paused) => api.desktop.browserPreview.suspend(paused),
      snapshot: (revision, id) => api.desktop.browserPreview.snapshot(revision, id),
    },
    serverConnection: {
      get storageScope() {
        return currentStatus.storageScope
      },
      getStatus: refreshStatus,
      probe: () => api.desktop.probeServer(),
      connect: async (baseUrl: string) => {
        const result = await api.desktop.connectServer(baseUrl)
        if (result.ok) await refreshStatus()
        return result
      },
    },
  }
}
