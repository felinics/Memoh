import { useEffect, useState, useSyncExternalStore, type ReactNode } from 'react'
import { useRouter } from '@tanstack/react-router'
import { Button } from '@memohai/ui'
import {
  browserSessionEnded,
  getAuthSessionVersion,
  notifyAuthSessionCleared,
  onAuthSessionCleared,
  onBrowserSessionChange,
  useCurrentTeamId,
  useCurrentUserQuery,
  useTeamsQuery,
  WorkspaceAccountChangedError,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { AuthFullscreenLayout } from '@/pages/auth/AuthFullscreenLayout'
import { clearPendingReturnTo } from '@/shared/routing'

interface WorkspaceAccessProps {
  children: ReactNode
  requireTeam?: boolean
}

async function returnHomeFresh(): Promise<void> {
  clearPendingReturnTo()
  try {
    await notifyAuthSessionCleared('logout')
  } finally {
    window.location.replace('/')
  }
}

export function WorkspaceAccess(props: WorkspaceAccessProps) {
  const session = useSyncExternalStore(onAuthSessionCleared, getAuthSessionVersion)
  return <WorkspaceMembership key={session} {...props} />
}

function WorkspaceMembership({ children, requireTeam = true }: WorkspaceAccessProps) {
  const m = useMessages()
  const router = useRouter()
  const { teamId } = useCurrentTeamId()
  const user = useCurrentUserQuery({ enabled: false })
  const [accountId] = useState(user.data?.id)
  const teams = useTeamsQuery({ enabled: Boolean(teamId) || !requireTeam })
  const { refetch } = teams

  useEffect(() => {
    let revision = 0
    const stop = onBrowserSessionChange(async (change) => {
      const request = ++revision
      if (change === 'logout' && await browserSessionEnded() && request === revision) {
        await notifyAuthSessionCleared('logout')
        router.history.replace('/login')
        return
      }
      if (request === revision) void refetch()
    })
    return () => {
      revision++
      stop()
    }
  }, [refetch, router])

  const [changed, setChanged] = useState(false)
  const identityChanged = teams.error instanceof WorkspaceAccountChangedError
    || Boolean(accountId && user.data?.id && accountId !== user.data.id)
  if (identityChanged && !changed) setChanged(true)
  if (changed && !identityChanged && teams.isSuccess && teams.fetchStatus === 'idle') {
    setChanged(false)
  }

  if (requireTeam && !teamId) return null
  const missing = requireTeam && teams.data && !teams.data.some((team) => team.team_id === teamId)
  if (!changed && !missing) return children

  return (
    <AuthFullscreenLayout
      title={changed ? m.auth_accountChangedTitle() : m.auth_teamUnavailableTitle()}
      subtitle={changed ? m.auth_accountChangedSubtitle() : m.auth_teamUnavailableSubtitle()}
    >
      <div className="flex flex-1 flex-col gap-4 md:flex-none">
        <Button variant="primary" loading={teams.isFetching} onClick={() => void teams.refetch()}>
          {m.auth_instance_retry()}
        </Button>
        <Button
          variant="secondary"
          onClick={() => {
            void returnHomeFresh()
          }}
        >
          {m.common_returnHome()}
        </Button>
      </div>
    </AuthFullscreenLayout>
  )
}
