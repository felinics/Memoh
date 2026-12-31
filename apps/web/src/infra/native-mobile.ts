// Capacitor injects the bridge before page scripts. Keep the plugin code off the web startup path.
export function isNativeMobile() {
  const host = globalThis as typeof globalThis & { Capacitor?: { isNativePlatform?: () => boolean } }
  return host.Capacitor?.isNativePlatform?.() === true
}

export interface SettingsPlugin {
  present(options: { session: string; model: string }): Promise<void>
  dismiss(options: { session: string; afterWebPaint?: boolean }): Promise<void>
  copySensitive(options: { text: string }): Promise<void>
  showMessage(options: { message: string }): Promise<void>
}

export function getNativeSettingsPlugin() {
  if (!isNativeMobile()) return undefined
  const host = window as Window & { Capacitor?: { Plugins?: { MemohSettings?: SettingsPlugin } } }
  return host.Capacitor?.Plugins?.MemohSettings
}

export async function copySensitiveText(text: string) {
  const plugin = getNativeSettingsPlugin()
  if (!plugin || !text) return false
  try {
    await plugin.copySensitive({ text })
    return true
  } catch {
    return false
  }
}
