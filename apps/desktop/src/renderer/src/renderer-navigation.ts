// Route prefix allowlist for main-process → renderer navigation IPC (`renderer:navigate`).
export const NAVIGATION_PREFIXES = [
  '/@',
  '/connect',
  '/oauth',
  '/bot',
  '/chat',
  '/settings',
  '/login',
] as const

const CONTROL_CHARS = /[\u0000-\u001f\u007f]/

export function isRendererNavigationTarget(target: string): boolean {
  if (!target.startsWith('/') || target.startsWith('//') || target.includes('\\') || CONTROL_CHARS.test(target)) {
    return false
  }
  const path = target.split(/[?#]/, 1)[0] ?? ''
  return NAVIGATION_PREFIXES.some((prefix) => {
    if (prefix === '/@') {
      return path.startsWith('/@') && path.length > 2 && path[2] !== '/'
    }
    return path === prefix || path.startsWith(`${prefix}/`)
  })
}
