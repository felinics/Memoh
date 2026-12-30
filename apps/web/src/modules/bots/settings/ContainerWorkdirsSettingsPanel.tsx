import { useQueryClient } from '@tanstack/react-query'
import {
  ChevronRight,
  Play,
  RotateCw,
  Trash2,
} from 'lucide-react'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  GroupedCard,
  Button,
  CalloutBanner,
  Collapse,
  ConfirmPopover,
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  InlineLoadingRow,
  Input,
  SettingsRow,
  SettingsSection,
  Spinner,
  Switch,
  TargetScope,
  useTargetAvailability,
  Textarea,
  cn,
  useTargetPendingBarrier,
  useUiTarget,
} from '@memohai/ui'
import {
  UserFacingError,
  apiErrorCorrelation,
  apiErrorStatus,
  containerKeys,
  containerLayerProgressPercent,
  isContainerCreateStreamEvent,
  openContainerCreateStream,
  resolveApiErrorMessage,
  useBotQuery,
  useCancelContainerRemovalMutation,
  useContainerMetricsQuery,
  useContainerQuery,
  useContainerSnapshotsQuery,
  useCreateContainerSnapshotMutation,
  useCurrentTeamId,
  useDeleteContainerMutation,
  useRestoreContainerDataMutation,
  useRollbackContainerSnapshotMutation,
  useServerCapabilitiesQuery,
  useStartContainerMutation,
  useStopContainerMutation,
  type ContainerCreateLayerStatus,
} from '@/data'
import { getMessages, useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { toastApiError } from '@/shared/feedback/toast-error'
import { formatDateTime, formatRelativeTime } from '@/shared/format'
import {
  ContainerCreateProgress,
  type ContainerCreateProgressState,
} from './container/ContainerCreateProgress'
import { RemoteTargetsSection } from './container/RemoteTargetsSection'
import { WorkdirsSection } from './container/WorkdirsSection'
import { workspaceExtensions } from '@/data/edition-extensions'
import {
  buildRuntimeMetricCards,
  canRollbackSnapshot,
  parseCDIDevices,
  rememberedWorkspaceGPU,
  rememberedWorkspaceImage,
  shortenImageRef,
  snapshotDisplayName,
  snapshotSourceText,
  sortManagedSnapshots,
  type ContainerSnapshotLike,
} from './container/container-helpers'
import { formatContainerStatusLabel } from './labels'
import { resolveContainerLiveState } from '../shared/container-state'
import { resolveBotWorkspaceBackend, type BotWorkspaceBackend } from './types'

export interface ContainerWorkdirsSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly workspaceBackend?: BotWorkspaceBackend
}

type ContainerAction =
  | ''
  | 'create'
  | 'start'
  | 'stop'
  | 'restart'
  | 'delete'
  | 'delete-preserve'
  | 'cancel-removal'
  | 'snapshot'
  | 'restore'
  | 'rollback'
  | 'recreate'

const METRICS_POLL_INTERVAL_MS = 10_000
const REMOVAL_POLL_INTERVAL_MS = 1_500

function abortableDelay(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve()
  return new Promise((resolve) => {
    const onAbort = () => {
      clearTimeout(timer)
      resolve()
    }
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort)
      resolve()
    }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}

