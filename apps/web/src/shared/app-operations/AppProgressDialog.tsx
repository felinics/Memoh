import { useQueryClient } from '@tanstack/react-query'
import {
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  InlineLoadingRow,
  LogStreamPanel,
  Spinner,
  cn,
  type LogStreamLine,
} from '@memohai/ui'
import { AlertTriangle, Check, CircleDashed, KeyRound, Link2 } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import {
  appAuthorizationTarget,
  appForAuthorization,
  canAuthorizeAppConnector,
  hasApiErrorCorrelation,
  hasAppConnectorSetup,
  integrationKeys,
  resolveApiError,
  useAppOperationsStore,
  useBotAppsQuery,
  useBotQuery,
  useConnectorsCatalogQuery,
  useCurrentTeamId,
  type AppOperation,
  type AppOperationAction,
  type AppOperationStep,
  type StreamLogLine,
  type StreamOperationStatus,
} from '@/data'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { type Messages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '../errors'
import { useRetainedValue } from '../dialog/useRetainedValue'
import { useTargetOrchestrator } from '../targets'
import {
  AppConnectorAuthForm,
  type AppConnectorAuthFormHandle,
  type AppConnectorAuthPhase,
  type ConnectorCatalogEntry,
} from './AppConnectorAuthForm'

export interface AppProgressDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  /**
   * Key in `useAppOperationsStore` (from `appOperationKey(botId, registryId, appId)`).
   * When provided, automatically subscribes to operation progress, manages viewer registration
   * (so closing while running continues in background), and wires Retry & pending OAuth popup.
   */
  readonly operationKey?: string | null
  /** Optional explicit operation object if caller already holds it. */
  readonly operation?: AppOperation | null
  /** Optional override popup window reserved during the Install click gesture. */
  readonly oauthPopup?: Window | null
  readonly hasSkills?: boolean
  readonly name?: string
  readonly action?: AppOperationAction
  readonly steps?: readonly AppOperationStep[]
  readonly lines?: readonly StreamLogLine[]
  readonly status?: StreamOperationStatus
  readonly result?: string
  readonly error?: string
  readonly errorDetails?: unknown
  readonly canRetry?: boolean
  readonly doneLabel?: string
  readonly onRetry?: () => void
  readonly onDone?: () => void
}

const EMPTY_STEPS: readonly AppOperationStep[] = []
const EMPTY_LINES: readonly StreamLogLine[] = []

function stepStatusLabel(status: string, m: Messages): string {
  switch (status) {
    case 'running':
      return m.apps_stepStatus_running()
    case 'installed':
      return m.apps_stepStatus_installed()
    case 'linked':
      return m.apps_stepStatus_linked()
    case 'needs_auth':
      return m.apps_stepStatus_needs_auth()
    case 'failed':
      return m.apps_stepStatus_failed()
    case 'skipped':
      return m.apps_stepStatus_skipped()
    case 'removed':
      return m.apps_stepStatus_removed()
    case 'kept':
      return m.apps_stepStatus_kept()
    case 'unlinked':
      return m.apps_stepStatus_unlinked()
    case 'disconnected':
      return m.apps_stepStatus_disconnected()
    case 'updated':
      return m.apps_stepStatus_updated()
    default:
      return status
  }
}

function StepStatusIcon({
  step,
  activeConnectorType,
  authPhase,
}: {
  readonly step: AppOperationStep
  readonly activeConnectorType: string | undefined
  readonly authPhase: AppConnectorAuthPhase
}) {
  if (step.kind === 'connector' && step.id === activeConnectorType && authPhase !== 'idle') {
    return <Spinner size="sm" className="shrink-0 text-ink-2" />
  }
  switch (step.status) {
    case 'running':
      return <Spinner size="sm" className="shrink-0 text-ink-2" />
    case 'failed':
      return <AlertTriangle size={15} strokeWidth={1.75} className="shrink-0 text-danger" aria-hidden="true" />
    case 'needs_auth':
      return <KeyRound size={15} strokeWidth={1.75} className="shrink-0 text-status-warning" aria-hidden="true" />
    case 'linked':
      return <Link2 size={15} strokeWidth={1.75} className="shrink-0 text-status-ok" aria-hidden="true" />
    case 'kept':
    case 'skipped':
      return <CircleDashed size={15} strokeWidth={1.75} className="shrink-0 text-ink-3" aria-hidden="true" />
    default:
      return <Check size={15} strokeWidth={1.85} className="shrink-0 text-status-ok" aria-hidden="true" />
  }
}

