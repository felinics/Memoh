import { getBrowserHost } from '@/infra/browser-host'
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
