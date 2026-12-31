import { Button } from '@memohai/ui'
import { useRouter } from '@tanstack/react-router'
import { useLayoutEffect, useRef } from 'react'
import {
  classifyRuntimeFailure,
  classifyRuntimeStatus,
  getAuthRequestVersion,
  getCurrentTeamId,
  invalidateAccessSessionCache,
  useTeamRuntimeQuery,
  useTeamsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { clearPendingReturnTo } from '@/shared/routing'

// The URL and cached profile can stay unchanged while the workspace is hidden
// or replaced by the account-change screen. Old requests must not navigate it.
export function useSetupRequest(teamId: string) {
  const router = useRouter()
  const revision = useRef(0)
  useLayoutEffect(() => () => { revision.current++ }, [teamId])

  return () => {
    const entry = router.history.location
    const authVersion = getAuthRequestVersion()
    const started = revision.current
    return {
      authVersion,
      isCurrent: () => started === revision.current && entry === router.history.location
        && teamId === getCurrentTeamId() && authVersion === getAuthRequestVersion(),
    }
  }
}

export function useTeamReadiness(teamId: string, enabled: boolean) {
  const m = useMessages()
  const query = useTeamRuntimeQuery(teamId, {
    enabled,
    refetchInterval: ({ state }) => enabled && !state.error
      && classifyRuntimeStatus(state.data?.status) === 'provisioning' ? 1500 : false,
  })
  // Never treat an old READY entry as proof when a new status read failed.
  const state = !enabled || !query.isFetchedAfterMount
    ? null
    : query.isError
      ? classifyRuntimeFailure(query.error)
      : classifyRuntimeStatus(query.data?.status)
  const failed = state === 'failed' || state === 'unavailable' || state === 'unknown'
  const [title, subtitle] = state === 'failed'
    ? [m.auth_instance_failedTitle(), m.auth_instance_failedSubtitle()]
    : state === 'unavailable'
      ? [m.auth_teamUnavailableTitle(), m.auth_teamUnavailableSubtitle()]
      : state === 'unknown'
        ? [m.auth_teamCheckTitle(), m.auth_teamCheckSubtitle()]
        : [m.auth_instance_loadingTitle(), m.auth_instance_loadingSubtitle()]
  return { query, state, failed, title, subtitle }
}

export function OtherTeamActions({ teamId }: { teamId: string }) {
  const router = useRouter()
  const m = useMessages()
  const teams = useTeamsQuery()
  if (!teams.isSuccess) return null
  const alternatives = teams.data.filter((team) => team.team_id && team.team_id !== teamId)
  if (!alternatives.length) return null

  function switchTeam(nextId: string) {
    if (getCurrentTeamId() !== teamId) return
    // Leave the original deep link behind. It may reference a Bot, session
    // or subscription that must never be opened under the replacement team.
    clearPendingReturnTo()
    void invalidateAccessSessionCache()
    router.history.replace('/?' + new URLSearchParams({ team_id: nextId }).toString())
  }

  return (
    <div className="flex max-h-44 w-full flex-col gap-1 overflow-auto">
      {alternatives.map((team) => (
        <Button key={team.team_id} type="button" variant="secondary" size="sm" onClick={() => switchTeam(team.team_id)}>
          <span className="truncate">{m.auth_switchToTeam({ name: team.name || team.slug || team.team_id })}</span>
        </Button>
      ))}
    </div>
  )
}
