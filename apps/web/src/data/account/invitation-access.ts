import { useQuery } from '@tanstack/react-query'
import { getAuthRequestVersion } from '../sync/auth-session'
import { authKeys, fetchCurrentUser } from './auth.queries'
import {
  fetchTeams,
  resolveInvitationToken,
  WorkspaceAccountChangedError,
} from './teams.queries'

async function checkAccess(teamId: string, userId: string, signal: AbortSignal): Promise<'missing' | 'projecting' | 'ready'> {
  async function checkSession(probe: AbortSignal) {
    if ((await fetchCurrentUser(probe)).id !== userId) {
      throw new WorkspaceAccountChangedError()
    }
  }

  // History survives both reload and login changes in another tab. A shared
  // membership alone cannot prove that this is the accepting account.
  await checkSession(signal)
  const teams = await fetchTeams(signal)
  if (!teams.some((team) => team.team_id === teamId)) return 'missing'

  await checkSession(signal)
  return 'ready'
}

export function useInviteAccessQuery(teamId: string, userId: string, session: number, pendingToken?: string) {
  return useQuery({
    queryKey: [...authKeys.all, 'invite-access', teamId, userId, session, pendingToken],
    networkMode: 'always',
    refetchOnMount: 'always',
    gcTime: 0,
    retry: false,
    queryFn: async ({ signal }) => {
      const version = getAuthRequestVersion()
      const timeout = AbortSignal.timeout(12_000)
      const request = typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timeout]) : signal
      const access = await checkAccess(teamId, userId, request)
      if (access === 'missing' && pendingToken) {
        // A stale roster and a consumed email invitation can coexist. Only
        // return to the accept form if IAM still offers a valid preview.
        await resolveInvitationToken(pendingToken, request)
      }
      if (version !== getAuthRequestVersion()) throw new WorkspaceAccountChangedError()
      return access
    },
  })
}
