import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedJson, safeSessionRemove, writeTabScopedRaw } from '@/infra/tab-storage'
import { registerSessionResetHook, registerTeamSwitchHook } from '../sync/auth-session'
import { appQueryClient } from '../sync/query-client'
import { getCurrentTeamId, useCurrentTeamId } from '../transport/client'
import {
  authKeys,
  useCurrentUserQuery,
  type PlatformUserProfile,
} from './auth.queries'

export function workspaceSessionKey(userId: string | undefined, teamId: string): string {
  const { edition, requiresTeamScope } = getBrowserHost().getRuntimeConfig()
  if (!userId || (requiresTeamScope && !teamId)) return ''
  return JSON.stringify([edition, userId, teamId])
}

export function currentWorkspaceSessionKey(teamId = getCurrentTeamId()): string {
  const user = appQueryClient.getQueryData<PlatformUserProfile>(authKeys.me())
  return workspaceSessionKey(user?.id, teamId)
}

export function matchesWorkspaceActor(userId: string | undefined, scope: string, teamId: string) {
  return Boolean(scope) && currentWorkspaceSessionKey() === scope && workspaceSessionKey(userId, teamId) === scope
}

// Compatibility no-op until remaining callers (including mem-124) are cleaned up.
export async function verifyWorkspaceActor(_scope?: string, _teamId?: string, _signal?: AbortSignal): Promise<void> {}

export function useWorkspaceSessionKey(): string {
  const { data: user } = useCurrentUserQuery({ enabled: false })
  const { teamId } = useCurrentTeamId()
  return workspaceSessionKey(user?.id, teamId)
}

const INTERRUPTED_WORKSPACE = 'memoh:v15:interrupted-workspace'
let activeWorkspace = ''

export function rememberWorkspace(teamId: string, userId?: string) {
  if (!teamId || !getBrowserHost().getRuntimeConfig().requiresTeamScope) return
  if (userId && activeWorkspace) return
  const scope = userId ? workspaceSessionKey(userId, teamId) : currentWorkspaceSessionKey(teamId)
  if (scope) activeWorkspace = scope
}

registerSessionResetHook('workspace-resume', (reason) => {
  if (reason === 'unauthorized' && activeWorkspace) writeTabScopedRaw(INTERRUPTED_WORKSPACE, activeWorkspace)
  activeWorkspace = ''
  if (reason === 'logout' || reason === 'token-cleared') safeSessionRemove(INTERRUPTED_WORKSPACE)
})

registerTeamSwitchHook('workspace-resume', ({ nextTeamId }) => {
  safeSessionRemove(INTERRUPTED_WORKSPACE)
  activeWorkspace = ''
  rememberWorkspace(nextTeamId)
})

export function rememberInterruptedWorkspace(teamId: string, userId: string) {
  const scope = workspaceSessionKey(userId, teamId)
  if (scope) writeTabScopedRaw(INTERRUPTED_WORKSPACE, scope)
}

export function readInterruptedWorkspace() {
  const saved = readTabScopedJson<unknown>(INTERRUPTED_WORKSPACE, null)
  if (!Array.isArray(saved) || saved.length !== 3) return
  const [edition, userId, teamId] = saved
  if (edition !== getBrowserHost().getRuntimeConfig().edition
    || typeof userId !== 'string' || !userId || typeof teamId !== 'string' || !teamId) return
  return { teamId, sameUser: currentWorkspaceSessionKey(teamId) === workspaceSessionKey(userId, teamId) }
}

export function takeInterruptedWorkspace() {
  const interrupted = readInterruptedWorkspace()
  safeSessionRemove(INTERRUPTED_WORKSPACE)
  return interrupted
}
