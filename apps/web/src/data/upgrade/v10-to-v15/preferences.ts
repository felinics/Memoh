import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalSet } from '@/infra/tab-storage'
import { isComposerSendKey, isMermaidTheme, normalizeFontFamilyInput } from '../../preferences/appearance-helpers'
import { buildUserPrefsKey, buildWorkspacePrefsKey } from '../../preferences/local-repository'
import type { PreferencesRepository, PreferencesScope, UserPreferencesV1 } from '../../preferences/types'
import { readV10OwnerUserId } from './workspace'

const migratedKeys = new Set<string>()

function readLegacyString(key: string): string | null {
  const trimmed = safeLocalGet(key)?.trim()
  if (!trimmed) return null
  if (trimmed.startsWith('"') && trimmed.endsWith('"') && trimmed.length >= 2) {
    try {
      const parsed: unknown = JSON.parse(trimmed)
      if (typeof parsed === 'string') return parsed.trim() || null
    } catch { /* fall through */ }
  }
  return trimmed
}

function readLegacyBoolean(key: string): boolean | null {
  const value = safeLocalGet(key)?.trim().toLowerCase()
  return value === 'true' || value === '1' ? true : value === 'false' || value === '0' ? false : null
}

function readLegacyList(key: string): string[] {
  try {
    const parsed: unknown = JSON.parse(safeLocalGet(key) ?? '')
    return Array.isArray(parsed)
      ? parsed.filter((item): item is string => typeof item === 'string').map((s) => s.trim()).filter(Boolean)
      : []
  } catch { return [] }
}

const canMigrateForUser = (userId: string) =>
  !getBrowserHost().getRuntimeConfig().requiresTeamScope || readV10OwnerUserId() === userId.trim()

export function migrateV10SidebarWidth(targetKey: string, minWidth: number, maxWidth: number): boolean {
  if (safeLocalGet(targetKey) !== null) return false
  const raw = safeLocalGet('workspace-sidebar-width')?.trim()
  if (!raw) return false
  const parsed = Number(raw)
  if (!Number.isFinite(parsed) || parsed <= 0) return false
  safeLocalSet(targetKey, String(Math.min(maxWidth, Math.max(minWidth, Math.round(parsed)))))
  return true
}

export function migrateV10UserPreferences(scope: Pick<PreferencesScope, 'edition' | 'userId'>, repo: PreferencesRepository): void {
  if (!canMigrateForUser(scope.userId)) return
  const key = buildUserPrefsKey(scope)
  if (migratedKeys.has(key) || safeLocalGet(key) !== null) return
  migratedKeys.add(key)

  const sendKey = readLegacyString('composer-send-key')
  const uiFontFamily = normalizeFontFamilyInput(readLegacyString('ui-font-family'))
  const codeFontFamily = normalizeFontFamilyInput(readLegacyString('code-font-family'))
  const shikiThemeLight = readLegacyString('shiki-theme-light')
  const shikiThemeDark = readLegacyString('shiki-theme-dark')
  const mermaidTheme = readLegacyString('mermaid-theme')
  const systemNotificationsEnabled = readLegacyBoolean('memoh-system-notifications')

  const patch: Partial<Omit<UserPreferencesV1, 'version'>> = {
    ...(isComposerSendKey(sendKey) ? { composerSendKey: sendKey } : {}),
    ...(uiFontFamily ? { uiFontFamily } : {}),
    ...(codeFontFamily ? { codeFontFamily } : {}),
    ...(shikiThemeLight ? { shikiThemeLight } : {}),
    ...(shikiThemeDark ? { shikiThemeDark } : {}),
    ...(isMermaidTheme(mermaidTheme) ? { mermaidTheme } : {}),
    ...(systemNotificationsEnabled !== null ? { systemNotificationsEnabled } : {}),
  }
  if (Object.keys(patch).length) repo.setUserPreferences(scope, (current) => ({ ...current, ...patch, version: 1 }))
}

export function migrateV10WorkspacePreferences(scope: PreferencesScope, repo: PreferencesRepository): void {
  if (getBrowserHost().getRuntimeConfig().requiresTeamScope && (!scope.teamId || scope.teamId === 'default')) return
  if (!canMigrateForUser(scope.userId)) return
  const key = buildWorkspacePrefsKey(scope)
  if (migratedKeys.has(key) || safeLocalGet(key) !== null) return
  migratedKeys.add(key)

  const looseBotOrder = [...new Set([...readLegacyList('pinned-bot-ids'), ...readLegacyList('bot-order')])]
  if (!looseBotOrder.length) return
  repo.setWorkspacePreferences(scope, (current) => ({ ...current, botGroups: { ...current.botGroups, looseBotOrder } }))
}