export function AppProgressDialog({
  open,
  onOpenChange,
  operationKey,
  operation: propOperation,
  oauthPopup: propOauthPopup,
  hasSkills = true,
  name: propName,
  action: propAction,
  steps: propSteps,
  lines: propLines,
  status: propStatus,
  result: propResult,
  error: propError,
  errorDetails: propErrorDetails,
  canRetry = true,
  doneLabel,
  onRetry,
  onDone,
}: AppProgressDialogProps) {
  const m = useMessages()
  const viewerId = useId()
  const native = useNativePanel()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const targetOrchestrator = useTargetOrchestrator()
  const authFormRef = useRef<AppConnectorAuthFormHandle>(null)

  const resolvedKey = operationKey ?? propOperation?.key ?? ''
  const displayKey = useRetainedValue(resolvedKey, open) ?? ''
  const storeOperation = useAppOperationsStore((state) =>
    displayKey ? state.operations[displayKey] : undefined,
  )
  const pendingConnectorAuth = useAppOperationsStore((state) =>
    resolvedKey ? state.pendingConnectorAuth[resolvedKey] : undefined,
  )
  const viewOperation = useAppOperationsStore((state) => state.view)
  const unviewOperation = useAppOperationsStore((state) => state.unview)
  const retryOperation = useAppOperationsStore((state) => state.retry)
  const clearPendingConnectorAuth = useAppOperationsStore((state) => state.clearPendingConnectorAuth)

  const liveOperation = storeOperation ?? propOperation ?? null
  const displayOperation = useRetainedValue(liveOperation, open)
  const name = useRetainedValue(propName ?? displayOperation?.name ?? '', open) ?? ''
  const action: AppOperationAction =
    useRetainedValue(propAction ?? displayOperation?.action ?? 'install', open) ?? 'install'
  const rawSteps = useRetainedValue(propSteps ?? displayOperation?.steps, open) ?? EMPTY_STEPS
  const lines = useRetainedValue(propLines ?? displayOperation?.lines, open) ?? EMPTY_LINES
  const status: StreamOperationStatus =
    useRetainedValue(propStatus ?? displayOperation?.status ?? 'running', open) ?? 'running'
  const result = useRetainedValue(propResult ?? displayOperation?.result ?? '', open) ?? ''
  const error = useRetainedValue(propError ?? displayOperation?.error ?? '', open) ?? ''
  const errorDetails =
    useRetainedValue(propErrorDetails ?? displayOperation?.errorDetails ?? null, open) ?? undefined
  const oauthPopup = propOauthPopup ?? pendingConnectorAuth?.preopenedPopup ?? null
  const teamId = displayOperation?.teamId || activeTeamId

  const [authPhase, setAuthPhase] = useState<AppConnectorAuthPhase>('idle')
  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setAuthPhase('idle')
    }
  }

  // Register viewer presence so closing while running keeps SSE running in background.
  useEffect(() => {
    if (!open || !resolvedKey) return
    viewOperation(resolvedKey, viewerId)
    return () => {
      unviewOperation(resolvedKey, viewerId)
    }
  }, [open, resolvedKey, unviewOperation, viewOperation, viewerId])

  const botId = displayOperation?.botId?.trim() ?? ''
  const operationBotQuery = useBotQuery(botId, {
    enabled: open && Boolean(botId),
    teamId,
  })
  const botHandle =
    operationBotQuery.data?.name?.trim() || botId

  const hasConnectorStep = Boolean(displayOperation && hasAppConnectorSetup(displayOperation))
  const shouldInspectConnectors =
    open && Boolean(botId) && hasConnectorStep && status === 'done'

  const botAppsQuery = useBotAppsQuery(botId, {
    enabled: shouldInspectConnectors,
    verifyOnOpen: true,
    teamId,
  })
  const catalogQuery = useConnectorsCatalogQuery({
    enabled: open && hasConnectorStep,
    teamId,
  })

  // An invalidated query can still return the previous installation while
  // fetching. Never mount an auto-starting OAuth form from that snapshot.
  const botAppsBusy = botAppsQuery.isPending || botAppsQuery.isFetching
  const installationLoading = shouldInspectConnectors && botAppsBusy
  const liveInstallation = shouldInspectConnectors && !botAppsBusy && displayOperation
    ? appForAuthorization(displayOperation, botAppsQuery.data?.items)
    : null
  const pendingConnectors = liveInstallation?.connectors?.filter(canAuthorizeAppConnector) ?? []
  const liveCurrentConnector = pendingConnectors[0] ?? null
  const catalogEntries: readonly ConnectorCatalogEntry[] = catalogQuery.isError ? [] : catalogQuery.data ?? []
  const catalogs = catalogEntries.filter(entry => entry.type === liveCurrentConnector?.type)
  const liveCurrentCatalog = catalogs.length === 1 && catalogs[0]?.auth_methods?.some(method => method.key)
    ? catalogs[0]
    : undefined

  const installationError = shouldInspectConnectors && botAppsQuery.error ? botAppsQuery.error : null
  const installationMissing =
    shouldInspectConnectors
    && !botAppsBusy
    && !installationError
    && !liveInstallation?.installation_id

  const liveNeedsSetup =
    shouldInspectConnectors
    && (installationLoading || Boolean(installationError) || installationMissing || pendingConnectors.length > 0)

  const catalogLoading =
    liveNeedsSetup && Boolean(liveCurrentConnector) && (catalogQuery.isPending || catalogQuery.isFetching)
  const liveSetupLoading = installationLoading || catalogLoading

  const liveShowAuthForm =
    open
    && liveNeedsSetup
    && !liveSetupLoading
    && !installationError
    && !installationMissing
    && Boolean(displayOperation?.botId)
    && Boolean(liveInstallation?.installation_id)
    && Boolean(liveCurrentConnector)
    && Boolean(liveCurrentCatalog)

  const installation = useRetainedValue(liveInstallation, open)
  const currentConnector = useRetainedValue(liveCurrentConnector, open)
  const currentCatalog = useRetainedValue(liveCurrentCatalog, open) ?? undefined
  const needsSetup = useRetainedValue(liveNeedsSetup, open) ?? false
  const setupLoading = useRetainedValue(liveSetupLoading, open) ?? false
  const showAuthForm = useRetainedValue(liveShowAuthForm, open) ?? false

  // Close any reserved OAuth popup and clear pending auth on close, error, or setup-free completion.
  useEffect(() => {
    if (
      !open
      || status === 'error'
      || status === 'unknown'
      || (status === 'done' && !liveShowAuthForm && !liveSetupLoading)
    ) {
      oauthPopup?.close()
      if (resolvedKey && pendingConnectorAuth) {
        clearPendingConnectorAuth(resolvedKey)
      }
    }
  }, [
    clearPendingConnectorAuth,
    liveShowAuthForm,
    liveSetupLoading,
    oauthPopup,
    open,
    pendingConnectorAuth,
    resolvedKey,
    status,
  ])

  const effectiveSteps: AppOperationStep[] = rawSteps
    .filter((step) => step.kind !== 'skills' || hasSkills)
    .map((step) => {
      if (step.kind !== 'connector' || !installation?.connectors) return step
      const match = installation.connectors.find((item) => item.type === step.id)
      if (!match) return step
      return {
        ...step,
        status: match.connector?.status === 'active' ? 'linked' : 'needs_auth',
      }
    })

  const liveEffectiveResult =
    shouldInspectConnectors && liveInstallation
      ? (rawSteps.some(step => step.status === 'failed') || pendingConnectors.some(item => item.required)
          ? 'partial'
          : (liveInstallation.status ?? result))
      : result
  const effectiveResult = useRetainedValue(liveEffectiveResult, open) ?? result

  const running = status === 'running'

  function resolveStepLabel(step: AppOperationStep): string {
    switch (step.kind) {
      case 'skills':
        return m.apps_steps_skills()
      case 'connector':
        return catalogEntries.find((entry) => entry.type === step.id)?.name || step.id
      case 'dependency':
        return m.apps_steps_dependency({ name: step.id })
      default:
        return step.id
    }
  }

  function resolveSubtitle(): string {
    if (needsSetup) {
      if (setupLoading) return m.apps_progress_preparingAuthorization()
      if (!showAuthForm) return m.apps_progress_unknownTitle()
      if (authPhase === 'awaiting-oauth') return m.apps_progress_awaitingAuthorization()
      return m.apps_progress_authorize({
        name: currentCatalog?.name || currentConnector?.type || name,
      })
    }
    if (status === 'done') {
      return effectiveResult === 'partial'
        ? m.apps_progress_partialTitle()
        : m.apps_progress_doneTitle()
    }
    if (status === 'error') return m.apps_progress_failedTitle()
    if (status === 'unknown') return m.apps_progress_unknownTitle()

    switch (action) {
      case 'remove':
        return m.apps_progress_removing({ name })
      case 'update':
        return m.apps_progress_updating({ name })
      case 'resume':
        return m.apps_progress_resuming({ name })
      default:
        return m.apps_progress_installing({ name })
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && authPhase === 'submitting') return
    if (!nextOpen) {
      authFormRef.current?.cancel()
      if (authPhase === 'review' || authPhase === 'awaiting-oauth') void handleAuthorized()
      oauthPopup?.close()
      if (resolvedKey && pendingConnectorAuth) {
        clearPendingConnectorAuth(resolvedKey)
      }
    }
    onOpenChange(nextOpen)
  }

  async function handleAuthorized() {
    if (displayOperation?.botId) {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: integrationKeys.appsList(teamId, displayOperation.botId),
        }),
        queryClient.invalidateQueries({
          queryKey: integrationKeys.connectors(teamId, displayOperation.botId),
        }),
      ])
    }
  }

  async function handleRetryAuthorization() {
    await Promise.all([botAppsQuery.refetch(), catalogQuery.refetch()])
  }

  function handleRetryOperation() {
    if (onRetry) {
      onRetry()
    } else if (displayKey) {
      retryOperation(displayKey)
    }
  }

  function handleFinish() {
    onDone?.()
    onOpenChange(false)
  }

  const setupErrorSource = installationError ?? (currentCatalog ? undefined : catalogQuery.error)
  const setupErrorView = setupErrorSource
    ? resolveApiError(setupErrorSource, m.apps_connector_unavailableDescription())
    : {
        message: installationMissing
          ? m.apps_progress_unknownHint()
          : m.apps_connector_unavailableDescription(),
      }

  const logLines: LogStreamLine[] = lines.map((line) => ({
    id: line.id,
    text: line.data,
    stream: line.stream === 'status' ? 'info' : line.stream,
  }))

  function openApps() {
    handleOpenChange(false)
    targetOrchestrator?.invokeTarget({
      target: 'bot.apps.installed',
      params: botHandle ? { handle: botHandle } : undefined,
    })
  }

  const authorization = showAuthForm && displayOperation && installation?.installation_id ? (
    <AppConnectorAuthForm
      key={`${installation.installation_id}/${currentConnector?.type ?? ''}`}
      ref={authFormRef}
      nativePage={native ? { title: resolveSubtitle(), close: () => handleOpenChange(false) } : undefined}
      target={appAuthorizationTarget(installation, displayOperation.actorScope)}
      botId={displayOperation.botId}
      installationId={installation.installation_id}
      connector={currentConnector}
      catalog={currentCatalog}
      teamId={teamId}
      oauthPopup={oauthPopup && !oauthPopup.closed ? oauthPopup : null}
      autoStart={displayOperation.connectorPlan?.connectors?.[0]?.type === currentConnector?.type}
      onPhaseChange={setAuthPhase}
      onAuthorized={handleAuthorized}
    />
  ) : null

  if (native) {
    if (authorization) return authorization
    const close = () => handleOpenChange(false)
    const canViewApps = !running && !needsSetup && botId && targetOrchestrator &&
      (status !== 'done' || effectiveResult === 'partial')
    return (
      <NativePanel
        name="supermarket/progress"
        onBack={close}
        title={name}
        loading={running || setupLoading}
        groups={[
          settings.group(undefined,
            settings.info(resolveSubtitle(), status === 'error' ? error : undefined),
            ...effectiveSteps.map(step => settings.info(resolveStepLabel(step), step.version, { value: stepStatusLabel(step.status, m) }))),
          settings.group(undefined,
            needsSetup && !setupLoading && settings.info(m.apps_progress_authorizationLoadFailed(), setupErrorView.message),
            status === 'unknown' && settings.info(m.apps_progress_unknownHint()),
            status === 'error' && !displayOperation?.requiresReview && settings.info(m.apps_progress_failedHint()),
            status === 'done' && effectiveResult === 'partial' && !needsSetup && settings.info(m.apps_progress_partialHint()),
          ),
          logLines.length > 0 && settings.group(m.apps_progress_log(),
            settings.message(logLines.map(line => line.text).join('\n'))),
        ]}
        footer={[
          needsSetup && !setupLoading && { id: 'retryAuth', label: m.common_retry(), run: handleRetryAuthorization },
          running && { id: 'background', label: m.apps_progress_runInBackground(), run: close },
          Boolean(canViewApps) && { id: 'apps', label: m.targets_actions_openApps(), run: openApps },
          !needsSetup && status === 'done' &&
            { id: 'finish', label: doneLabel || m.bots_dependencies_done(), run: handleFinish, tone: 'primary' },
          canRetry && !displayOperation?.requiresReview && status === 'error' && Boolean(onRetry || displayKey) &&
            { id: 'retry', label: m.common_retry(), run: handleRetryOperation },
        ]}
      />
    )
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent size="lg">
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{name}</DialogTitle>
          <DialogDescription
            role="status"
            aria-live="polite"
            aria-atomic="true"
            className="break-words"
          >
            {resolveSubtitle()}
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0 space-y-4">
          {effectiveSteps.length > 0 && (
            <ul className="space-y-1.5">
              {effectiveSteps.map((step) => {
                const hideStatusText =
                  step.status === 'installed' || step.status === 'linked' || step.status === 'needs_auth'
                return (
                  <li
                    key={`${step.kind}/${step.id}`}
                    className="flex min-w-0 items-center gap-2 text-[13.5px] text-ink"
                  >
                    <StepStatusIcon
                      step={step}
                      activeConnectorType={currentConnector?.type}
                      authPhase={authPhase}
                    />
                    <span className="min-w-0 flex-1 truncate">{resolveStepLabel(step)}</span>
                    {step.version && step.kind !== 'skills' && (
                      <span className="font-mono text-[12px] text-ink-3 tabular-nums">
                        {step.version}
                      </span>
                    )}
                    <span className={cn(hideStatusText ? 'sr-only' : 'text-[12px] text-ink-3')}>
                      {stepStatusLabel(step.status, m)}
                    </span>
                  </li>
                )
              })}
            </ul>
          )}

          {(running || (status === 'done' && (needsSetup || effectiveResult !== 'partial')))
            && hasApiErrorCorrelation(errorDetails) && (
              <ErrorCorrelation error={errorDetails} compact />
            )}

          {logLines.length > 0 && (
            <LogStreamPanel
              lines={logLines}
              title={m.apps_progress_log()}
              copyLabel={m.common_copy()}
              copiedLabel={m.common_copied()}
              maxHeight="max-h-60"
            />
          )}

          {needsSetup && setupLoading && (
            <InlineLoadingRow>{m.apps_progress_preparingAuthorization()}</InlineLoadingRow>
          )}

          {authorization}

          {needsSetup && !setupLoading && !showAuthForm && (
            <CalloutBanner
              tone="danger"
              title={m.apps_progress_authorizationLoadFailed()}
              description={setupErrorView.message}
              details={
                hasApiErrorCorrelation(setupErrorView) ? (
                  <ErrorCorrelation error={setupErrorView} compact />
                ) : undefined
              }
            />
          )}

          {(status === 'unknown' || (status === 'error' && (!displayOperation?.requiresReview || Boolean(error) || hasApiErrorCorrelation(errorDetails)))) && (
            <CalloutBanner
              tone={status === 'error' ? 'danger' : 'neutral'}
              description={
                status === 'unknown'
                  ? m.apps_progress_unknownHint()
                  : displayOperation?.requiresReview ? undefined : m.apps_progress_failedHint()
              }
              details={
                (status === 'error' && error) || hasApiErrorCorrelation(errorDetails) ? (
                  <div className="space-y-1 text-[12.5px] text-ink-2">
                    {status === 'error' && error && <p className="break-words">{error}</p>}
                    <ErrorCorrelation error={errorDetails} compact />
                  </div>
                ) : undefined
              }
            />
          )}

          {status === 'done' && effectiveResult === 'partial' && !needsSetup && (
            <CalloutBanner
              tone="warning"
              description={m.apps_progress_partialHint()}
              details={
                hasApiErrorCorrelation(errorDetails) ? (
                  <ErrorCorrelation error={errorDetails} compact />
                ) : undefined
              }
            />
          )}
        </DialogBody>

        <DialogFooter>
          {needsSetup ? (
            <>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={authPhase === 'submitting'}
                onClick={() => handleOpenChange(false)}
              >
                {m.bots_dependencies_close()}
              </Button>
              {showAuthForm && authPhase === 'awaiting-oauth' ? (
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  onClick={() => authFormRef.current?.cancel()}
                >
                  {m.common_cancel()}
                </Button>
              ) : showAuthForm ? (
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  disabled={authPhase === 'review'}
                  loading={authPhase === 'submitting'}
                  onClick={() => {
                    void authFormRef.current?.connect()
                  }}
                >
                  {m.connectors_connect()}
                </Button>
              ) : !setupLoading ? (
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  onClick={() => {
                    void handleRetryAuthorization()
                  }}
                >
                  {m.common_retry()}
                </Button>
              ) : null}
            </>
          ) : running ? (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => handleOpenChange(false)}
            >
              {m.apps_progress_runInBackground()}
            </Button>
          ) : status === 'done' ? (
            <>
              {effectiveResult === 'partial' && Boolean(botId) && targetOrchestrator && (
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  onClick={openApps}
                >
                  {m.targets_actions_openApps()}
                </Button>
              )}
              <Button
                type="button"
                variant="primary"
                size="sm"
                onClick={handleFinish}
              >
                {doneLabel || m.bots_dependencies_done()}
              </Button>
            </>
          ) : (
            <>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                onClick={() => handleOpenChange(false)}
              >
                {m.bots_dependencies_close()}
              </Button>
              {Boolean(botId) && targetOrchestrator && (
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  onClick={openApps}
                >
                  {m.targets_actions_openApps()}
                </Button>
              )}
              {canRetry && !displayOperation?.requiresReview && status === 'error' && (onRetry || displayKey) && (
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  onClick={handleRetryOperation}
                >
                  {m.common_retry()}
                </Button>
              )}
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
