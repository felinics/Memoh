import { contextBridge, ipcRenderer, type IpcRendererEvent } from 'electron'
import {
  DESKTOP_KEYBOARD_COMMAND_CHANNEL,
  isAppKeyboardCommand,
  type AppKeyboardCommand,
} from '../shared/keyboard-commands'
import type { ServerConnectResult, ServerConnectionResult } from '../shared/server-connection'
import type { DesktopRuntimeConfig, DesktopRuntimeState } from '../shared/remote-runtime'
import type { DesktopUpdateInfo, DesktopUpdateState } from '../shared/updates'
import type { AttentionNotification } from '../shared/attention'

// Renderer-facing API surface. Keep this intentionally small — it is the
// full security boundary between chromium renderer processes and the
// node-privileged main process.
const api = {
  desktop: {
    onCheckPendingChanges: (check: () => boolean) => {
      ipcRenderer.on('desktop:check-pending-changes', ({ ports }) => {
        const [reply] = ports
        reply.postMessage(check())
        reply.close()
      })
    },
    notify: (payload: AttentionNotification): Promise<void> => ipcRenderer.invoke('desktop:notify', payload),
    setBadgeCount: (count: number): Promise<void> => ipcRenderer.invoke('desktop:set-badge-count', count),
    loadRemoteIcon: (url: string): Promise<string> => ipcRenderer.invoke('desktop:load-remote-icon', url),
    getServerStatus: (): Promise<{
      baseUrl: string
      // 真实部署源。渲染层跑在 memoh-app:// 下,window.location.origin 指不出
      // 真实部署,凡是要交给外部的 URL(WS 连接、MCP OAuth callback_urls、
      // 邀请链接)都得靠它 —— 见 apps/web 的 lib/runtime.ts getPublicOrigin。
      publicOrigin: string
      managed: boolean
    }> =>
      ipcRenderer.invoke('desktop:server-status'),
    probeServer: (): Promise<ServerConnectionResult> => ipcRenderer.invoke('desktop:probe-server'),
    connectServer: (baseUrl: string): Promise<ServerConnectResult> =>
      ipcRenderer.invoke('desktop:connect-server', baseUrl),
    runtimeState: (): Promise<DesktopRuntimeState> => ipcRenderer.invoke('desktop:runtime-state'),
    configureRuntime: (config: DesktopRuntimeConfig | null): Promise<DesktopRuntimeState> =>
      ipcRenderer.invoke('desktop:configure-runtime', config),
    setRuntimePaused: (paused: boolean): Promise<DesktopRuntimeState> =>
      ipcRenderer.invoke('desktop:set-runtime-paused', paused),
    onRuntimeStateChanged: (cb: (state: DesktopRuntimeState) => void): (() => void) => {
      const listener = (_event: IpcRendererEvent, state: DesktopRuntimeState) => cb(state)
      ipcRenderer.on('desktop:runtime-state-changed', listener)
      return () => ipcRenderer.removeListener('desktop:runtime-state-changed', listener)
    },
    updates: {
      getInfo: (): Promise<DesktopUpdateInfo> => ipcRenderer.invoke('desktop:updates:get-info'),
      getState: (): Promise<DesktopUpdateState> => ipcRenderer.invoke('desktop:updates:get-state'),
      check: (): Promise<DesktopUpdateState> => ipcRenderer.invoke('desktop:updates:check'),
      setAutoUpdate: (enabled: boolean): Promise<DesktopUpdateState> => ipcRenderer.invoke('desktop:updates:set-auto-update', enabled),
      install: (): Promise<DesktopUpdateState> => ipcRenderer.invoke('desktop:updates:install'),
      onStateChanged: (cb: (state: DesktopUpdateState) => void): (() => void) => {
        const listener = (_event: IpcRendererEvent, state: DesktopUpdateState) => cb(state)
        ipcRenderer.on('desktop:updates:state-changed', listener)
        return () => ipcRenderer.removeListener('desktop:updates:state-changed', listener)
      },
    },
    // Push the renderer's authoritative menu accelerators (derived from the
    // Keyboard Shortcuts store) so the main process can rebuild native menu
    // items with the user's bindings instead of the static table defaults.
    setMenuAccelerators: (overrides: Record<string, string>): Promise<void> =>
      ipcRenderer.invoke('desktop:set-menu-accelerators', overrides),
    browserPreview: {
      open: (id: string, url: string): Promise<void> => ipcRenderer.invoke('desktop:browser-preview:open', id, url),
      layout: (id: string, bounds: { x: number; y: number; width: number; height: number } | null): Promise<void> =>
        ipcRenderer.invoke('desktop:browser-preview:layout', id, bounds),
      close: (id: string): Promise<void> => ipcRenderer.invoke('desktop:browser-preview:close', id),
      suspend: (paused: boolean): Promise<{ revision: number; ids: string[] }> => ipcRenderer.invoke('desktop:browser-preview:suspend', paused),
      snapshot: (revision: number, id: string): Promise<string> => ipcRenderer.invoke('desktop:browser-preview:snapshot', revision, id),
    },
    openExternalUrl: (url: string): Promise<void> => ipcRenderer.invoke('desktop:open-external-url', url),
    // Push the renderer's bot list so the main process can populate the
    // tray's Bots submenu. Main never talks to the server itself — the
    // renderer owns the authenticated SDK session, so it is the only side
    // that can produce this list.
    setTrayBots: (bots: Array<{ id: string, displayName: string }>): Promise<void> =>
      ipcRenderer.invoke('desktop:set-tray-bots', bots),
    // macOS fullscreen hides the traffic lights; layouts reserving the
    // traffic-light strip subscribe here to drop the reserve in time.
    isFullScreen: (): Promise<boolean> => ipcRenderer.invoke('desktop:is-fullscreen'),
    onFullScreenChanged: (cb: (fullScreen: boolean) => void): (() => void) => {
      const listener = (_event: IpcRendererEvent, fullScreen: boolean) => cb(fullScreen)
      ipcRenderer.on('desktop:fullscreen-changed', listener)
      return () => ipcRenderer.removeListener('desktop:fullscreen-changed', listener)
    },
  },
  window: {
    setIgnoreMenuShortcuts: (ignore: boolean): Promise<void> => ipcRenderer.invoke('window:ignore-menu-shortcuts', ignore),
    closeSelf: (): Promise<void> => ipcRenderer.invoke('window:close-self'),
    // Native app/tray menu actions ask the renderer to navigate by route path.
    // Signal readiness to Main immediately after attaching the listener so any
    // cold-start deep-link or tray navigation queued before bootstrap flushes.
    onNavigate: (cb: (target: string) => void): (() => void) => {
      const listener = (_event: IpcRendererEvent, target: string) => {
        cb(target)
      }
      ipcRenderer.on('renderer:navigate', listener)
      void ipcRenderer.invoke('renderer:navigation-ready').catch(() => {})
      return () => {
        ipcRenderer.removeListener('renderer:navigate', listener)
      }
    },
    onKeyboardCommand: (cb: (command: AppKeyboardCommand) => void): (() => void) => {
      const listener = (_event: IpcRendererEvent, command: unknown) => {
        if (!isAppKeyboardCommand(command)) return
        cb(command)
      }
      ipcRenderer.on(DESKTOP_KEYBOARD_COMMAND_CHANNEL, listener)
      return () => {
        ipcRenderer.removeListener(DESKTOP_KEYBOARD_COMMAND_CHANNEL, listener)
      }
    },
  },
}

export type MemohApi = typeof api

if (process.contextIsolated) {
  try {
    contextBridge.exposeInMainWorld('api', api)
  } catch (error) {
    console.error(error)
  }
} else {
  window.api = api
}
