import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  useBotsQuery,
  useCreateRemoteRuntimeMutation,
  useCurrentTeamId,
  useDeleteRemoteRuntimeMutation,
  useRemoteRuntimesQuery,
  type RemoteRuntimeRecord,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useGrantBotsComputerAccess } from './ComputerAccessList'
import { ConnectComputerDialog } from './ConnectComputerDialog'

interface ConnectionAttempt {
  provisionalId?: string
  desktopId?: string
  granting?: boolean
}

// Settings also needs the device list while idle. Chat only polls during enrollment.
export function useComputerConnection({
  teamId,
  listComputers = false,
  desktopAwaitingId,
  onDesktopConnected,
}: {
  teamId?: string
  listComputers?: boolean
  desktopAwaitingId?: string
  onDesktopConnected?: () => void
}) {
  const m = useMessages()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const currentTeamId = teamId ?? activeTeamId
  const [remote, setRemote] = useState<{
    credential: RemoteRuntimeRecord
    existing: boolean
    adoptedName?: string
  } | null>(null)
  const attempt = useRef<ConnectionAttempt | null>(null)
  const awaitingId = desktopAwaitingId || (remote?.adoptedName ? '' : remote?.credential.id)

  const runtimesQuery = useRemoteRuntimesQuery({
    enabled: listComputers || Boolean(awaitingId),
    teamId: currentTeamId,
    refetchInterval: awaitingId ? 1_000 : 5_000,
    refetchIntervalInBackground: Boolean(awaitingId),
  })
  const botsQuery = useBotsQuery({ enabled: listComputers || Boolean(awaitingId), teamId: currentTeamId })

  const createRuntimeMutation = useCreateRemoteRuntimeMutation()
  const deleteRuntimeMutation = useDeleteRemoteRuntimeMutation()
  const { grantBots } = useGrantBotsComputerAccess()

  function discardOffline(id: string) {
    void deleteRuntimeMutation.mutateAsync({ id, teamId: currentTeamId, onlyIfOffline: true })
      .catch((error) => toastApiError(error, m.runtimes_revokeFailed()))
  }

  function cancelConnection() {
    const previous = attempt.current
    attempt.current = null
    if (previous?.provisionalId) discardOffline(previous.provisionalId)
  }

  function startAttempt() {
    cancelConnection()
    const next: ConnectionAttempt = {}
    attempt.current = next
    return next
  }

  const cancelOnUnmount = useEffectEvent(cancelConnection)
  useLayoutEffect(() => () => cancelOnUnmount(), [])

  const online = awaitingId && runtimesQuery.isSuccess
    ? runtimesQuery.data.find((item) => item.id === awaitingId && item.online)
    : undefined
  const handleOnline = useEffectEvent(async (id: string) => {
    const current = attempt.current
    if (!current || current.granting || id !== awaitingId) return
    current.provisionalId = undefined
    current.granting = true
    const name = online?.name || online?.hostname || id
    if (remote) {
      toast.success(m.runtimes_computerOnline({ name }))
      if (remote.existing) {
        cancelConnection()
        setRemote(null)
        return
      }
    }
    const active = () => attempt.current === current
    try {
      const list = botsQuery.data ?? (await botsQuery.refetch({ throwOnError: true })).data
      const botIds = (list?.items ?? []).map((bot) => bot.id?.trim() ?? '').filter(Boolean)
      const failures = await grantBots(id, botIds, currentTeamId, active)
      if (active() && failures.length) toastApiError(failures[0], m.computerAccess_updateFailed())
    } catch (error) {
      if (active()) toastApiError(error, m.computerAccess_updateFailed())
    }
    if (!active()) return
    if (remote) {
      setRemote({ ...remote, adoptedName: name })
    } else {
      attempt.current = null
      onDesktopConnected?.()
    }
  })

  useEffect(() => {
    const id = online?.id
    if (!id) return
    // A close or team change in the same render must win before granting access.
    let cancelled = false
    queueMicrotask(() => {
      if (!cancelled) void handleOnline(id)
    })
    return () => { cancelled = true }
  }, [online?.id])

  async function createCredential(name: string, current: ConnectionAttempt) {
    const created = await createRuntimeMutation.mutateAsync({ body: { name }, teamId: currentTeamId })
    if (attempt.current !== current || !created?.id || !created.key) {
      if (created?.id) discardOffline(created.id)
      if (attempt.current === current) toast.error(m.runtimes_thisComputer_invalidCredential())
      return null
    }
    return { ...created, id: created.id, key: created.key }
  }

  async function startConnect(): Promise<void> {
    if (createRuntimeMutation.isPending) return
    const current = startAttempt()
    try {
      const credential = await createCredential('', current)
      if (!credential) return
      current.provisionalId = credential.id
      setRemote({ credential, existing: false })
    } catch (error) {
      if (attempt.current === current) toastApiError(error, m.runtimes_connectDialog_createFailed())
    }
  }

  function restoreComputer(runtime: RemoteRuntimeRecord): void {
    startAttempt()
    setRemote({ credential: runtime, existing: true })
  }

  const connectionDialog = (
    <ConnectComputerDialog
      open={Boolean(remote)}
      onOpenChange={(open) => {
        if (!open) {
          cancelConnection()
          setRemote(null)
        }
      }}
      credential={remote?.credential ?? null}
      existing={remote?.existing}
      adoptedName={remote?.adoptedName}
      readFailed={runtimesQuery.isError}
      onRetry={() => void runtimesQuery.refetch()}
    />
  )

  return {
    connectionDialog, connectionOpen: Boolean(remote), startConnect, restoreComputer, cancelConnection,
    runtimesQuery, botsQuery, createRuntimeMutation, deleteRuntimeMutation,
    attempt, startAttempt, createCredential, discardOffline,
  }
}
