import type { HostLocalRuntimeBridge, HostLocalRuntimeState } from '@memohai/core/host'
import { useRouter, useRouterState } from '@tanstack/react-router'
import {
  Badge,
  Button,
  ConfirmPopover,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  IconButton,
  InlineLoadingRow,
  Input,
  MobileTopBarButton,
  ModalShellTitleAction,
  SettingsRow,
  SettingsSection,
  Spinner,
  StatusDot,
  Switch,
  TargetScope,
  useTargetAvailability,
  useIsMobileViewport,
  type StatusDotStatus,
} from '@memohai/ui'
import { Plus, Settings, Trash2 } from 'lucide-react'
import { useEffect, useEffectEvent, useState } from 'react'
import { toast } from 'sonner'
import {
  useComputerAccessQuery,
  useCurrentTeamId,
  type RemoteRuntimeRecord,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { type Messages, useMessages } from '@/infra/i18n'
import {
  BotComputerAccessDialog,
  ComputerAccessList,
  useComputerConnection,
} from '@/shared/computer-access'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { ErrorCorrelation } from '@/shared/errors'
import { toastApiError } from '@/shared/feedback/toast-error'
import { buildSettingsHash, parseSettingsHash } from '@/shared/routing'

type ScopedLocalRuntimeState = HostLocalRuntimeState & { readonly teamId?: string }

function resolveDesktopRuntimeStatusLabel(status: HostLocalRuntimeState['status'] | undefined, m: Messages): string {
  switch (status) {
    case 'connected':
      return m.runtimes_thisComputer_status_connected()
    case 'connecting':
      return m.runtimes_thisComputer_status_connecting()
    case 'disconnected':
      return m.runtimes_thisComputer_status_disconnected()
    case 'stopped':
      return m.runtimes_thisComputer_status_stopped()
    case 'error':
      return m.runtimes_thisComputer_status_error()
    default:
      return m.runtimes_thisComputer_status_disabled()
  }
}

function resolveDesktopRuntimeStatusDot(status: HostLocalRuntimeState['status'] | undefined): StatusDotStatus {
  switch (status) {
    case 'connected':
      return 'ok'
    case 'error':
      return 'danger'
    default:
      return 'neutral'
  }
}

function accessLabel(m: Messages, count: number, total: number) {
  return count || total
    ? m.runtimes_botAccess({ count: String(count), total: String(Math.max(total, count)) })
    : m.computerAccess_emptyBots()
}

function BotAccessBadge({ count, total }: { readonly count: number; readonly total: number }) {
  const m = useMessages()
  const label = accessLabel(m, count, total)
  if (!count && !total) return <span className="shrink-0 text-[12px] text-ink-3">{label}</span>
  return (
    <Badge variant={count ? 'surface' : 'neutral'} size="xs" className="shrink-0 tabular-nums">
      {label}
    </Badge>
  )
}

async function fetchDesktopRuntimeState(params: {
  readonly bridge: HostLocalRuntimeBridge
  readonly onLoadingStart: () => void
  readonly onState: (state: HostLocalRuntimeState) => void
  readonly onError: () => void
  readonly onFinally: () => void
}) {
  params.onLoadingStart()
  try {
    const state = await params.bridge.getState()
    params.onState(state)
  } catch {
    params.onError()
  } finally {
    params.onFinally()
  }
}

async function pauseOrResumeDesktopRuntime(params: {
  readonly bridge: HostLocalRuntimeBridge
  readonly enabled: boolean
  readonly onState: (state: HostLocalRuntimeState) => void
  readonly onFinally: () => void
}, m: Messages) {
  try {
    const next = await params.bridge.setPaused(!params.enabled)
    params.onState(next)
  } catch (error) {
    toastApiError(
      error,
      params.enabled ? m.runtimes_thisComputer_enableFailed() : m.runtimes_thisComputer_disableFailed(),
    )
  } finally {
    params.onFinally()
  }
}

async function retireDesktopRuntime(params: {
  readonly bridge: HostLocalRuntimeBridge
  readonly targetId: string | undefined
  readonly shouldDeleteOnServer: boolean
  readonly deleteRuntime: (input: { readonly id: string }) => Promise<unknown>
  readonly refetchRuntimes: () => Promise<unknown>
  readonly onState: (state: ScopedLocalRuntimeState) => void
  readonly onFinally: () => void
}, m: Messages) {
  try {
    if (params.targetId && params.shouldDeleteOnServer) {
      try {
        await params.deleteRuntime({ id: params.targetId })
      } catch (error) {
        const status =
          typeof error === 'object' && error !== null && 'status' in error
            ? Number((error as { status?: unknown }).status)
            : undefined
        if (status !== 404) {
          throw error
        }
      }
    }
    const next = await params.bridge.configure(null)
    params.onState(next)
  } catch (error) {
    toastApiError(error, m.runtimes_revokeFailed())
  } finally {
    await params.refetchRuntimes()
    params.onFinally()
  }
}

export function RuntimesSettingsPage() {
  const { teamId } = useCurrentTeamId()
  return <TeamRuntimes key={teamId} currentTeamId={teamId} />
}

function TeamRuntimes({ currentTeamId }: { currentTeamId: string }) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const router = useRouter()
  const location = useRouterState({
    select: (state) => ({
      pathname: state.location.pathname,
      searchStr: state.location.searchStr,
      hash: state.location.hash,
    }),
  })

  const host = getBrowserHost()
  const requiresTeamScope = host.getRuntimeConfig().requiresTeamScope
  const native = useNativePanel()
  const desktopRuntimeBridge = host.localRuntime

  const [desktopRuntimeState, setDesktopRuntimeState] = useState<ScopedLocalRuntimeState | null>(null)
  useTargetAvailability('settings.runtimes.this-computer', Boolean(desktopRuntimeBridge))
  const [desktopRuntimeLoading, setDesktopRuntimeLoading] = useState(Boolean(desktopRuntimeBridge))
  const [desktopRuntimeLoadFailed, setDesktopRuntimeLoadFailed] = useState(false)
  const [desktopRuntimeSaving, setDesktopRuntimeSaving] = useState(false)
  const [desktopRuntimeDialogOpen, setDesktopRuntimeDialogOpen] = useState(false)
  const [desktopRuntimeStep, setDesktopRuntimeStep] = useState<'name' | 'access'>('name')
  const [desktopNameDraft, setDesktopNameDraft] = useState('')
  const [desktopNameError, setDesktopNameError] = useState('')
  const [desktopAwaitingId, setDesktopAwaitingId] = useState('')
  const [retiringDesktopRuntimeId, setRetiringDesktopRuntimeId] = useState('')

  const [accessDialogOpen, setAccessDialogOpen] = useState(false)
  const [accessRuntimeId, setAccessRuntimeId] = useState('')

  const computerAccessQuery = useComputerAccessQuery()
  const {
    connectionDialog, connectionOpen, startConnect, restoreComputer, cancelConnection,
    runtimesQuery, botsQuery, createRuntimeMutation, deleteRuntimeMutation,
    attempt, startAttempt, createCredential, discardOffline,
  } = useComputerConnection({
    teamId: currentTeamId,
    listComputers: true,
    desktopAwaitingId,
    onDesktopConnected: () => {
      setDesktopAwaitingId('')
      setDesktopRuntimeStep('access')
    },
  })
  const runtimes = runtimesQuery.data ?? []
  const grants = computerAccessQuery.data?.grants ?? []
  const bots = botsQuery.data?.items ?? []
  const botAccessTotal = bots.length

  function accessCount(runtimeId: string | undefined): number {
    if (!runtimeId) return 0
    return grants.filter((grant) => grant.runtime_id === runtimeId).length
  }

  function revokeMessage(runtime: RemoteRuntimeRecord): string {
    const name = runtime.name || runtime.hostname || runtime.id || ''
    const count = accessCount(runtime.id)
    return count > 0
      ? m.runtimes_revokeDescriptionWithBots({ name, count })
      : m.runtimes_revokeDescription({ name })
  }

  // Desktop runtime bridge subscription & initial load
  async function loadDesktopRuntimeState(): Promise<void> {
    if (!desktopRuntimeBridge) return
    await fetchDesktopRuntimeState({
      bridge: desktopRuntimeBridge,
      onLoadingStart: () => {
        setDesktopRuntimeLoading(true)
        setDesktopRuntimeLoadFailed(false)
      },
      onState: setDesktopRuntimeState,
      onError: () => setDesktopRuntimeLoadFailed(true),
      onFinally: () => setDesktopRuntimeLoading(false),
    })
  }

  const handleRuntimeState = useEffectEvent((state: HostLocalRuntimeState) => {
    setDesktopRuntimeState(state)
    setDesktopRuntimeLoading(false)
    setDesktopRuntimeLoadFailed(false)
    const id = attempt.current?.desktopId
    if (id && (state.status === 'disabled' || (state.runtimeId === id && state.status === 'error'))) {
      handleDesktopDialogOpenChange(false)
    }
  })

  useEffect(() => {
    if (!desktopRuntimeBridge) return
    let active = true
    const unsubscribe = desktopRuntimeBridge.onStateChanged((state) => {
      if (active) handleRuntimeState(state)
    })
    void desktopRuntimeBridge
      .getState()
      .then((state) => {
        if (!active) return
        setDesktopRuntimeState(state)
        setDesktopRuntimeLoadFailed(false)
      })
      .catch(() => {
        if (!active) return
        setDesktopRuntimeLoadFailed(true)
      })
      .finally(() => {
        if (active) setDesktopRuntimeLoading(false)
      })
    return () => {
      active = false
      unsubscribe()
    }
  }, [desktopRuntimeBridge])

  const boundTeamId = desktopRuntimeState?.teamId?.trim() ?? ''

  const desktopRuntimeRegistered =
    desktopRuntimeState?.enabled && desktopRuntimeState.runtimeId
      ? runtimes.find((item) => item.id === desktopRuntimeState.runtimeId)
      : undefined

  // Consume the connect link only if this page remains mounted.
  const openFromLink = useEffectEvent(startConnect)
  useEffect(() => {
    const searchParams = new URLSearchParams(
      location.searchStr.startsWith('?') ? location.searchStr.slice(1) : location.searchStr,
    )
    const parsedHash = parseSettingsHash(location.hash, location.searchStr)
    const hasSearchConnect = searchParams.get('connect') === '1'
    const hasHashConnect = parsedHash?.embeddedParams.connect === '1'
    if (!hasSearchConnect && !hasHashConnect) return

    if (hasSearchConnect) {
      searchParams.delete('connect')
    }
    const nextSearch = searchParams.toString()
    const nextHash = hasHashConnect
      ? buildSettingsHash(parsedHash?.section ?? 'runtimes', parsedHash?.subpath)
      : location.hash
    let cancelled = false
    queueMicrotask(() => {
      if (cancelled) return
      router.history.replace(
        `${location.pathname}${nextSearch ? `?${nextSearch}` : ''}${nextHash}`,
      )
      void openFromLink()
    })
    return () => { cancelled = true }
  }, [location.hash, location.pathname, location.searchStr, router])

  function openAccessDialog(runtime: RemoteRuntimeRecord): void {
    if (!runtime.id) return
    setAccessRuntimeId(runtime.id)
    setAccessDialogOpen(true)
  }

  async function revokeRuntime(runtime: RemoteRuntimeRecord): Promise<void> {
    if (!runtime.id) return
    try {
      await deleteRuntimeMutation.mutateAsync({ id: runtime.id })
      toast.success(m.runtimes_revokeSuccess())
    } catch (error) {
      toastApiError(error, m.runtimes_revokeFailed())
    }
  }

  const desktopRuntimeName = (() => {
    if (!desktopRuntimeState) return ''
    if (desktopRuntimeState.runtimeName) return desktopRuntimeState.runtimeName
    const registered = runtimes.find((item) => item.id === desktopRuntimeState.runtimeId)
    return registered?.name || desktopRuntimeState.deviceName || m.runtimes_thisComputer_fallbackName()
  })()

  const desktopRuntimeActive =
    Boolean(desktopRuntimeState?.enabled)
    && desktopRuntimeState?.status !== 'stopped'

  const desktopRuntimeLabel = desktopRuntimeState?.enabled
    ? desktopRuntimeName
    : m.runtimes_thisComputer_allow()

  const desktopRuntimeDescription =
    desktopRuntimeState?.error
    || (!desktopRuntimeState?.enabled
      ? m.runtimes_thisComputer_description()
      : desktopRuntimeActive
        ? m.runtimes_thisComputer_enabledDescription()
        : m.runtimes_thisComputer_pausedDescription())

  async function toggleDesktopRuntime(enabled: boolean): Promise<void> {
    if (
      !desktopRuntimeBridge
      || !desktopRuntimeState
      || desktopRuntimeSaving
    ) {
      return
    }
    if (enabled === desktopRuntimeActive) return

    if (enabled && !desktopRuntimeState.enabled) {
      setDesktopNameDraft(desktopRuntimeState.deviceName || '')
      setDesktopNameError('')
      setDesktopRuntimeStep('name')
      setDesktopRuntimeDialogOpen(true)
      return
    }

    setDesktopRuntimeSaving(true)
    await pauseOrResumeDesktopRuntime({
      bridge: desktopRuntimeBridge,
      enabled,
      onState: setDesktopRuntimeState,
      onFinally: () => setDesktopRuntimeSaving(false),
    }, m)
  }

  async function submitDesktopRuntimeName(): Promise<void> {
    const trimmed = desktopNameDraft.trim()
    if (!trimmed) {
      setDesktopNameError(m.runtimes_connectDialog_nameRequired())
      return
    }
    if (!desktopRuntimeBridge || desktopRuntimeSaving || desktopAwaitingId) return
    setDesktopNameError('')
    setDesktopRuntimeSaving(true)

    const current = startAttempt()
    try {
      const credential = await createCredential(trimmed, current)
      if (!credential) return
      current.desktopId = credential.id
      const next = await desktopRuntimeBridge.configure({
        runtimeId: credential.id,
        name: trimmed,
        key: credential.key,
        teamId: credential.team_id?.trim() || currentTeamId || undefined,
      })
      // configure() persists the binding. Closing stops new grants, but must
      // not revoke an already configured device while it is still connecting.
      setDesktopRuntimeState((state) => state?.runtimeId === credential.id ? state : next)
      if (attempt.current !== current) return
      if (next.status === 'error' || next.status === 'disabled') handleDesktopDialogOpenChange(false)
      else setDesktopAwaitingId(credential.id)
    } catch (error) {
      if (current.desktopId) discardOffline(current.desktopId)
      if (attempt.current === current) toastApiError(error, m.runtimes_thisComputer_enableFailed())
    } finally {
      setDesktopRuntimeSaving(false)
    }
  }

  async function removeDesktopRuntime(): Promise<void> {
    if (
      !desktopRuntimeBridge
      || !desktopRuntimeState
      || desktopRuntimeSaving
    ) {
      return
    }
    setDesktopRuntimeSaving(true)
    const targetId = desktopRuntimeState.runtimeId
    const shouldDeleteOnServer = Boolean(
      targetId
      && (desktopRuntimeRegistered
        || !requiresTeamScope
        || (boundTeamId && boundTeamId === currentTeamId)),
    )
    setRetiringDesktopRuntimeId(targetId ?? '')
    await retireDesktopRuntime({
      bridge: desktopRuntimeBridge,
      targetId,
      shouldDeleteOnServer,
      deleteRuntime: (input) => deleteRuntimeMutation.mutateAsync(input),
      refetchRuntimes: () => runtimesQuery.refetch(),
      onState: setDesktopRuntimeState,
      onFinally: () => {
        setRetiringDesktopRuntimeId('')
        setDesktopRuntimeSaving(false)
      },
    }, m)
  }

  function handleDesktopDialogOpenChange(nextOpen: boolean) {
    setDesktopRuntimeDialogOpen(nextOpen)
    if (nextOpen) {
      setDesktopRuntimeStep('name')
      setDesktopNameError('')
    } else {
      cancelConnection()
      setDesktopAwaitingId('')
    }
  }

  const runtimeItems = runtimes.filter(
    (runtime) =>
      runtime.id !== desktopRuntimeState?.runtimeId
      && runtime.id !== retiringDesktopRuntimeId,
  )

  const accessRuntime = accessRuntimeId
    ? (() => {
        const match = runtimes.find((item) => item.id === accessRuntimeId)
        return {
          id: accessRuntimeId,
          name: match?.name || match?.hostname || accessRuntimeId,
        }
      })()
    : null

  const desktopRemoveMessage = desktopRuntimeRegistered
    ? revokeMessage(desktopRuntimeRegistered)
    : m.runtimes_revokeDescription({ name: desktopRuntimeName })

  if (native) {
    if (connectionOpen) return connectionDialog
    if (accessDialogOpen && accessRuntime) {
      return (
        <ComputerAccessList
          runtime={accessRuntime}
          nativePage={{ close: () => setAccessDialogOpen(false), done: m.computerAccess_done() }}
        />
      )
    }
    const failed = runtimesQuery.isError && !runtimesQuery.data
    return (
      <NativePanel
        name="runtimes"
        pageTarget="settings.runtimes.list"
        action={settings.action('connect', m.runtimes_connect(), startConnect, { disabled: createRuntimeMutation.isPending })}
        loading={runtimesQuery.isPending}
        groups={[
          failed && settings.group(undefined,
            settings.info(m.runtimes_loadFailed(), m.runtimes_loadFailedDescription()),
            settings.action('retry', m.runtimes_retry(), () => void runtimesQuery.refetch())),
          !failed && !runtimesQuery.isPending && !runtimeItems.length && settings.group(undefined,
            settings.info(m.runtimes_emptyTitle(), m.runtimes_emptyDescription())),
          ...runtimeItems.map(runtime => {
            const id = runtime.id ?? ''
            return settings.group(undefined,
              settings.info(runtime.name || runtime.hostname || id, accessLabel(m, accessCount(id), botAccessTotal), {
                value: runtime.online ? m.runtimes_status_online() : m.runtimes_status_offline(),
              }),
              !runtime.online && Boolean(runtime.key) &&
                settings.action(`restore:${id}`, m.computerConnect_restore(), () => restoreComputer(runtime)),
              settings.action(`access:${id}`, m.runtimes_manageAccess(), () => openAccessDialog(runtime), { tone: 'link' }),
              settings.action(`revoke:${id}`, m.runtimes_revoke(), () => revokeRuntime(runtime), {
                tone: 'danger',
                confirm: { title: m.runtimes_revokeTitle(), description: revokeMessage(runtime) },
              }),
            )
          }),
        ]}
      />
    )
  }

  return (
    <TargetScope prefix="settings.runtimes">
      <ModalShellTitleAction>
        {isMobile ? (
          <MobileTopBarButton
            label={desktopRuntimeBridge ? m.runtimes_connectOther() : m.runtimes_connect()}
            disabled={createRuntimeMutation.isPending}
            onClick={() => void startConnect()}
          >
            {createRuntimeMutation.isPending ? (
              <Spinner size="sm" />
            ) : (
              <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
            )}
          </MobileTopBarButton>
        ) : (
          <Button
            type="button"
            variant="primary"
            size="sm"
            loading={createRuntimeMutation.isPending}
            leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
            onClick={() => void startConnect()}
          >
            {desktopRuntimeBridge ? m.runtimes_connectOther() : m.runtimes_connect()}
          </Button>
        )}
      </ModalShellTitleAction>

      <div className="flex flex-col gap-6">

        {desktopRuntimeBridge && (
          <SettingsSection title={m.runtimes_thisComputer_title()} target="this-computer">
            {desktopRuntimeLoading ? (
              <InlineLoadingRow surface="card-row">
                {m.runtimes_thisComputer_loading()}
              </InlineLoadingRow>
            ) : desktopRuntimeLoadFailed ? (
              <SettingsRow
                label={m.runtimes_thisComputer_loadFailed()}
                description={m.runtimes_thisComputer_loadFailedDescription()}
              >
                <Button
                  type="button"
                  variant="secondary"
                  size="xs"
                  onClick={() => void loadDesktopRuntimeState()}
                >
                  {m.runtimes_retry()}
                </Button>
              </SettingsRow>
            ) : desktopRuntimeState ? (
              <SettingsRow
                stack="sm"
                className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
              >
                <div className="min-w-0 flex-1">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <span className="truncate text-[14px] font-medium text-ink">
                      {desktopRuntimeLabel}
                    </span>
                    {desktopRuntimeRegistered && (
                      <BotAccessBadge
                        count={accessCount(desktopRuntimeRegistered.id)}
                        total={botAccessTotal}
                      />
                    )}
                  </div>
                  <p className="mt-0.5 text-[12.5px] text-ink-3">{desktopRuntimeDescription}</p>
                </div>

                <div className="flex shrink-0 items-center gap-2 max-md:w-full max-md:flex-wrap">
                  <span className="flex items-center gap-1.5 text-[12px] text-ink-3 max-md:mr-auto">
                    <StatusDot
                      status={resolveDesktopRuntimeStatusDot(desktopRuntimeState.status)}
                      size="xs"
                    />
                    <span>
                      {resolveDesktopRuntimeStatusLabel(desktopRuntimeState.status, m)}
                    </span>
                  </span>

                  {desktopRuntimeRegistered && (
                    <IconButton
                      label={m.runtimes_manageAccess()}
                      size="xs"
                      onClick={() => openAccessDialog(desktopRuntimeRegistered)}
                      className="max-md:size-9"
                    >
                      <Settings size={14} strokeWidth={1.65} aria-hidden="true" />
                    </IconButton>
                  )}

                  {desktopRuntimeState.enabled && (
                    <ConfirmPopover
                      title={m.runtimes_revokeTitle()}
                      description={desktopRemoveMessage}
                      cancelLabel={m.common_cancel()}
                      confirmLabel={m.runtimes_revoke()}
                      destructive
                      onConfirm={removeDesktopRuntime}
                      trigger={
                        <IconButton
                          label={m.runtimes_revoke()}
                          size="xs"
                          disabled={desktopRuntimeSaving}
                          className="max-md:size-9"
                        >
                          <Trash2 size={14} strokeWidth={1.65} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                  )}

                  <Switch
                    checked={desktopRuntimeActive}
                    disabled={desktopRuntimeSaving}
                    aria-label={m.runtimes_thisComputer_allow()}
                    onCheckedChange={(checked) => void toggleDesktopRuntime(checked)}
                  />
                </div>
              </SettingsRow>
            ) : null}
          </SettingsSection>
        )}

        <SettingsSection
          title={desktopRuntimeBridge ? m.runtimes_otherComputers() : undefined}
          target="list"
        >
          {runtimesQuery.isPending && runtimesQuery.data === undefined ? (
            <InlineLoadingRow surface="card-row">
              {m.runtimes_loadingComputers()}
            </InlineLoadingRow>
          ) : runtimesQuery.isError && runtimesQuery.data === undefined ? (
            <SettingsRow
              label={m.runtimes_loadFailed()}
              description={m.runtimes_loadFailedDescription()}
              align="start"
            >
              <div className="flex flex-col items-end gap-1.5">
                <Button
                  type="button"
                  variant="secondary"
                  size="xs"
                  onClick={() => void runtimesQuery.refetch()}
                >
                  {m.runtimes_retry()}
                </Button>
                <ErrorCorrelation error={runtimesQuery.error} compact />
              </div>
            </SettingsRow>
          ) : runtimeItems.length === 0 ? (
            <div className="px-4 py-8 text-center">
              <p className="text-[13.5px] font-medium text-ink">
                {desktopRuntimeBridge
                  ? m.runtimes_emptyOtherTitle()
                  : m.runtimes_emptyTitle()}
              </p>
              <p className="mx-auto mt-1 max-w-md text-[12.5px] leading-relaxed text-ink-3">
                {desktopRuntimeBridge
                  ? m.runtimes_emptyOtherDescription()
                  : m.runtimes_emptyDescription()}
              </p>
            </div>
          ) : (
            runtimeItems.map((runtime) => {
              const id = runtime.id ?? ''
              const name = runtime.name || runtime.hostname || id
              const count = accessCount(id)
              return (
                <SettingsRow
                  key={id}
                  stack="sm"
                  className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
                >
                  <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
                    <span className="truncate text-[14px] font-medium text-ink">{name}</span>
                    <BotAccessBadge count={count} total={botAccessTotal} />
                  </div>

                  <div className="flex shrink-0 items-center gap-2 max-md:w-full max-md:flex-wrap">
                    <span className="flex items-center gap-1.5 text-[12px] text-ink-3 max-md:mr-auto">
                      <StatusDot status={runtime.online ? 'ok' : 'neutral'} size="xs" />
                      <span>
                        {runtime.online
                          ? m.runtimes_status_online()
                          : m.runtimes_status_offline()}
                      </span>
                    </span>

                    {!runtime.online && runtime.key && (
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        onClick={() => restoreComputer(runtime)}
                        className="max-md:h-8"
                      >
                        {m.computerConnect_restore()}
                      </Button>
                    )}

                    <IconButton
                      label={m.runtimes_manageAccess()}
                      size="xs"
                      onClick={() => openAccessDialog(runtime)}
                      className="max-md:size-9"
                    >
                      <Settings size={14} strokeWidth={1.65} aria-hidden="true" />
                    </IconButton>

                    <ConfirmPopover
                      title={m.runtimes_revokeTitle()}
                      description={revokeMessage(runtime)}
                      cancelLabel={m.common_cancel()}
                      confirmLabel={m.runtimes_revoke()}
                      destructive
                      onConfirm={() => revokeRuntime(runtime)}
                      trigger={
                        <IconButton label={m.runtimes_revoke()} size="xs" className="max-md:size-9">
                          <Trash2 size={14} strokeWidth={1.65} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                  </div>
                </SettingsRow>
              )
            })
          )}
        </SettingsSection>

        {connectionDialog}

        <BotComputerAccessDialog
          open={accessDialogOpen}
          onOpenChange={setAccessDialogOpen}
          runtime={accessRuntime}
        />

        {desktopRuntimeBridge && (
          <Dialog open={desktopRuntimeDialogOpen} onOpenChange={handleDesktopDialogOpenChange}>
            <DialogContent size={desktopRuntimeStep === 'name' ? 'md' : 'lg'} showClose>
              {desktopRuntimeStep === 'name' ? (
                <form
                  onSubmit={(event) => {
                    event.preventDefault()
                    void submitDesktopRuntimeName()
                  }}
                >
                  <DialogHeader className="pr-8">
                    <DialogTitle>{m.runtimes_thisComputer_dialogTitle()}</DialogTitle>
                    <DialogDescription>
                      {m.runtimes_thisComputer_dialogDescription()}
                    </DialogDescription>
                  </DialogHeader>

                  <div className="mt-4">
                    <FieldStack
                      label={m.runtimes_connectDialog_name()}
                      htmlFor="desktop-runtime-name"
                      error={desktopNameError || undefined}
                    >
                      <Input
                        id="desktop-runtime-name"
                        value={desktopNameDraft}
                        placeholder={m.runtimes_connectDialog_namePlaceholder()}
                        autoComplete="off"
                        invalid={Boolean(desktopNameError)}
                        onChange={(event) => {
                          setDesktopNameDraft(event.target.value)
                          if (desktopNameError) setDesktopNameError('')
                        }}
                      />
                    </FieldStack>
                  </div>

                  <DialogFooter>
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      disabled={desktopRuntimeSaving}
                      onClick={() => handleDesktopDialogOpenChange(false)}
                    >
                      {m.common_cancel()}
                    </Button>
                    <Button
                      type="submit"
                      variant="primary"
                      size="sm"
                      loading={
                        desktopRuntimeSaving
                        || Boolean(desktopAwaitingId)
                      }
                    >
                      {m.runtimes_thisComputer_confirm()}
                    </Button>
                  </DialogFooter>
                </form>
              ) : desktopRuntimeRegistered?.id ? (
                <>
                  <DialogHeader className="pr-8">
                    <DialogTitle className="break-words">{desktopRuntimeName}</DialogTitle>
                    <DialogDescription>{m.computerAccess_subtitleRuntime()}</DialogDescription>
                  </DialogHeader>

                  <DialogBody>
                    <ComputerAccessList
                      runtime={{
                        id: desktopRuntimeRegistered.id,
                        name: desktopRuntimeName,
                      }}
                    />
                  </DialogBody>

                  <DialogFooter>
                    <Button
                      type="button"
                      variant="primary"
                      size="sm"
                      onClick={() => handleDesktopDialogOpenChange(false)}
                    >
                      {m.computerConnect_finish()}
                    </Button>
                  </DialogFooter>
                </>
              ) : null}
            </DialogContent>
          </Dialog>
        )}
      </div>
    </TargetScope>
  )
}
