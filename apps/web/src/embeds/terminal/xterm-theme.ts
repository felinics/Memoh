import type { ITheme } from '@xterm/xterm'

function readCssToken(style: CSSStyleDeclaration, name: string, fallback: string): string {
  const value = style.getPropertyValue(name).trim()
  return value || fallback
}

export function readTerminalFontFamily(): string {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace'
  }
  const style = window.getComputedStyle(document.documentElement)
  return readCssToken(
    style,
    '--ui-font-mono',
    'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
  )
}

export function readXtermTheme(): ITheme {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return {}
  }

  const root = document.documentElement
  const isDark = root.classList.contains('dark')
  const style = window.getComputedStyle(root)

  const page = readCssToken(style, '--page', '')
  const rail = readCssToken(style, '--rail', page)
  const ink = readCssToken(style, '--ink', '')
  const ink2 = readCssToken(style, '--ink-2', ink)
  const ink3 = readCssToken(style, '--ink-3', ink2)
  const accent = readCssToken(style, '--accent', ink)
  const statusOk = readCssToken(style, '--status-ok', accent)
  const statusWarning = readCssToken(style, '--status-warning', accent)
  const danger = readCssToken(style, '--danger', ink)
  const selected = readCssToken(style, '--selected', rail)

  return {
    background: page,
    foreground: ink,
    cursor: accent,
    cursorAccent: page,
    selectionBackground: selected,
    selectionForeground: ink,
    black: isDark ? rail : ink,
    brightBlack: ink3,
    red: danger,
    brightRed: danger,
    green: statusOk,
    brightGreen: statusOk,
    yellow: statusWarning,
    brightYellow: statusWarning,
    blue: accent,
    brightBlue: accent,
    magenta: accent,
    brightMagenta: accent,
    cyan: statusOk,
    brightCyan: statusOk,
    white: isDark ? ink2 : page,
    brightWhite: isDark ? ink : page,
  }
}

export function observeThemeTokens(onChange: () => void): () => void {
  if (typeof document === 'undefined' || typeof MutationObserver === 'undefined') {
    return () => {}
  }
  const observer = new MutationObserver(() => {
    onChange()
  })
  observer.observe(document.documentElement, {
    attributes: true,
    attributeFilter: ['class', 'style', 'data-theme'],
  })
  return () => observer.disconnect()
}
