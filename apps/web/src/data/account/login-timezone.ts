import { putUsersMe } from '@memohai/sdk'
import { getBrowserHost } from '@/infra/browser-host'
import { registerSessionResetHook } from '../sync/auth-session'
import { appQueryClient } from '../sync/query-client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { dataPlaneTeamHeaders } from '../transport/client'
import {
  authKeys,
  readBrowserTimezone,
  updateCurrentUser,
  type DataPlaneUserResult,
  type PlatformUserProfile,
} from './auth.queries'

interface SavedTimezone {
  userId: string
  timezone: string
}

let pending: SavedTimezone | undefined

registerSessionResetHook('login-timezone', () => {
  pending = undefined
})

// Compatibility passthrough without Web Locks.
export function withAccountTimezoneLock<T>(_userId: string, save: () => Promise<T>): Promise<T> {
  return save()
}

export async function syncSignInTimezone(user: PlatformUserProfile) {
  pending = undefined
  if (!user.id) return null
  const timezone = user.timezone || readBrowserTimezone()
  if (!timezone) return null
  const saved = user.timezone
    ? user
    : await updateCurrentUser({ timezone }, AbortSignal.timeout(3000))
  if (saved.timezone && getBrowserHost().getRuntimeConfig().requiresTeamScope) {
    pending = { userId: user.id, timezone: saved.timezone }
  }
  return saved === user ? null : saved
}

export async function finishSignInTimezone(
  teamId: string,
  status: 'active' | 'provisioning' | 'unchecked',
  onError: (error: unknown) => void,
) {
  const login = pending
  if (!login || !teamId || status === 'provisioning') return
  pending = undefined
  const cached = appQueryClient.getQueryData<DataPlaneUserResult>(authKeys.dataPlaneMe(teamId))
  if (cached?.id === login.userId && cached.timezone === login.timezone) return
  try {
    await writeTimezone(login.timezone, teamId)
  } catch (error) {
    onError(error)
  }
}

export const useSyncWorkspaceTimezoneMutation = createScopedMutation<void, SavedTimezone & { teamId: string }>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: ({ userId, timezone }, ctx) => {
    if (pending?.userId === userId) pending = undefined
    return writeTimezone(timezone, ctx.capturedTeamId)
  },
})

async function writeTimezone(timezone: string, teamId: string) {
  if (!teamId || !timezone) return
  const { data } = await putUsersMe({
    headers: dataPlaneTeamHeaders(teamId),
    body: { timezone },
    signal: AbortSignal.timeout(3000),
    throwOnError: true,
  })
  appQueryClient.setQueryData(authKeys.dataPlaneMe(teamId), data)
  void appQueryClient.invalidateQueries({ queryKey: [QUERY_KEY_HEADS.bots, 'settings', teamId] })
}
