import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalRemove, safeLocalSet, safeSessionGet } from '@/infra/tab-storage'
import { rememberWorkspace, workspaceSessionKey } from '../../account/workspace-session'
import { CURRENT_TEAM_STORAGE_KEY, registerSessionResetHook } from '../../sync/auth-session'

const OWNER_KEY = 'memoh:v15:upgrade:workspace'

export const record = (value: unknown): Record<string, unknown> =>
  value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {}

export function readRecord(raw: string | null): Record<string, unknown> {
  try { return raw ? record(JSON.parse(raw)) : {} } catch { return {} }
}

export function readV10OwnerUserId(): string | null {
  if (!getBrowserHost().getRuntimeConfig().requiresTeamScope) return null
  const { userId } = readRecord(safeLocalGet(OWNER_KEY))
  return typeof userId === 'string' && userId.trim() ? userId.trim() : null
}

export function matchesV10Workspace(scope: string): boolean {
  const { userId, teamId } = readRecord(safeLocalGet(OWNER_KEY))
  return Boolean(scope) && typeof userId === 'string' && typeof teamId === 'string'
    && workspaceSessionKey(userId, teamId) === scope
}

export function readV10WorkspaceOwner() {
  if (!getBrowserHost().getRuntimeConfig().requiresTeamScope) return null
  const rawId = record(readRecord(safeLocalGet('user')).userInfo).id
  const userId = typeof rawId === 'string' ? rawId.trim() : ''
  const teamId = safeLocalGet(CURRENT_TEAM_STORAGE_KEY)?.trim()
  const tabTeam = safeSessionGet(CURRENT_TEAM_STORAGE_KEY)?.trim()
  if (!userId || !teamId || (tabTeam && tabTeam !== teamId)) return null
  const previous = readRecord(safeLocalGet(OWNER_KEY))
  if (previous.userId === userId && previous.teamId !== teamId) return null
  if (previous.userId !== userId) safeLocalSet(OWNER_KEY, JSON.stringify({ userId, teamId }))
  return { userId, teamId }
}

registerSessionResetHook('v10-workspace', (reason) => {
  if (reason === 'logout' || reason === 'token-cleared') safeLocalRemove(OWNER_KEY)
})

export function stageV10Workspace() {
  const owner = readV10WorkspaceOwner()
  if (owner) rememberWorkspace(owner.teamId, owner.userId)
}