export function ContainerWorkdirsSettingsPanel({
  botId,
  teamId,
  workspaceBackend: workspaceBackendProp,
}: ContainerWorkdirsSettingsPanelProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const queryClient = useQueryClient()
  const { connectionSettings: ConnectionSettings, maintenance: Maintenance, resourceDialog: ResourceDialog } = workspaceExtensions()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const botQuery = useBotQuery(botId, { teamId })
  const capabilitiesQuery = useServerCapabilitiesQuery({ teamId })
  const labels = workspaceExtensions().storageLabels
  const usesManagedStorage = Boolean(labels) && capabilitiesQuery.data?.cloudRuntime === true
  const snapshotSupported = capabilitiesQuery.data?.snapshotSupported !== false

  const [containerAction, setContainerAction] = useState<ContainerAction>('')
  const [rollbackVersion, setRollbackVersion] = useState<number | null>(null)
  const [createProgress, setCreateProgress] = useState<ContainerCreateProgressState | null>(null)
  const [recreatePromptDismissed, setRecreatePromptDismissed] = useState(false)

  // Dialog states
  const [createDialogOpen, setCreateDialogOpen] = useState(false)
  const [createMoreOptions, setCreateMoreOptions] = useState(false)
  const [createImage, setCreateImage] = useState('')
  const [createRestoreData, setCreateRestoreData] = useState(false)
  const [createGPUEnabled, setCreateGPUEnabled] = useState(false)
  const [createGPUDevices, setCreateGPUDevices] = useState('')

  const [limitsDialogOpen, setLimitsDialogOpen] = useState(false)
  const [snapshotsDialogOpen, setSnapshotsDialogOpen] = useState(false)
  const [detailsDialogOpen, setDetailsDialogOpen] = useState(false)
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false)
  const [deleteKeepData, setDeleteKeepData] = useState(true)
  const [newSnapshotName, setNewSnapshotName] = useState('')

  const mountedRef = useRef(true)
  const abortControllerRef = useRef<AbortController | null>(null)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      abortControllerRef.current?.abort()
      abortControllerRef.current = null
    }
  }, [])

  const containerQuery = useContainerQuery(botId, { teamId })

  const containerInfo = containerQuery.isError ? undefined : containerQuery.data
  const lastError = containerInfo && workspaceExtensions().lastError?.(containerInfo)
  const containerErrorStatus = apiErrorStatus(containerQuery.error)
  const containerMissing = containerQuery.isError && containerErrorStatus === 404
  const containerLoadFailed = containerQuery.isError && containerErrorStatus !== 404

  const effectiveWorkspaceBackend =
    workspaceBackendProp ?? resolveBotWorkspaceBackend(containerInfo?.workspace_backend)
  const isRemoteWorkspace = effectiveWorkspaceBackend === 'remote'

  const removal = containerInfo?.removal
  const removalPending = removal?.state === 'removing'
  const containerBusy =
    containerQuery.isPending || containerAction !== '' || removalPending
  const refetchContainer = containerQuery.refetch

  useEffect(() => {
    if (!removalPending || containerAction === 'recreate') return
    let cancelled = false
    const preserved = Boolean(removal?.preserve_data)
    const lastImage = shortenImageRef(containerInfo?.image)
    const id = setInterval(() => {
      void refetchContainer().then((result) => {
        if (cancelled || !mountedRef.current) return
        if (result.isError && apiErrorStatus(result.error) === 404) {
          cancelled = true
          clearInterval(id)
          setCreateRestoreData(!usesManagedStorage && preserved)
          if (lastImage) setCreateImage(lastImage)
          const messages = getMessages()
          toast.success(
            preserved
              ? (usesManagedStorage
                  ? (labels?.(messages).deletePreserveSuccess ?? '')
                  : messages.bots_container_deletePreserveSuccess())
              : messages.bots_container_deleteSuccess(),
          )
        }
      })
    }, REMOVAL_POLL_INTERVAL_MS)
    return () => {
      cancelled = true
      clearInterval(id)
    }
  }, [
    removalPending,
    removal?.preserve_data,
    containerInfo?.image,
    containerAction,
    labels,
    usesManagedStorage,
    refetchContainer,
  ])

  const hasContainer = Boolean(containerInfo) && !isRemoteWorkspace
  const managedContainer = hasContainer && usesManagedStorage
  const managedControls = containerQuery.isLoading || capabilitiesQuery.isLoading ? undefined : managedContainer
  useTargetAvailability('bot.container.runtime', containerQuery.isLoading ? undefined : !isRemoteWorkspace)
  useTargetAvailability('bot.container.snapshots', containerQuery.isLoading ? undefined : hasContainer)
  useTargetAvailability('bot.container.rebuild', managedControls)
  useTargetAvailability('bot.container.proxy', managedControls)
  const metricsQuery = useContainerMetricsQuery(botId, {
    enabled: hasContainer,
    teamId,
    refetchInterval: hasContainer && !containerBusy ? METRICS_POLL_INTERVAL_MS : false,
    refetchIntervalInBackground: false,
  })
  const snapshotsQuery = useContainerSnapshotsQuery(botId, {
    enabled: hasContainer && snapshotSupported,
    teamId,
  })

  const startContainer = useStartContainerMutation()
  const stopContainer = useStopContainerMutation()
  const deleteContainer = useDeleteContainerMutation()
  const cancelRemoval = useCancelContainerRemovalMutation()
  const restoreData = useRestoreContainerDataMutation()
  const createSnapshot = useCreateContainerSnapshotMutation()
  const rollbackSnapshot = useRollbackContainerSnapshotMutation()

  const bot = botQuery.data
  const botDisplayName = bot?.display_name?.trim() || bot?.name?.trim() || botId
  const botLifecyclePending = bot?.status === 'creating' || bot?.status === 'deleting'
  const botMetadata = (bot?.metadata ?? undefined) as Record<string, unknown> | undefined
  const rememberedImage = rememberedWorkspaceImage(botMetadata)
  const rememberedGPU = rememberedWorkspaceGPU(botMetadata)

  const metricsUnsupported = metricsQuery.data?.supported === false
  const metricsTaskRunning = metricsQuery.data?.status?.task_running
  const containerLive = resolveContainerLiveState(
    containerInfo,
    metricsTaskRunning,
    containerAction !== '' || removalPending,
  )
  const trulyRunning = containerLive.isRunning
  const taskStoppedZombie = containerLive.isZombie
  const hasPreservedData = !usesManagedStorage && Boolean(containerInfo?.has_preserved_data)
  const isLegacy = Boolean(containerInfo?.legacy)
  const resourceLimits = metricsQuery.data?.resource_limits ?? null
  const showRecreateBanner =
    Boolean(resourceLimits?.requires_recreate) && hasContainer && !recreatePromptDismissed
  const storageSoftLimitExceeded =
    resourceLimits?.observed?.storage_over_soft_limit === true

  const runtimeMetrics = buildRuntimeMetricCards(metricsQuery.data, m)
  const sampledAtText = formatRelativeTime(metricsQuery.data?.sampled_at, {
    fallback: '',
    locale,
    m,
  })
  const fullSampledAt = formatDateTime(metricsQuery.data?.sampled_at, {
    fallback: '',
    locale,
    m,
  })

  const metricsUnavailableNote = metricsUnsupported
    ? m.bots_container_metricsUnsupported()
    : metricsTaskRunning === false || taskStoppedZombie
      ? m.bots_container_metricsStopped()
      : m.bots_container_metricsUnavailable()

  const displayedImage = shortenImageRef(containerInfo?.image)
  const displayedCDIDevices = containerInfo?.cdi_devices ?? []
  const managedSnapshots = sortManagedSnapshots(
    (snapshotsQuery.data?.snapshots ?? []) as readonly ContainerSnapshotLike[],
  )
  const showDataRow = snapshotSupported || hasPreservedData

  const runtimeStatusLabel = taskStoppedZombie
    ? m.bots_container_taskStopped()
    : formatContainerStatusLabel(containerInfo?.status, containerLive.taskRunning, m)

  const containerTaskText = !containerInfo
    ? '-'
    : containerLive.rawStatus === 'exited'
      ? m.bots_container_taskCompleted()
      : containerLive.taskRunning === true
        ? m.bots_container_taskRunning()
        : m.bots_container_taskStopped()

  const removalDescription = removal?.state === 'failed'
    ? m.bots_container_removal_failedHint({
        time: formatDateTime(removal.updated_at, { fallback: '-', locale, m }),
      })
    : removal?.preserve_data
      ? (usesManagedStorage
          ? (labels?.(m).removingKeepHint ?? '')
          : m.bots_container_removal_removingKeepHint())
      : m.bots_container_removal_removingHint()

  async function refreshAllContainerData() {
    await Promise.allSettled([
      queryClient.invalidateQueries({ queryKey: containerKeys.detail(resolvedTeamId, botId) }),
      queryClient.invalidateQueries({ queryKey: containerKeys.metrics(resolvedTeamId, botId) }),
      queryClient.invalidateQueries({ queryKey: containerKeys.snapshots(resolvedTeamId, botId) }),
    ])
  }

  async function runCreateSSE(
    body: {
      image?: string
      restore_data?: boolean
      gpu?: { devices: string[] }
    },
    signal: AbortSignal,
  ): Promise<{ dataRestored: boolean; aborted: boolean }> {
    const { stream } = await openContainerCreateStream(botId, body, { teamId, signal })
    let dataRestored = false
    let currentImage = body.image

    for await (const rawEvent of stream) {
      if (signal.aborted || !mountedRef.current) {
        return { dataRestored: false, aborted: true }
      }
      const event: unknown = rawEvent
      if (!isContainerCreateStreamEvent(event)) continue
      switch (event.type) {
        case 'pulling':
          currentImage = event.image
          setCreateProgress({ phase: 'pulling', percent: 0, image: event.image })
          break
        case 'pull_progress': {
          const layers = event.layers as ContainerCreateLayerStatus[]
          setCreateProgress({
            phase: 'pulling',
            percent: containerLayerProgressPercent(layers),
            image: currentImage,
          })
          break
        }
        case 'pull_skipped':
        case 'pull_delegated':
          currentImage = event.image
          setCreateProgress({ phase: 'pulling', percent: 0, image: event.image })
          break
        case 'creating':
          setCreateProgress({ phase: 'creating', percent: 0 })
          break
        case 'restoring':
          setCreateProgress({ phase: 'restoring', percent: 0 })
          break
        case 'complete':
          dataRestored = Boolean(event.container?.data_restored) || dataRestored
          setCreateProgress({ phase: 'complete', percent: 100 })
          break
        case 'error':
          setCreateProgress({
            phase: 'error',
            percent: 0,
            error: event.message,
            errorDetails: apiErrorCorrelation(event),
          })
          throw new Error(event.message || m.bots_container_createFailed(), {
            cause: event,
          })
      }
    }

    if (signal.aborted || !mountedRef.current) {
      return { dataRestored: false, aborted: true }
    }
    return { dataRestored, aborted: false }
  }

  function openCreateDialog() {
    if (botLifecyclePending) return
    setCreateMoreOptions(false)
    setCreateProgress(null)
    if (!createImage && rememberedImage) {
      setCreateImage(rememberedImage)
    }
    if (rememberedGPU.exists && !createGPUEnabled && !createGPUDevices) {
      setCreateGPUEnabled(rememberedGPU.devices.length > 0)
      setCreateGPUDevices(rememberedGPU.devices.join('\n'))
    }
    setCreateDialogOpen(true)
  }

  async function handleCreateSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (botLifecyclePending || containerAction === 'create') return

    abortControllerRef.current?.abort()
    const controller = new AbortController()
    abortControllerRef.current = controller

    setContainerAction('create')
    setCreateProgress({ phase: 'pulling', percent: 0 })
    try {
      const gpuDevices = parseCDIDevices(createGPUDevices)
      if (!usesManagedStorage && createGPUEnabled && gpuDevices.length === 0) {
        throw new UserFacingError(m.bots_container_gpuDevicesRequired())
      }

      const body: {
        restore_data?: boolean
        image?: string
        gpu?: { devices: string[] }
      } = {
        restore_data: !usesManagedStorage && createRestoreData,
      }
      const trimmedImage = createImage.trim()
      if (trimmedImage && !usesManagedStorage) {
        body.image = trimmedImage
      }
      if (!usesManagedStorage && (createGPUEnabled || rememberedGPU.exists)) {
        body.gpu = {
          devices: createGPUEnabled ? gpuDevices : [],
        }
      }

      const { dataRestored, aborted } = await runCreateSSE(body, controller.signal)
      if (aborted || controller.signal.aborted || !mountedRef.current) return
      setCreateRestoreData(false)
      setCreateImage('')
      setCreateGPUEnabled(false)
      setCreateGPUDevices('')
      setCreateDialogOpen(false)
      await refreshAllContainerData()
      if (controller.signal.aborted || !mountedRef.current) return
      void botQuery.refetch()
      toast.success(
        dataRestored
          ? m.bots_container_createRestoreSuccess()
          : m.bots_container_createSuccess(),
      )
    } catch (error) {
      if (!controller.signal.aborted && mountedRef.current) {
        toastApiError(error, m.bots_container_actionFailed())
      }
    } finally {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null
      }
      if (mountedRef.current) {
        setContainerAction('')
        setCreateProgress(null)
      }
    }
  }

  async function waitUntilContainerRemoved(
    signal: AbortSignal,
  ): Promise<'gone' | 'failed' | 'aborted'> {
    for (let attempt = 0; attempt < 120; attempt += 1) {
      await abortableDelay(REMOVAL_POLL_INTERVAL_MS, signal)
      if (signal.aborted || !mountedRef.current) return 'aborted'
      const result = await containerQuery.refetch()
      if (signal.aborted || !mountedRef.current) return 'aborted'
      if (result.isError && apiErrorStatus(result.error) === 404) {
        return 'gone'
      }
      if (result.data?.removal?.state === 'failed') {
        return 'failed'
      }
    }
    return 'failed'
  }

  async function handleRecreateContainer(): Promise<boolean> {
    if (botLifecyclePending || !containerInfo) return false

    abortControllerRef.current?.abort()
    const controller = new AbortController()
    abortControllerRef.current = controller

    setContainerAction('recreate')
    try {
      setCreateProgress({ phase: 'preserving', percent: 0 })
      await deleteContainer.mutateAsync({
        botId,
        teamId,
        query: { preserve_data: true },
      })
      if (controller.signal.aborted || !mountedRef.current) return false
      const outcome = await waitUntilContainerRemoved(controller.signal)
      if (outcome === 'aborted' || controller.signal.aborted || !mountedRef.current) return false
      if (outcome === 'failed') {
        throw new UserFacingError(m.bots_container_removal_recreateStopped())
      }

      setCreateProgress({ phase: 'pulling', percent: 0 })
      const { aborted } = await runCreateSSE({ restore_data: !usesManagedStorage }, controller.signal)
      if (aborted || controller.signal.aborted || !mountedRef.current) return false
      setRecreatePromptDismissed(false)
      await refreshAllContainerData()
      if (controller.signal.aborted || !mountedRef.current) return false
      toast.success(m.bots_container_legacyRecreateSuccess())
      return true
    } catch (error) {
      if (!controller.signal.aborted && mountedRef.current) {
        toastApiError(error, m.bots_container_actionFailed())
      }
      return false
    } finally {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null
      }
      if (mountedRef.current) {
        setContainerAction('')
        setCreateProgress(null)
      }
    }
  }

  async function handleStartContainer() {
    if (botLifecyclePending || !containerInfo) return
    setContainerAction('start')
    try {
      await startContainer.mutateAsync({ botId, teamId })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_startSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_startFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleStopContainer() {
    if (botLifecyclePending || !containerInfo) return
    setContainerAction('stop')
    try {
      await stopContainer.mutateAsync({ botId, teamId })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_stopSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_stopFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleRestartContainer() {
    if (botLifecyclePending || !containerInfo) return
    setContainerAction('restart')
    try {
      await stopContainer.mutateAsync({ botId, teamId })
      if (!mountedRef.current) return
      await startContainer.mutateAsync({ botId, teamId })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_startSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_actionFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleDeleteContainer(preserveData: boolean) {
    if (botLifecyclePending || !containerInfo) return
    setContainerAction(preserveData ? 'delete-preserve' : 'delete')
    try {
      await deleteContainer.mutateAsync({
        botId,
        teamId,
        query: { preserve_data: preserveData },
      })
      if (!mountedRef.current) return
      setDeleteDialogOpen(false)
      await containerQuery.refetch()
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_deleteFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleCancelRemoval() {
    setContainerAction('cancel-removal')
    try {
      await cancelRemoval.mutateAsync({ botId, teamId })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_removal_cancelSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_actionFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleRestorePreservedData() {
    if (botLifecyclePending || !containerInfo || !hasPreservedData) return
    setContainerAction('restore')
    try {
      await restoreData.mutateAsync({ botId, teamId, body: undefined })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_restoreSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_restoreFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleCreateSnapshot() {
    if (botLifecyclePending || !containerInfo || !snapshotSupported) return
    setContainerAction('snapshot')
    try {
      await createSnapshot.mutateAsync({
        botId,
        teamId,
        body: { snapshot_name: newSnapshotName.trim() },
      })
      if (!mountedRef.current) return
      setNewSnapshotName('')
      await snapshotsQuery.refetch()
      if (!mountedRef.current) return
      toast.success(m.bots_container_snapshotSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_snapshotActionFailed())
      }
    } finally {
      if (mountedRef.current) setContainerAction('')
    }
  }

  async function handleRollbackSnapshot(snapshot: ContainerSnapshotLike) {
    if (
      botLifecyclePending
      || !containerInfo
      || !canRollbackSnapshot(snapshot)
      || typeof snapshot.version !== 'number'
    ) {
      return
    }
    setRollbackVersion(snapshot.version)
    setContainerAction('rollback')
    try {
      await rollbackSnapshot.mutateAsync({
        botId,
        teamId,
        body: { version: snapshot.version },
      })
      if (!mountedRef.current) return
      await refreshAllContainerData()
      if (!mountedRef.current) return
      toast.success(m.bots_container_rollbackSuccess())
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.bots_container_rollbackFailed())
      }
    } finally {
      if (mountedRef.current) {
        setContainerAction('')
        setRollbackVersion(null)
      }
    }
  }

  const isRuntimePending = !isRemoteWorkspace && containerQuery.isPending && !containerInfo && !containerMissing
  useTargetPendingBarrier(isRuntimePending, 'bot.container')
  const { ref: runtimeRef, targetProps: runtimeProps, fullKey: runtimeKey } = useUiTarget(
    'bot.container.runtime',
    { absolute: true },
  )

  return (
    <div className="space-y-5 md:space-y-7">
      {!isRemoteWorkspace && (
        <TargetScope prefix="bot.container">
          {isRuntimePending ? (
            <SettingsSection title={m.bots_container_title()}>
              <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
            </SettingsSection>
          ) : containerLoadFailed ? (
              <CalloutBanner
                tone="danger"
                title={m.bots_container_loadFailed()}
                description={resolveApiErrorMessage(containerQuery.error, m.common_loadFailed())}
                details={<ErrorCorrelation error={containerQuery.error} compact />}
                action={
                  <Button
                    type="button"
                    variant="secondary"
                    size="xs"
                    onClick={() => {
                      void containerQuery.refetch()
                    }}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            ) : containerMissing ? (
              <div ref={runtimeRef} {...runtimeProps} className="space-y-4">
                {botLifecyclePending && (
                  <CalloutBanner
                    tone="neutral"
                    description={m.bots_container_botNotReady()}
                  />
                )}

                <SettingsSection
                  title={m.bots_container_title()}
                  copyLinkTarget={runtimeKey}
                  copyLinkLabel={m.v15_workspace_copyLink()}
                  copiedLabel={m.v15_workspace_copied()}
                >
                  <SettingsRow
                    stack="sm"
                    label={m.bots_container_refactored_emptyTitle()}
                    description={
                      usesManagedStorage
                        ? (labels?.(m).emptyDescription ?? '')
                        : m.bots_container_refactored_emptyDescription()
                    }
                  >
                    <Button
                      type="button"
                      variant="primary"
                      size="sm"
                      disabled={containerBusy || botLifecyclePending}
                      leadingIcon={<Play size={13} strokeWidth={1.75} aria-hidden="true" />}
                      onClick={openCreateDialog}
                    >
                      {m.bots_container_refactored_createSubmit()}
                    </Button>
                  </SettingsRow>
                </SettingsSection>
              </div>
            ) : containerInfo ? (
              <div className="space-y-5 md:space-y-7">
                {/* Issue & Zombie Recovery Banners */}
                {(removal
                  || isLegacy
                  || taskStoppedZombie
                  || (createProgress && containerAction === 'recreate')
                  || showRecreateBanner
                  || storageSoftLimitExceeded) && (
                  <div className="space-y-3">
                    {removal && !(removalPending && containerAction === 'recreate') && (
                      <CalloutBanner
                        tone={removal.state === 'failed' ? 'danger' : 'neutral'}
                        title={
                          removal.state === 'failed'
                            ? m.bots_container_removal_failedTitle()
                            : m.bots_container_removal_removingTitle()
                        }
                        description={removalDescription}
                        action={
                          removal.state === 'failed' ? (
                            <div className="flex items-center gap-2">
                              <Button
                                type="button"
                                variant="ghost"
                                size="xs"
                                disabled={containerBusy || botLifecyclePending}
                                loading={containerAction === 'cancel-removal'}
                                onClick={() => {
                                  void handleCancelRemoval()
                                }}
                              >
                                {m.bots_container_removal_cancel()}
                              </Button>
                              <Button
                                type="button"
                                variant="secondary"
                                size="xs"
                                disabled={containerBusy || botLifecyclePending}
                                loading={
                                  containerAction === (removal.preserve_data ? 'delete-preserve' : 'delete')
                                }
                                onClick={() => {
                                  void handleDeleteContainer(Boolean(removal.preserve_data))
                                }}
                              >
                                {m.bots_container_removal_retry()}
                              </Button>
                            </div>
                          ) : undefined
                        }
                      />
                    )}

                    {/* Zombie container recovery banner (status === 'running' && task_running === false) */}
                    {taskStoppedZombie && (
                      <CalloutBanner
                        tone="warning"
                        title={m.bots_container_taskStopped()}
                        description={m.bots_container_taskStoppedDesc()}
                        action={
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Button
                              type="button"
                              variant="primary"
                              size="xs"
                              disabled={containerBusy || botLifecyclePending}
                              loading={containerAction === 'start'}
                              leadingIcon={<Play size={11} strokeWidth={1.75} aria-hidden="true" />}
                              onClick={() => {
                                void handleStartContainer()
                              }}
                            >
                              {m.bots_container_actions_start()}
                            </Button>
                            <Button
                              type="button"
                              variant="secondary"
                              size="xs"
                              disabled={containerBusy || botLifecyclePending}
                              loading={containerAction === 'restart'}
                              leadingIcon={<RotateCw size={11} strokeWidth={1.75} aria-hidden="true" />}
                              onClick={() => {
                                void handleRestartContainer()
                              }}
                            >
                              {m.sidebar_updateChip_restart()}
                            </Button>
                            <ConfirmPopover
                              title={m.bots_container_refactored_stopDialogTitle()}
                              description={m.bots_container_refactored_stopDialogBody()}
                              confirmLabel={m.bots_container_actions_stop()}
                              cancelLabel={m.common_cancel()}
                              loading={containerAction === 'stop'}
                              onConfirm={handleStopContainer}
                              trigger={
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="xs"
                                  disabled={containerBusy || botLifecyclePending}
                                  loading={containerAction === 'stop'}
                                >
                                  {m.bots_container_actions_stop()}
                                </Button>
                              }
                            />
                          </div>
                        }
                      />
                    )}

                    {isLegacy && (
                      <CalloutBanner
                        tone="warning"
                        title={m.bots_container_refactored_issueLegacyTitle()}
                        description={m.bots_container_refactored_issueLegacyHint()}
                        action={
                          <Button
                            type="button"
                            variant="secondary"
                            size="xs"
                            disabled={containerBusy || botLifecyclePending}
                            loading={containerAction === 'recreate'}
                            onClick={() => {
                              void handleRecreateContainer()
                            }}
                          >
                            {m.bots_container_legacyRecreate()}
                          </Button>
                        }
                      />
                    )}

                    {createProgress && containerAction === 'recreate' && (
                      <ContainerCreateProgress progress={createProgress} />
                    )}

                    {showRecreateBanner && (
                      <CalloutBanner
                        tone="warning"
                        title={m.bots_container_refactored_issueRecreateTitle()}
                        description={m.bots_container_refactored_issueRecreateHint()}
                        action={
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              disabled={containerBusy || botLifecyclePending}
                              onClick={() => setRecreatePromptDismissed(true)}
                            >
                              {m.bots_container_resourceLimits_saveForLater()}
                            </Button>
                            <ConfirmPopover
                              title={m.bots_container_resourceLimits_recreateConfirmTitle()}
                              description={m.bots_container_resourceLimits_recreateConfirm()}
                              confirmLabel={m.bots_container_resourceLimits_recreateNow()}
                              cancelLabel={m.common_cancel()}
                              loading={containerAction === 'recreate'}
                              onConfirm={async () => {
                                await handleRecreateContainer()
                              }}
                              trigger={
                                <Button
                                  type="button"
                                  variant="secondary"
                                  size="xs"
                                  disabled={containerBusy || botLifecyclePending}
                                  loading={containerAction === 'recreate'}
                                >
                                  {m.bots_container_resourceLimits_recreateNow()}
                                </Button>
                              }
                            />
                          </div>
                        }
                      />
                    )}

                    {storageSoftLimitExceeded && (
                      <CalloutBanner
                        tone="warning"
                        title={m.bots_container_resourceLimits_storageSoftExceeded()}
                      />
                    )}
                  </div>
                )}

                {lastError && (
                  <CalloutBanner
                    tone="danger"
                    title={m.bots_container_actionFailed()}
                    description={lastError}
                    details={<ErrorCorrelation error={containerInfo} compact />}
                  />
                )}

                <div ref={runtimeRef} {...runtimeProps}>
                  <SettingsSection
                    title={m.bots_container_refactored_containerTitle()}
                    copyLinkTarget={runtimeKey}
                    copyLinkLabel={m.v15_workspace_copyLink()}
                    copiedLabel={m.v15_workspace_copied()}
                    action={sampledAtText && (
                      <span title={fullSampledAt || undefined} className="text-[12px] text-ink-3 tabular-nums">
                        {m.bots_container_refactored_runtimeUpdated({ time: sampledAtText })}
                      </span>
                    )}
                  >
                    <SettingsRow
                      stack={taskStoppedZombie ? 'sm' : 'never'}
                      label={runtimeStatusLabel}
                    >
                      <div className="flex flex-wrap items-center gap-2">
                        {trulyRunning ? (
                          <ConfirmPopover
                            title={m.bots_container_refactored_stopDialogTitle()}
                            description={m.bots_container_refactored_stopDialogBody()}
                            confirmLabel={m.bots_container_actions_stop()}
                            cancelLabel={m.common_cancel()}
                            loading={containerAction === 'stop'}
                            onConfirm={handleStopContainer}
                            trigger={
                              <Button
                                type="button"
                                variant="secondary"
                                size="xs"
                                className="max-md:h-9 max-md:px-3"
                                disabled={containerBusy || botLifecyclePending}
                                loading={containerAction === 'stop'}
                              >
                                {m.bots_container_actions_stop()}
                              </Button>
                            }
                          />
                        ) : (
                          <>
                            <Button
                              type="button"
                              variant="secondary"
                              size="xs"
                              className="max-md:h-9 max-md:px-3"
                              disabled={containerBusy || botLifecyclePending}
                              loading={containerAction === 'start'}
                              leadingIcon={<Play size={11} strokeWidth={1.75} aria-hidden="true" />}
                              onClick={() => {
                                void handleStartContainer()
                              }}
                            >
                              {m.bots_container_actions_start()}
                            </Button>
                            {taskStoppedZombie && (
                              <Button
                                type="button"
                                variant="ghost"
                                size="xs"
                                className="max-md:h-9 max-md:px-3"
                                disabled={containerBusy || botLifecyclePending}
                                loading={containerAction === 'restart'}
                                leadingIcon={<RotateCw size={11} strokeWidth={1.75} aria-hidden="true" />}
                                onClick={() => {
                                  void handleRestartContainer()
                                }}
                              >
                                {m.sidebar_updateChip_restart()}
                              </Button>
                            )}
                          </>
                        )}
                      </div>
                    </SettingsRow>
                    {runtimeMetrics.length ? (
                      runtimeMetrics.map((metric) => (
                        <SettingsRow key={metric.key} label={metric.label}>
                          <span className="text-[13.5px] text-ink-2 tabular-nums">
                            {metric.value}
                            {metric.sub && (
                              <span className="text-ink-3">
                                {metric.key === 'cpu' ? ` (${metric.sub})` : ` / ${metric.sub}`}
                              </span>
                            )}
                          </span>
                        </SettingsRow>
                      ))
                    ) : (
                      <SettingsRow>
                        <span className="text-[13px] text-ink-2">
                          {metricsQuery.isPending ? m.common_loading() : metricsUnavailableNote}
                        </span>
                      </SettingsRow>
                    )}
                  </SettingsSection>
                </div>

                <SettingsSection
                  title={m.bots_container_refactored_manageTitle()}
                  target="snapshots"
                  copyLinkLabel={m.v15_workspace_copyLink()}
                  copiedLabel={m.v15_workspace_copied()}
                >
                  {ResourceDialog && <SettingsRow
                    label={m.bots_container_resourceLimits_title()}
                    disabled={containerBusy || botLifecyclePending || metricsQuery.isPending}
                    onClick={() => setLimitsDialogOpen(true)}
                  >
                    <ChevronRight size={16} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />
                  </SettingsRow>}

                  {managedContainer && ConnectionSettings && (
                    <ConnectionSettings
                      target="proxy"
                      key={containerInfo.status}
                      botId={botId}
                      teamId={resolvedTeamId}
                      containerId={containerInfo.container_id ?? ''}
                      disabled={containerBusy || botLifecyclePending}
                    />
                  )}

                  {showDataRow && (
                    <SettingsRow
                      label={m.bots_container_refactored_dataTitle()}
                      disabled={containerBusy || botLifecyclePending}
                      onClick={() => setSnapshotsDialogOpen(true)}
                    >
                      <ChevronRight size={16} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />
                    </SettingsRow>
                  )}

                  <SettingsRow
                    label={m.bots_container_refactored_detailsTitle()}
                    onClick={() => setDetailsDialogOpen(true)}
                  >
                    <ChevronRight size={16} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />
                  </SettingsRow>
                </SettingsSection>
              </div>
            ) : null}
          </TargetScope>
        )}

        {managedContainer && Maintenance && (
          <Maintenance
            botId={botId}
            teamId={teamId}
            onActivated={() => {
              void refreshAllContainerData()
            }}
          />
        )}

        {/* Remote Computers / Workspace Targets */}
        <RemoteTargetsSection botId={botId} botName={botDisplayName} teamId={teamId} />

        {/* Workdirs / Folders */}
        <WorkdirsSection botId={botId} teamId={teamId} />

        {hasContainer && !containerLoadFailed && !containerMissing && (
          <SettingsSection title={m.bots_settings_dangerZone()}>
            <SettingsRow
              leading={<Trash2 size={16} strokeWidth={1.7} aria-hidden />}
              label={m.bots_container_refactored_dangerDeleteTitle()}
              className="text-danger hover:bg-danger/10"
              disabled={containerBusy || botLifecyclePending}
              onClick={() => {
                setDeleteKeepData(true)
                setDeleteDialogOpen(true)
              }}
            />
          </SettingsSection>
        )}

        {/* ════════════ Dialogs ════════════ */}

        {/* Create Workspace Dialog */}
        <Dialog
          open={createDialogOpen}
          onOpenChange={(nextOpen) => {
            if (!nextOpen && containerAction === 'create') return
            setCreateDialogOpen(nextOpen)
          }}
        >
          <DialogContent size="lg" showClose={containerAction !== 'create'}>
            <DialogHeader className="pr-8">
              <DialogTitle>{m.bots_container_refactored_createDialogTitle()}</DialogTitle>
            </DialogHeader>

            <form onSubmit={(event) => { void handleCreateSubmit(event) }}>
              <DialogBody>
                <FormStack>
                  {!usesManagedStorage ? (
                    <>
                      <FieldStack
                        label={
                          <span>
                            {m.bots_container_createImageLabel()}{' '}
                            <span className="font-normal text-ink-3">({m.common_optional()})</span>
                          </span>
                        }
                        htmlFor="ws-create-image"
                        help={m.bots_container_createImageDescription()}
                      >
                        <Input
                          id="ws-create-image"
                          value={createImage}
                          onValueChange={setCreateImage}
                          placeholder="debian:bookworm-slim"
                          disabled={containerAction === 'create'}
                        />
                      </FieldStack>

                      <div>
                        <button
                          type="button"
                          onClick={() => setCreateMoreOptions((prev) => !prev)}
                          className="flex items-center gap-1.5 text-[12.5px] text-ink-3 hover:text-ink"
                        >
                          <ChevronRight
                            size={14}
                            strokeWidth={1.7}
                            className={cn('transition-transform', createMoreOptions && 'rotate-90')}
                            aria-hidden="true"
                          />
                          <span>{m.bots_schedule_moreOptions()}</span>
                        </button>

                        <Collapse open={createMoreOptions}>
                          <div className="mt-3 space-y-4 rounded-xl border border-line bg-surface p-3.5">
                            <div className="flex items-center justify-between gap-4">
                              <div className="min-w-0">
                                <p className="text-[13.5px] font-medium text-ink">
                                  {m.bots_container_refactored_createRestoreToggle()}
                                </p>
                                <p className="mt-0.5 text-[12px] text-ink-3">
                                  {m.bots_container_createRestoreDataDescription()}
                                </p>
                              </div>
                              <Switch
                                checked={createRestoreData}
                                disabled={containerAction === 'create'}
                                onCheckedChange={setCreateRestoreData}
                                aria-label={m.bots_container_refactored_createRestoreToggle()}
                              />
                            </div>

                            <div className="flex items-center justify-between gap-4">
                              <div className="min-w-0">
                                <p className="text-[13.5px] font-medium text-ink">
                                  {m.bots_container_createGpuLabel()}
                                </p>
                                <p className="mt-0.5 text-[12px] text-ink-3">
                                  {m.bots_container_createGpuDescription()}
                                </p>
                              </div>
                              <Switch
                                checked={createGPUEnabled}
                                disabled={containerAction === 'create'}
                                onCheckedChange={setCreateGPUEnabled}
                                aria-label={m.bots_container_createGpuLabel()}
                              />
                            </div>

                            {createGPUEnabled && (
                              <FieldStack
                                label={m.bots_container_createGpuDevicesLabel()}
                                htmlFor="ws-create-gpu-devices"
                                help={m.bots_container_createGpuDevicesDescription()}
                              >
                                <Textarea
                                  id="ws-create-gpu-devices"
                                  value={createGPUDevices}
                                  onChange={(event) => setCreateGPUDevices(event.target.value)}
                                  placeholder={m.bots_container_createGpuDevicesPlaceholder()}
                                  disabled={containerAction === 'create'}
                                  rows={3}
                                  className="font-mono"
                                />
                              </FieldStack>
                            )}
                          </div>
                        </Collapse>
                      </div>
                    </>
                  ) : (
                    <p className="text-[13px] text-ink-2">
                      {labels?.(m).templateHint}
                    </p>
                  )}

                  {createProgress && containerAction === 'create' && (
                    <ContainerCreateProgress progress={createProgress} />
                  )}
                </FormStack>
              </DialogBody>

              <DialogFooter>
                <DialogClose
                  render={
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      disabled={containerAction === 'create'}
                    >
                      {m.common_cancel()}
                    </Button>
                  }
                />
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  disabled={botLifecyclePending}
                  loading={containerAction === 'create'}
                >
                  {m.bots_container_refactored_createSubmit()}
                </Button>
              </DialogFooter>
            </form>
          </DialogContent>
        </Dialog>

        {/* Resource Limits Dialog */}
        {ResourceDialog && <ResourceDialog
          open={limitsDialogOpen}
          onOpenChange={setLimitsDialogOpen}
          botId={botId}
          teamId={teamId}
          limits={resourceLimits}
          disabled={botLifecyclePending}
          onSaved={({ requiresRecreate }) => {
            if (requiresRecreate) {
              setRecreatePromptDismissed(false)
            }
            void metricsQuery.refetch()
          }}
        />}

        {/* Data & Snapshots Dialog */}
        <Dialog open={snapshotsDialogOpen} onOpenChange={setSnapshotsDialogOpen}>
          <DialogContent size="lg" showClose>
            <DialogHeader className="pr-8">
              <DialogTitle>{m.bots_container_refactored_dataTitle()}</DialogTitle>
            </DialogHeader>

            <DialogBody>
              <div className="space-y-4">
                {hasPreservedData && (
                  <div className="flex items-center justify-between gap-4 rounded-xl border border-line bg-surface px-4 py-3">
                    <div className="min-w-0">
                      <p className="text-[13.5px] font-medium text-ink">
                        {m.bots_container_preservedDataAvailable()}
                      </p>
                      <p className="mt-0.5 text-[12px] text-ink-3">
                        {m.bots_container_dataSubtitle()}
                      </p>
                    </div>
                    <ConfirmPopover
                      title={m.bots_container_actions_restoreData()}
                      description={m.bots_container_restoreConfirm()}
                      confirmLabel={m.bots_container_actions_restoreData()}
                      cancelLabel={m.common_cancel()}
                      loading={containerAction === 'restore'}
                      onConfirm={handleRestorePreservedData}
                      trigger={
                        <Button
                          type="button"
                          variant="secondary"
                          size="xs"
                          disabled={containerBusy || botLifecyclePending}
                          loading={containerAction === 'restore'}
                        >
                          {m.bots_container_actions_restoreData()}
                        </Button>
                      }
                    />
                  </div>
                )}

                {snapshotSupported && (
                  <>
                    <FieldStack
                      label={m.bots_container_refactored_snapshotNew()}
                      htmlFor="ws-new-snapshot-name"
                    >
                      <div className="flex items-center gap-2">
                        <Input
                          id="ws-new-snapshot-name"
                          value={newSnapshotName}
                          onValueChange={setNewSnapshotName}
                          placeholder={m.bots_container_snapshotNamePlaceholder()}
                          disabled={containerBusy || snapshotsQuery.isPending || botLifecyclePending}
                          className="min-w-0 flex-1"
                        />
                        <Button
                          type="button"
                          variant="primary"
                          size="sm"
                          disabled={containerBusy || snapshotsQuery.isPending || botLifecyclePending}
                          loading={containerAction === 'snapshot'}
                          onClick={() => {
                            void handleCreateSnapshot()
                          }}
                        >
                          {m.bots_container_actions_snapshot()}
                        </Button>
                      </div>
                    </FieldStack>

                    {snapshotsQuery.isPending ? (
                      <div className="flex min-h-28 items-center justify-center gap-2 rounded-xl border border-line bg-surface text-[13px] text-ink-3">
                        <Spinner size="sm" />
                        <span>{m.common_loading()}</span>
                      </div>
                    ) : managedSnapshots.length === 0 ? (
                      <div className="flex min-h-28 items-center justify-center rounded-xl border border-line bg-surface px-4 text-center text-[13px] text-ink-3">
                        {m.bots_container_snapshotEmpty()}
                      </div>
                    ) : (
                      <GroupedCard bordered className="rounded-xl">
                        {managedSnapshots.map((item, idx) => {
                          const key = `${item.snapshotter ?? ''}:${item.runtime_snapshot_name ?? item.name ?? idx}`
                          const isRollingBack =
                            containerAction === 'rollback' && rollbackVersion === item.version
                          return (
                            <div
                              key={key}
                              className="flex min-h-14 items-center justify-between gap-3 border-b border-line px-3.5 py-2.5 last:border-b-0"
                            >
                              <div className="min-w-0 flex-1">
                                <div className="truncate text-[13.5px] font-medium text-ink">
                                  {snapshotDisplayName(item)}
                                </div>
                                <p className="mt-0.5 text-[12px] text-ink-3 tabular-nums">
                                  {snapshotSourceText(item, m)},{' '}
                                  {formatDateTime(item.created_at, { fallback: '-', locale, m })}
                                </p>
                              </div>

                              {canRollbackSnapshot(item) && (
                                <ConfirmPopover
                                  title={m.bots_container_actions_rollback()}
                                  description={m.bots_container_rollbackConfirm()}
                                  confirmLabel={m.bots_container_actions_rollback()}
                                  cancelLabel={m.common_cancel()}
                                  loading={isRollingBack}
                                  onConfirm={() => handleRollbackSnapshot(item)}
                                  trigger={
                                    <Button
                                      type="button"
                                      variant="ghost"
                                      size="xs"
                                      disabled={containerBusy || botLifecyclePending}
                                      loading={isRollingBack}
                                    >
                                      {m.bots_container_actions_rollback()}
                                    </Button>
                                  }
                                />
                              )}
                            </div>
                          )
                        })}
                      </GroupedCard>
                    )}
                  </>
                )}
              </div>
            </DialogBody>
          </DialogContent>
        </Dialog>

        {/* Details Dialog */}
        <Dialog open={detailsDialogOpen} onOpenChange={setDetailsDialogOpen}>
          <DialogContent size="lg" showClose>
            <DialogHeader className="pr-8">
              <DialogTitle>{m.bots_container_refactored_detailsTitle()}</DialogTitle>
            </DialogHeader>

            <DialogBody>
              {containerInfo && (
                <div className="space-y-3">
                  <GroupedCard bordered className="rounded-xl">
                    {[
                      {
                        label: m.bots_container_fields_image(),
                        value: displayedImage || '-',
                        mono: true,
                      },
                      {
                        label: m.bots_container_fields_status(),
                        value: runtimeStatusLabel,
                        mono: false,
                      },
                      {
                        label: m.bots_container_fields_task(),
                        value: containerTaskText,
                        mono: false,
                      },
                      {
                        label: m.bots_container_fields_id(),
                        value: containerInfo.container_id || '-',
                        mono: true,
                      },
                      {
                        label: m.bots_container_fields_namespace(),
                        value: containerInfo.namespace || '-',
                        mono: true,
                      },
                      {
                        label: m.bots_container_refactored_containerTitle(),
                        value:
                          containerInfo.runtime_backend
                          || containerInfo.workspace_backend
                          || m.bots_remoteRuntime_nativeWorkspace(),
                        mono: true,
                      },
                      {
                        label: m.bots_container_fields_containerPath(),
                        value: containerInfo.container_path || '-',
                        mono: true,
                      },
                    ].map((row) => (
                      <div
                        key={row.label}
                        className="flex items-start justify-between gap-4 border-b border-line px-3.5 py-2.5 text-[13px]"
                      >
                        <span className="shrink-0 text-ink-3">{row.label}</span>
                        <span
                          className={cn(
                            'text-right break-all text-ink',
                            row.mono && 'font-mono text-[12.5px]',
                          )}
                        >
                          {row.value}
                        </span>
                      </div>
                    ))}

                    <div className="flex items-start justify-between gap-4 border-b border-line px-3.5 py-2.5 text-[13px]">
                      <span className="shrink-0 text-ink-3">
                        {m.bots_container_fields_cdiDevices()}
                      </span>
                      <div className="min-w-0 text-right text-ink">
                        {displayedCDIDevices.length === 0 ? (
                          <span>{m.bots_container_cdiDevicesEmpty()}</span>
                        ) : (
                          displayedCDIDevices.map((device) => (
                            <div key={device} className="font-mono text-[12.5px] break-all">
                              {device}
                            </div>
                          ))
                        )}
                      </div>
                    </div>

                    <div className="flex items-start justify-between gap-4 border-b border-line px-3.5 py-2.5 text-[13px]">
                      <span className="shrink-0 text-ink-3">
                        {m.bots_container_fields_createdAt()}
                      </span>
                      <span className="text-right text-ink tabular-nums">
                        {formatDateTime(containerInfo.created_at, { fallback: '-', locale, m })}
                      </span>
                    </div>

                    <div className="flex items-start justify-between gap-4 px-3.5 py-2.5 text-[13px]">
                      <span className="shrink-0 text-ink-3">
                        {m.bots_container_fields_updatedAt()}
                      </span>
                      <span className="text-right text-ink tabular-nums">
                        {formatDateTime(containerInfo.updated_at, { fallback: '-', locale, m })}
                      </span>
                    </div>
                  </GroupedCard>

                  {displayedCDIDevices.length > 0 && (
                    <p className="text-[12px] text-ink-3">{m.bots_container_gpuRecreateHint()}</p>
                  )}
                </div>
              )}
            </DialogBody>
          </DialogContent>
        </Dialog>

        {/* Delete Workspace Dialog */}
        <Dialog open={deleteDialogOpen} onOpenChange={setDeleteDialogOpen}>
          <DialogContent size="md" showClose>
            <DialogHeader className="pr-8">
              <DialogTitle>{m.bots_container_refactored_deleteDialogTitle()}</DialogTitle>
            </DialogHeader>

            <DialogBody>
              <div className="space-y-4">
                <p className="text-[13.5px] leading-relaxed text-ink-2">
                  {deleteKeepData
                    ? (usesManagedStorage
                        ? (labels?.(m).deleteDialogBodyKeep ?? '')
                        : m.bots_container_refactored_deleteDialogBodyKeep())
                    : (usesManagedStorage
                        ? (labels?.(m).deleteDialogBodyWipe ?? '')
                        : m.bots_container_refactored_deleteDialogBodyWipe())}
                </p>

                <div className="flex items-center justify-between gap-4 rounded-xl border border-line bg-surface px-3.5 py-3">
                  <div className="min-w-0">
                    <p className="text-[13.5px] font-medium text-ink">
                      {usesManagedStorage
                        ? (labels?.(m).deleteKeepLabel ?? '')
                        : m.bots_container_refactored_deleteKeepLabel()}
                    </p>
                    <p className="mt-0.5 text-[12px] text-ink-3">
                      {usesManagedStorage
                        ? (labels?.(m).deleteKeepDesc ?? '')
                        : m.bots_container_refactored_deleteKeepDesc()}
                    </p>
                  </div>
                  <Switch
                    checked={deleteKeepData}
                    disabled={containerBusy}
                    onCheckedChange={setDeleteKeepData}
                    aria-label={
                      usesManagedStorage
                        ? (labels?.(m).deleteKeepLabel ?? '')
                        : m.bots_container_refactored_deleteKeepLabel()
                    }
                  />
                </div>
              </div>
            </DialogBody>

            <DialogFooter>
              <DialogClose
                render={
                  <Button type="button" variant="ghost" size="sm" disabled={containerBusy}>
                    {m.common_cancel()}
                  </Button>
                }
              />
              <Button
                type="button"
                variant="danger"
                size="sm"
                disabled={containerBusy || botLifecyclePending}
                loading={containerAction === 'delete' || containerAction === 'delete-preserve'}
                onClick={() => {
                  void handleDeleteContainer(deleteKeepData)
                }}
              >
                {m.bots_container_actions_deleteWorkspace()}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      </div>
  )
}
