import type { BrowserWindow } from 'electron'
import { is, optimizer } from '@electron-toolkit/utils'

// Electron Toolkit's packaged-app handler blocks the native DevTools
// accelerators, and its default `zoom: false` option also swallows Cmd/Ctrl+-
// and Cmd/Ctrl+Shift+= in development. Keep standard zoom shortcuts enabled
// alongside the dev-only F12 DevTools toggle.
export function attachDevelopmentWindowShortcuts(window: BrowserWindow): void {
  if (!is.dev) return
  optimizer.watchWindowShortcuts(window, { zoom: true })
}
