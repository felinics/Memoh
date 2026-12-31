import { useRouter } from '@tanstack/react-router'
import { Button, CalloutBanner } from '@memohai/ui'
import { invalidateAccessSessionCache, normalizeTeamRole, useTeamsQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from './errors'

interface FreeTeamLimitNoticeProps {
  readonly refreshing?: boolean
  readonly onRefresh?: () => void
  readonly error?: unknown
}

export function FreeTeamLimitNotice({ refreshing, onRefresh, error }: FreeTeamLimitNoticeProps) {
  const m = useMessages()
  const router = useRouter()
  const teams = useTeamsQuery()
  // The quota is per owner. The storefront does not say which owned team
  // occupies it, so offer a choice without preselecting a paid plan.
  const owned = teams.data?.filter((team) => normalizeTeamRole(team.role) === 'TEAM_ROLE_OWNER') ?? []

  async function viewPlans(teamId: string) {
    const entry = router.history.location
    await invalidateAccessSessionCache()
    if (entry === router.history.location) {
      router.history.push(`/plans?team_id=${encodeURIComponent(teamId)}`)
    }
  }

  return (
    <CalloutBanner
      tone="warning"
      description={m.auth_instance_freeTeamLimitReached()}
      details={error || teams.error ? <ErrorCorrelation error={error ?? teams.error} compact /> : undefined}
    >
      <div className="flex flex-wrap gap-2">
        {owned.map((team) => (
          <Button
            key={team.team_id}
            type="button"
            size="sm"
            variant="secondary"
            className="max-w-full"
            onClick={() => void viewPlans(team.team_id)}
          >
            <span className="truncate">{m.auth_instance_viewTeamPlans({ name: team.name || team.slug || team.team_id })}</span>
          </Button>
        ))}
        <Button
          type="button"
          size="sm"
          variant="ghost"
          disabled={teams.isFetching || refreshing}
          onClick={() => {
            void teams.refetch()
            onRefresh?.()
          }}
        >
          {m.auth_instance_retry()}
        </Button>
      </div>
    </CalloutBanner>
  )
}
