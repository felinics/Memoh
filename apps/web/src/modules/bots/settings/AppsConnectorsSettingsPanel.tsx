import { useQueryClient } from '@tanstack/react-query'
import {
  Button,
  CalloutBanner,
  DetailSubView,
  InlineLoadingRow,
  IconButton,
  ActionMenu,
  RowLabel,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Spinner,
  TargetScope,
} from '@memohai/ui'
import { ChevronRight, MoreHorizontal, RefreshCw } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  QUERY_KEY_HEADS,
  agentKeys,
  apiErrorStatus,
  appAuthorizationTarget,
  appDisplayName,
  appInProgress,
  appKey,
  appOperationKey,
  dependencyAllows,
  dependencyDisplayName,
  dependencyInProgress,
  formatDependencyVersion,
  integrationKeys,
  isApiErrorCode,
  isConnectorOAuthCancelled,
  missingPrerequisites,
  prerequisiteRevisions,
  useAppOperationsStore,
  useBotAppDetailQuery,
  useBotAppsQuery,
  useBotConnectorsQuery,
  useBotDependenciesQuery,
  useCheckBotAppUpdatesMutation,
  useConnectorsCatalogQuery,
  useCurrentTeamId,
  useCurrentUserQuery,
  useWorkspaceSessionKey,
  useDeleteConnectorMutation,
  useRollbackDependencyMutation,
  useServerCapabilitiesQuery,
  useStartContainerMutation,
  useUpdateConnectorMutation,
  type AppConnectorItem,
  type AppItem,
  type AppListResponse,
  type AppRemovalChoice,
  type DependencyItem,
  type DependencyOperationAction,
  type DependencyWorkspaceState,
} from '@/data'
import { onPageHide } from '@/infra/browser-host'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import {
  AppProgressDialog,
  notifyAppBackgroundOutcome,
  prepareConnectorOAuthPopup,
  reauthorizeConnector,
  reauthorizeFailureNotice,
  type ConnectorCatalogEntry,
} from '@/shared/app-operations'
import { ErrorCorrelation } from '@/shared/errors'
import { useTargetOrchestrator } from '@/shared/targets'
import {
  buildApiErrorToastOptions,
  formatLocalizedApiError,
  toastApiError,
} from '@/shared/feedback/toast-error'
import { queueComposerPrefill } from '@/modules/chat/composer-ui/ChatComposer'
import type { BotSettingsSectionId } from './types'
import { SectionToolbar } from './BotSectionNav'
import { AppConnectorAuthDialog } from './apps/AppConnectorAuthDialog'
import { AppConnectorRow } from './apps/AppConnectorRow'
import { AppDetailPanel } from './apps/AppDetailPanel'
import { AppRemoveDialog } from './apps/AppRemoveDialog'
import { AppUpdateDialog, type AppUpdateChoice } from './apps/AppUpdateDialog'
import { BotAppCard } from './apps/BotAppCard'
import { DependencyConfirmDialog } from './apps/DependencyConfirmDialog'
import { DependencyProgressDialog } from './apps/DependencyProgressDialog'
import { DependencyRollbackDialog } from './apps/DependencyRollbackDialog'
import { DependencyScriptDialog } from './apps/DependencyScriptDialog'
import {
  connectorNeedsReauth,
  formatConnectorStatusLabel,
  type AppRowAction,
  type DependencyConfirmMode,
  type DependencyMenuAction,
  type DependencyPrimaryAction,
  type DependencyScriptAction,
} from './apps/app-helpers'
import {
  dependencyOperationKey,
  useDependencyOperationsStore,
  type DependencyOperation,
} from './apps/dependency-operations.store'

export interface AppsConnectorsSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
  readonly onBrowse: (app?: { registryId: string; appId: string }) => void
  readonly onCloseSettings?: () => void
  readonly onTryPrompt?: (prompt: string) => void
}

interface AuthTarget {
  readonly target: ReturnType<typeof appAuthorizationTarget>
  readonly installationId: string
  readonly appName: string
  readonly connector: AppConnectorItem
}

interface ConfirmDependencyState {
  readonly open: boolean
  readonly mode: DependencyConfirmMode
  readonly item: DependencyItem | null
  readonly operation: DependencyOperationAction
  readonly definitionRevision: string
}

interface ScriptTarget {
  readonly item: DependencyItem
  readonly action: DependencyScriptAction
}

const POLL_MS = 5_000

function notifyDependencyBackgroundOutcome(
  operation: DependencyOperation,
  locale: string,
  m: Messages,
): void {
  const name = dependencyDisplayName(operation.item, locale)
  if (operation.status === 'unknown') {
    toast.warning(m.bots_dependencies_progress_unknownTitle())
    return
  }
  if (operation.status === 'error') {
    toast.error(m.bots_dependencies_background_failed({ name }))
    return
  }
  if (operation.action === 'update') {
    toast.success(m.bots_dependencies_background_updated({ name }))
    return
  }
  if (operation.action === 'reinstall') {
    toast.success(m.bots_dependencies_background_reinstalled({ name }))
    return
  }
  toast.success(m.bots_dependencies_background_installed({ name }))
}

function AppsConnectorsSettingsPanelInner({
  botId,
  teamId,
  onNavigateSettings,
  onBrowse,
  onCloseSettings,
  onTryPrompt,
}: AppsConnectorsSettingsPanelProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { locale } = useLocale()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId
  const scope = useWorkspaceSessionKey()

  const panelViewerId = useId()
  const appPreViewerId = `${panelViewerId}:app`
  const depPreViewerId = `${panelViewerId}:dep`
  const preViewedAppKeyRef = useRef<string | null>(null)
  const preViewedDepKeyRef = useRef<string | null>(null)
  const reauthControllersRef = useRef<Set<AbortController>>(new Set())

  useEffect(() => {
    const controllers = reauthControllersRef.current
    return () => {
      for (const controller of controllers) {
        controller.abort()
      }
      controllers.clear()
      if (preViewedAppKeyRef.current) {
        useAppOperationsStore.getState().unview(preViewedAppKeyRef.current, appPreViewerId)
        preViewedAppKeyRef.current = null
      }
      if (preViewedDepKeyRef.current) {
        useDependencyOperationsStore.getState().unview(preViewedDepKeyRef.current, depPreViewerId)
        preViewedDepKeyRef.current = null
      }
    }
  }, [appPreViewerId, depPreViewerId])

  // ---- Stream operation stores ---------------------------------------------

  const appOperations = useAppOperationsStore((state) => state.operations)
  const depOperations = useDependencyOperationsStore((state) => state.operations)

  const appRunning = Object.values(appOperations).some(
    (op) => op.botId === botId && op.status === 'running',
  )
  const dependencyRunning = Object.values(depOperations).some(
    (op) => op.botId === botId && op.status === 'running',
  )
  const busy = appRunning || dependencyRunning

  function ownsAppStream(registryId?: string, appId?: string): boolean {
    if (!registryId || !appId) return false
    return appOperations[appOperationKey(botId, registryId, appId)]?.status === 'running'
  }

  function dependencyOwnsStream(depId: string): boolean {
    if (!depId) return false
    return depOperations[dependencyOperationKey(botId, depId)]?.status === 'running'
  }

  // ---- Polling condition from cached Apps query ----------------------------

  const cachedApps = queryClient.getQueryData<AppListResponse>(
    integrationKeys.appsList(resolvedTeamId, botId),
  )
  const cachedItems = cachedApps?.items ?? []
  const hasForeignProgress = cachedItems.some(
    (item) =>
      (appInProgress(item) && !ownsAppStream(item.registry_id, item.app_id)) ||
      (item.dependencies ?? []).some(
        (dep) =>
          Boolean(dep.dependency) &&
          dependencyInProgress(dep.dependency!) &&
          !dependencyOwnsStream(dep.id ?? ''),
      ),
  )
  const catalogRefreshing = cachedApps?.dependency_catalog_refreshing === true
  const shouldPoll = hasForeignProgress || catalogRefreshing

  // ---- Queries & mutations -------------------------------------------------

  const appsQuery = useBotAppsQuery(botId, {
    teamId,
    refetchInterval: shouldPoll ? POLL_MS : false,
    refetchIntervalInBackground: false,
  })
  const connectorsQuery = useBotConnectorsQuery(botId, { teamId })
  const capabilitiesQuery = useServerCapabilitiesQuery({ teamId })
  const connectorsEnabled = capabilitiesQuery.data?.connectors ?? false
  const catalogQuery = useConnectorsCatalogQuery({
    enabled: connectorsEnabled,
    teamId,
  })
  const currentUserQuery = useCurrentUserQuery()

  const checkUpdates = useCheckBotAppUpdatesMutation()
  const startContainer = useStartContainerMutation()
  const updateConnector = useUpdateConnectorMutation()
  const deleteConnector = useDeleteConnectorMutation()
  const rollbackDependency = useRollbackDependencyMutation()

  // ---- Local UI state ------------------------------------------------------

  const top = useRef<HTMLDivElement>(null)
  const targets = useTargetOrchestrator()
  const invocation = targets?.activeInvocation
  // The URL is consumed before the installed Apps may arrive. Keep only the
  // legacy registry/app key and resolve the installation from this Bot's list.
  const requestedApp = invocation?.target === 'bot.apps' && invocation.source === 'url'
    && (!invocation.params?.botId || invocation.params.botId === botId)
    ? invocation.params?.app?.trim() ?? ''
    : invocation?.target === 'bot.apps.connectors' ? '' : null
  const [previousRequest, setPreviousRequest] = useState(requestedApp)
  const [selectedAppKey, setSelectedAppKey] = useState(requestedApp ?? '')
  const [activeAppOpKey, setActiveAppOpKey] = useState<string | null>(null)
  const [appProgressOpen, setAppProgressOpen] = useState(false)

  const [updateTarget, setUpdateTarget] = useState<AppItem | null>(null)
  const [removeTarget, setRemoveTarget] = useState<AppItem | null>(null)
  const [authTarget, setAuthTarget] = useState<AuthTarget | null>(null)
  const retainedAuthTarget = useRetainedValue(authTarget)
  const connectorActions = useRef(new Set<string>())
  const [connectorPending, setConnectorPending] = useState<ReadonlySet<string>>(() => new Set())

  const [activeDepOpKey, setActiveDepOpKey] = useState<string | null>(null)
  const [depProgressOpen, setDepProgressOpen] = useState(false)
  const [confirmState, setConfirmState] = useState<ConfirmDependencyState>({
    open: false,
    mode: 'update',
    item: null,
    operation: 'update',
    definitionRevision: '',
  })
  const [rollbackTarget, setRollbackTarget] = useState<DependencyItem | null>(null)
  const [scriptTarget, setScriptTarget] = useState<ScriptTarget | null>(null)

  const botDependenciesQuery = useBotDependenciesQuery(botId, undefined, {
    enabled: confirmState.open,
    teamId,
  })

  // ---- Derived collections -------------------------------------------------

  const items = appsQuery.data?.items ?? []
  const botConnectors = connectorsQuery.data?.items ?? []

  const workspaceState: DependencyWorkspaceState | undefined = (() => {
    if (appsQuery.data?.workspace_state) return appsQuery.data.workspace_state
    if (isApiErrorCode(appsQuery.error, 'workspace_dependency.workspace_not_running')) {
      return 'not_running'
    }
    if (isApiErrorCode(appsQuery.error, 'workspace_dependency.workspace_missing')) {
      return 'missing'
    }
    return undefined
  })()

  const loadFailed = Boolean(appsQuery.error) && !appsQuery.data && !workspaceState

  const connectorCatalog = new Map<string, ConnectorCatalogEntry>()
  for (const entry of (catalogQuery.data ?? []) as readonly ConnectorCatalogEntry[]) {
    if (entry.type) {
      connectorCatalog.set(entry.type, entry)
    }
  }

  const selectedListApp = selectedAppKey
    ? (items.find((item) => appKey(item) === selectedAppKey) ?? null)
    : null
  if (requestedApp !== previousRequest) {
    setPreviousRequest(requestedApp)
    if (requestedApp !== null) setSelectedAppKey(requestedApp)
  } else if (selectedAppKey && !selectedListApp && appsQuery.isSuccess && !appsQuery.isFetching) {
    setSelectedAppKey('')
  }
  const selectedInstallationId = selectedListApp?.installation_id ?? ''

  const appDetailQuery = useBotAppDetailQuery(botId, selectedInstallationId, {
    enabled: Boolean(selectedListApp && selectedInstallationId),
    teamId,
  })

  const selectedApp = selectedListApp ? (appDetailQuery.data ?? selectedListApp) : null

  const confirmPrerequisites =
    confirmState.item && botDependenciesQuery.data?.items
      ? missingPrerequisites(confirmState.item, botDependenciesQuery.data.items).map((entry) =>
          dependencyDisplayName(entry, locale),
        )
      : []

  // Collect unauthorized connectors from installed Apps so they can be authorized from the summary section too.
  const pendingAppConnectors: Array<AuthTarget & { readonly key: string; readonly app: AppItem }> = []
  const appByConnection = new Map<string, AppItem>()
  const seenPendingKeys = new Set<string>()
  for (const app of items) {
    if (!app.installation_id) continue
    const appName = appDisplayName(app, locale)
    for (const conn of app.connectors ?? []) {
      if (conn.connection_id && conn.connector) {
        if (conn.connector.connection_id === conn.connection_id && conn.connector.connector_type === conn.type) {
          appByConnection.set(conn.connection_id, app)
        }
        continue
      }
      if (!conn.type) continue
      const dedupeKey = `${app.installation_id}:${conn.type}`
      if (seenPendingKeys.has(dedupeKey)) continue
      seenPendingKeys.add(dedupeKey)
      pendingAppConnectors.push({
        key: dedupeKey,
        app,
        target: appAuthorizationTarget(app, scope),
        installationId: app.installation_id,
        appName,
        connector: conn,
      })
    }
  }

  // ---- Cache invalidation helpers -----------------------------------------

  async function invalidateAppsAndConnectors(installationId?: string) {
    const tasks: Promise<unknown>[] = [
      queryClient.invalidateQueries({ queryKey: integrationKeys.appsList(resolvedTeamId, botId) }),
      queryClient.invalidateQueries({
        queryKey: [QUERY_KEY_HEADS.apps, 'detail', resolvedTeamId, botId],
      }),
      queryClient.invalidateQueries({
        queryKey: integrationKeys.botDependencies(resolvedTeamId, botId),
      }),
      queryClient.invalidateQueries({ queryKey: integrationKeys.connectors(resolvedTeamId, botId) }),
    ]
    if (installationId) {
      tasks.push(
        queryClient.invalidateQueries({
          queryKey: integrationKeys.appDetail(resolvedTeamId, botId, installationId),
        }),
      )
    }
    await Promise.all(tasks)
  }

  async function invalidateAfterDependencyOperation(operation: DependencyOperation) {
    const tasks: Promise<unknown>[] = [invalidateAppsAndConnectors(selectedInstallationId || undefined)]
    if (operation.item.category === 'agent') {
      tasks.push(queryClient.invalidateQueries({ queryKey: agentKeys.list(resolvedTeamId, botId) }))
    }
    await Promise.all(tasks)
  }

  function beginConnectorAction(connectionId: string, reauth = false) {
    const pending = connectorActions.current
    if (!connectionId || pending.has(connectionId)) return false
    pending.add(connectionId)
    if (reauth) pending.add(`${connectionId}:reauth`)
    setConnectorPending(new Set(pending))
    return true
  }

  function finishConnectorAction(connectionId: string) {
    const pending = connectorActions.current
    pending.delete(connectionId)
    pending.delete(`${connectionId}:reauth`)
    setConnectorPending(new Set(pending))
  }

  function connectorChange(connectionId: string) {
    const target = selectedApp
      ? selectedApp.connectors?.find((ref) => ref.connection_id === connectionId)?.connector
      : botConnectors.find((connector) => connector.connection_id === connectionId)
    return { connectionId, target, botId, teamId: resolvedTeamId, scope }
  }

  // ---- App operations ------------------------------------------------------

  function releaseAppPreViewer() {
    if (preViewedAppKeyRef.current) {
      useAppOperationsStore.getState().unview(preViewedAppKeyRef.current, appPreViewerId)
      preViewedAppKeyRef.current = null
    }
  }

  function releaseDepPreViewer() {
    if (preViewedDepKeyRef.current) {
      useDependencyOperationsStore.getState().unview(preViewedDepKeyRef.current, depPreViewerId)
      preViewedDepKeyRef.current = null
    }
  }

  function startAppOperation(
    input: Parameters<ReturnType<typeof useAppOperationsStore.getState>['start']>[0],
  ) {
    releaseAppPreViewer()
    const store = useAppOperationsStore.getState()
    const key = appOperationKey(botId, input.registryId, input.appId)
    // Register viewer BEFORE start() so an instant failure does not settle as unviewed and get forgotten.
    store.view(key, appPreViewerId)
    preViewedAppKeyRef.current = key

    const result = store.start({
      ...input,
      botId,
      teamId: resolvedTeamId,
      onSettle: (op) => {
        if (op.action === 'remove' && op.status === 'done') {
          const removedKey = appKey({ registry_id: op.registryId, app_id: op.appId })
          setSelectedAppKey((current) => (current === removedKey ? '' : current))
        }
      },
      onBackgroundDone: (op) => {
        notifyAppBackgroundOutcome(op, m)
      },
    })
    if (result.kind === 'started' || result.kind === 'running') {
      setActiveAppOpKey(result.operation.key)
      setAppProgressOpen(true)
    } else {
      releaseAppPreViewer()
      if (result.kind === 'busy') {
        toast.error(m.apps_busy())
      }
    }
  }

  function handleTryIt(item: AppItem) {
    const prompt = m.apps_tryIt_prompt({ name: appDisplayName(item, locale) })
    if (onTryPrompt) {
      onTryPrompt(prompt)
    } else {
      queueComposerPrefill({ botId, text: prompt })
    }
    onCloseSettings?.()
  }

  function handleAppAction(item: AppItem, action: AppRowAction) {
    switch (action) {
      case 'open':
        top.current?.scrollIntoView({ block: 'start' })
        setSelectedAppKey(appKey(item))
        return
      case 'openSupermarket':
        onBrowse(
          item.registry_id && item.app_id
            ? { registryId: item.registry_id, appId: item.app_id }
            : undefined,
        )
        return
      case 'viewProgress': {
        const op = useAppOperationsStore.getState().get(botId, item.registry_id, item.app_id)
        if (op) {
          setActiveAppOpKey(op.key)
          setAppProgressOpen(true)
        }
        return
      }
      case 'resume':
      case 'retry':
        if (!item.installation_id) return
        startAppOperation({
          botId,
          registryId: item.registry_id ?? '',
          appId: item.app_id ?? '',
          installationId: item.installation_id,
          name: appDisplayName(item, locale),
          action: 'resume',
          connectorPlan: { revision: item.revision, connectors: item.connectors },
        })
        return
      case 'update':
        setUpdateTarget(item)
        return
      case 'remove':
        if (!item.installation_id) return
        setRemoveTarget(item)
        return
      case 'tryIt':
        handleTryIt(item)
        return
    }
  }

  function handleUpdateConfirmed(choice: AppUpdateChoice) {
    const target = updateTarget
    setUpdateTarget(null)
    if (!target) return
    startAppOperation({
      botId,
      registryId: target.registry_id ?? '',
      appId: target.app_id ?? '',
      installationId: target.installation_id ?? undefined,
      name: appDisplayName(target, locale),
      action: 'update',
      update: { ...choice },
      connectorPlan: choice.release
        ? { revision: target.available_revision }
        : { revision: target.revision },
    })
  }

  function handleRemoveConfirmed(removal: AppRemovalChoice) {
    const target = removeTarget
    setRemoveTarget(null)
    if (!target?.installation_id) return
    startAppOperation({
      botId,
      registryId: target.registry_id ?? '',
      appId: target.app_id ?? '',
      installationId: target.installation_id,
      name: appDisplayName(target, locale),
      action: 'remove',
      removal,
    })
  }

  // ---- Workspace & check updates -------------------------------------------

  async function handleCheckUpdates() {
    if (checkUpdates.isPending) return
    try {
      const refreshed = (await checkUpdates.mutateAsync({
        botId,
        teamId,
      })) as AppListResponse | undefined
      if (refreshed) {
        queryClient.setQueryData(integrationKeys.appsList(resolvedTeamId, botId), refreshed)
      }
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: integrationKeys.appsList(resolvedTeamId, botId) }),
        queryClient.invalidateQueries({
          queryKey: integrationKeys.botDependencies(resolvedTeamId, botId),
        }),
      ])
      if (refreshed?.update_checks_incomplete) {
        toast.warning(m.apps_checkUpdatesIncomplete())
      } else {
        toast.success(m.apps_checkUpdatesDone())
      }
    } catch (error) {
      const status = apiErrorStatus(error)
      if (status === 504 || status === 524) {
        toast.error(m.apps_checkUpdatesTimedOut())
      } else {
        toastApiError(error, m.apps_checkUpdatesFailed())
      }
    }
  }

  async function handleStartWorkspace() {
    if (startContainer.isPending) return
    try {
      await startContainer.mutateAsync({ botId, teamId })
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: integrationKeys.appsList(resolvedTeamId, botId) }),
        queryClient.invalidateQueries({
          queryKey: integrationKeys.botDependencies(resolvedTeamId, botId),
        }),
      ])
    } catch (error) {
      toastApiError(error, m.bots_container_startFailed())
    }
  }

  // ---- Connectors (App detail + summary) -----------------------------------

  async function handleReauthorizeConnector(connectionId: string, connectorType?: string) {
    if (!beginConnectorAction(connectionId, true)) return

    const popup = prepareConnectorOAuthPopup(m.common_loading())
    const controller = new AbortController()
    const unsubscribe = onPageHide(() => {
      controller.abort()
      popup?.close()
    })
    reauthControllersRef.current.add(controller)

    try {
      await reauthorizeConnector(botId, connectionId, popup, {
        scope,
        connectorType,
        signal: controller.signal,
        teamId: resolvedTeamId,
      })
      if (controller.signal.aborted) return
      await invalidateAppsAndConnectors(selectedInstallationId || undefined)
      if (!controller.signal.aborted) toast.success(m.connectors_oauthSuccess())
    } catch (error) {
      popup?.close()
      if (isConnectorOAuthCancelled(error) || controller.signal.aborted) return
      const catalogName = connectorType ? connectorCatalog.get(connectorType)?.name : undefined
      const notice = reauthorizeFailureNotice(error, {
        role: currentUserQuery.data?.role,
        connectorType,
        catalogName,
      })
      const view = formatLocalizedApiError(error, notice.message)
      toast.error(
        notice.message,
        buildApiErrorToastOptions(view, {
          toastOptions: { duration: notice.duration },
        }),
      )
    } finally {
      unsubscribe()
      reauthControllersRef.current.delete(controller)
      finishConnectorAction(connectionId)
    }
  }

  async function handleToggleConnector(connectionId: string, enabled: boolean) {
    if (!beginConnectorAction(connectionId)) return
    try {
      await updateConnector.mutateAsync({ ...connectorChange(connectionId), enabled })
    } catch (error) {
      toastApiError(error, m.connectors_updateFailed())
    } finally {
      finishConnectorAction(connectionId)
    }
  }

  async function handleDisconnectConnector(connectionId: string) {
    if (!beginConnectorAction(connectionId)) return
    try {
      await deleteConnector.mutateAsync(connectorChange(connectionId))
      toast.success(m.connectors_disconnected())
    } catch (error) {
      toastApiError(error, m.connectors_disconnectFailed())
    } finally {
      finishConnectorAction(connectionId)
    }
  }

  // ---- Dependency operations -----------------------------------------------

  function openDependencyConfirm(
    item: DependencyItem,
    mode: DependencyConfirmMode,
    operation: DependencyOperationAction,
  ) {
    setConfirmState({
      open: true,
      mode,
      item,
      operation,
      definitionRevision: item.definition_revision ?? '',
    })
  }

  function handleDependencyConfirmed(version: string) {
    if (botDependenciesQuery.isPending) return
    const targetItem = confirmState.item
    const targetOperation = confirmState.operation
    const targetRevision = confirmState.definitionRevision
    setConfirmState((prev) => ({ ...prev, open: false }))
    if (!targetItem) return

    const depId = targetItem.id?.trim() ?? ''
    if (!depId) return

    releaseDepPreViewer()
    const store = useDependencyOperationsStore.getState()
    const key = dependencyOperationKey(botId, depId)
    store.view(key, depPreViewerId)
    preViewedDepKeyRef.current = key

    const prerequisites = prerequisiteRevisions(targetItem, botDependenciesQuery.data?.items ?? [])
    const result = store.start({
      botId,
      teamId: resolvedTeamId,
      item: targetItem,
      action: targetOperation,
      version,
      definitionRevision: targetRevision,
      prerequisiteRevisions: Object.keys(prerequisites).length > 0 ? prerequisites : undefined,
      onSettle: (op) => {
        void invalidateAfterDependencyOperation(op)
      },
      onBackgroundDone: (op) => {
        notifyDependencyBackgroundOutcome(op, locale, m)
      },
    })

    if (result.kind === 'started' || result.kind === 'running') {
      setActiveDepOpKey(result.operation.key)
      setDepProgressOpen(true)
    } else {
      releaseDepPreViewer()
      if (result.kind === 'busy') {
        toast.error(m.bots_dependencies_busy())
      }
    }
  }

  function handleDependencyPrimary(item: DependencyItem, action: DependencyPrimaryAction) {
    switch (action.kind) {
      case 'viewProgress': {
        const op = useDependencyOperationsStore.getState().get(botId, item.id)
        if (op) {
          setActiveDepOpKey(op.key)
          setDepProgressOpen(true)
        }
        return
      }
      case 'update':
        openDependencyConfirm(item, 'update', action.operation ?? 'update')
        return
      case 'retry':
        openDependencyConfirm(item, 'reinstall', action.operation ?? 'reinstall')
        return
      case 'reinstall':
        openDependencyConfirm(item, 'reinstall', action.operation ?? 'install')
        return
      case 'install':
        openDependencyConfirm(item, 'install', 'install')
        return
    }
  }

  function handleDependencyMenu(item: DependencyItem, action: DependencyMenuAction) {
    switch (action.kind) {
      case 'reinstall':
        openDependencyConfirm(item, 'reinstall', action.operation ?? 'reinstall')
        return
      case 'install':
        openDependencyConfirm(item, 'install', 'install')
        return
      case 'rollback':
        setRollbackTarget(item)
        return
      case 'viewScript':
        setScriptTarget({
          item,
          action: dependencyAllows(item, 'update') ? 'update' : 'install',
        })
        return
    }
  }

  async function handleRollbackConfirmed() {
    const target = rollbackTarget
    if (!target?.id || rollbackDependency.isPending) return
    const to = formatDependencyVersion(target.previous_version)
    try {
      await rollbackDependency.mutateAsync({ botId, depId: target.id, teamId })
      setRollbackTarget(null)
      toast.success(m.bots_dependencies_rollback_success({ to }))
      await invalidateAppsAndConnectors(selectedInstallationId || undefined)
      if (target.category === 'agent') {
        await queryClient.invalidateQueries({ queryKey: agentKeys.list(resolvedTeamId, botId) })
      }
    } catch (error) {
      toastApiError(error, m.bots_dependencies_rollback_failed())
    }
  }

  // ---- Workspace banner ----------------------------------------------------

  const workspaceBanner =
    workspaceState === 'not_running' ? (
      <CalloutBanner
        tone="warning"
        title={m.bots_dependencies_workspace_notRunningTitle()}
        description={m.apps_workspaceNotRunningDescription()}
        action={
          <Button
            size="xs"
            variant="primary"
            loading={startContainer.isPending}
            onClick={() => {
              void handleStartWorkspace()
            }}
          >
            {m.bots_dependencies_workspace_start()}
          </Button>
        }
      />
    ) : workspaceState === 'missing' ? (
      <CalloutBanner
        tone="warning"
        title={m.bots_dependencies_workspace_missingTitle()}
        action={
          <Button size="xs" variant="secondary" onClick={() => onNavigateSettings?.('container')}>
            {m.bots_dependencies_workspace_goToContainer()}
          </Button>
        }
      />
    ) : null

  const appsLoadError = loadFailed
    ? formatLocalizedApiError(appsQuery.error, m.common_loadFailed(), { m })
    : null

  const hasSummaryConnectors = pendingAppConnectors.length > 0 || botConnectors.length > 0
  // A direct link from chat still needs a destination when the last connector is gone.
  const connectorsTargeted = targets?.activeTarget === 'bot.apps.connectors'
  const [requestedConnectors, setRequestedConnectors] = useState(connectorsTargeted)
  if (connectorsTargeted && !requestedConnectors) setRequestedConnectors(true)

  return (
    <TargetScope prefix="bot.apps">
      <div ref={top} />
      {selectedApp ? (
        <DetailSubView backLabel={m.common_back()} onBack={() => setSelectedAppKey('')}>
          <div className="space-y-4">
            {workspaceBanner}
            <AppDetailPanel
              item={selectedApp}
              workspaceState={workspaceState}
              busy={busy}
              ownsStream={ownsAppStream(selectedApp.registry_id, selectedApp.app_id)}
              dependencyOwnsStream={dependencyOwnsStream}
              connectorCatalog={connectorCatalog}
              connectorsEnabled={connectorsEnabled}
              connectorPending={connectorPending}
              onAction={(action) => handleAppAction(selectedApp, action)}
              onDependencyPrimary={handleDependencyPrimary}
              onDependencyMenu={handleDependencyMenu}
              onConnectorAuthorize={(connector) => {
                if (!selectedApp.installation_id) return
                setAuthTarget({
                  target: appAuthorizationTarget(selectedApp, scope),
                  installationId: selectedApp.installation_id,
                  appName: appDisplayName(selectedApp, locale),
                  connector,
                })
              }}
              onConnectorReauthorize={(connector) => {
                if (!connector.connection_id) return
                void handleReauthorizeConnector(connector.connection_id, connector.type)
              }}
              onConnectorDisconnect={async (connector) => {
                if (!connector.connection_id) return
                await handleDisconnectConnector(connector.connection_id)
              }}
              onConnectorToggle={(connectionId, enabled) => {
                void handleToggleConnector(connectionId, enabled)
              }}
            />
          </div>
        </DetailSubView>
      ) : (
        <div className="space-y-6 md:space-y-7">
          <SectionToolbar>
            <Button
              type="button"
              size="sm"
              variant="secondary"
              trailingIcon={<ChevronRight size={14} strokeWidth={1.75} aria-hidden />}
              onClick={() => onBrowse()}
            >
              {m.apps_browse()}
            </Button>
          </SectionToolbar>
          {workspaceBanner}

          <SettingsSection
            title={m.supermarket_sidebar_installed()}
            target="installed"
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
            dividerInset={items.length > 0 ? '0.875rem' : undefined}
            action={
              items.length > 0 && (
                <ActionMenu
                  disabled={busy || checkUpdates.isPending}
                  trigger={
                    <IconButton size="xs" quiet label={m.common_actions()}>
                      {checkUpdates.isPending ? <Spinner size="xs" /> : <MoreHorizontal size={14} strokeWidth={1.7} aria-hidden />}
                    </IconButton>
                  }
                  content={{ align: 'end' }}
                  items={[{
                    id: 'updates',
                    label: m.apps_checkUpdates(),
                    icon: <RefreshCw size={14} strokeWidth={1.7} aria-hidden />,
                    onSelect: () => void handleCheckUpdates(),
                  }]}
                />
              )
            }
          >
            {appsQuery.isLoading && !appsQuery.data && !appsQuery.error ? (
              [0, 1, 2].map((index) => (
                <SettingsRow key={index} first={index === 0}>
                  <Skeleton className="size-9 shrink-0 rounded-xl" />
                  <div className="min-w-0 flex-1 space-y-1.5">
                    <Skeleton className="h-3.5 w-32 rounded-md" />
                    <Skeleton className="h-3 w-48 max-w-full rounded-md" />
                  </div>
                  <Skeleton className="h-6 w-14 shrink-0 rounded-full" />
                </SettingsRow>
              ))
            ) : appsLoadError ? (
              <SettingsRow first align="start" stack="sm">
                <div className="min-w-0 flex-1 space-y-1">
                  <RowLabel text={m.apps_loadFailed()} sub={appsLoadError.message} />
                  <ErrorCorrelation error={appsQuery.error} compact />
                </div>
                <Button
                  size="xs"
                  variant="secondary"
                  className="w-full @[420px]/settings-card:w-auto"
                  onClick={() => {
                    void appsQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              </SettingsRow>
            ) : items.length === 0 ? (
              <SettingsRow
                label={m.apps_emptyTitle()}
                description={m.apps_emptyDescription()}
              />
            ) : (
              items.map((item) => (
                <BotAppCard
                  key={appKey(item)}
                  item={item}
                  workspaceState={workspaceState}
                  busy={busy}
                  ownsStream={ownsAppStream(item.registry_id, item.app_id)}
                  onAction={(action) => handleAppAction(item, action)}
                />
              ))
            )}
          </SettingsSection>

          {(hasSummaryConnectors || requestedConnectors || connectorsQuery.isError) && (
            <SettingsSection
              title={m.connectors_title()}
              target="connectors"
              copyLinkLabel={m.v15_workspace_copyLink()}
              copiedLabel={m.v15_workspace_copied()}
            >
              {connectorsQuery.isLoading && !hasSummaryConnectors ? (
                <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
              ) : connectorsQuery.isError && !hasSummaryConnectors ? (
                <CalloutBanner
                  tone="danger"
                  title={m.common_loadFailed()}
                  description={
                    formatLocalizedApiError(connectorsQuery.error, m.common_loadFailed(), { m }).message
                  }
                  action={
                    <Button
                      size="xs"
                      onClick={() => {
                        void connectorsQuery.refetch()
                      }}
                    >
                      {m.common_retry()}
                    </Button>
                  }
                />
              ) : !hasSummaryConnectors ? (
                <SettingsRow label={m.connectors_emptyTitle()} />
              ) : (
                <>
                  {pendingAppConnectors.map((entry) => {
                    const meta = entry.connector.type
                      ? connectorCatalog.get(entry.connector.type)
                      : undefined
                    const displayName = meta?.name || entry.connector.type || m.connectors_unknown()

                    return (
                      <AppConnectorRow
                        key={entry.key}
                        app={entry.app}
                        type={entry.connector.type}
                        name={displayName}
                        status={
                          <>
                            {m.apps_connector_needsAuth()}
                            {entry.appName && entry.appName !== displayName && `, ${entry.appName}`}
                            {entry.connector.required === false && ` (${m.apps_connector_optional()})`}
                          </>
                        }
                        disabled={!connectorsEnabled || busy}
                        onAuthorize={() => setAuthTarget(entry)}
                      />
                    )
                  })}

                  {botConnectors.map((connector, index) => {
                    const connectionId = connector.connection_id ?? ''
                    const meta = connector.connector_type
                      ? connectorCatalog.get(connector.connector_type)
                      : undefined
                    const displayName =
                      connector.alias || meta?.name || connector.connector_type || m.connectors_unknown()
                    const statusLabel = formatConnectorStatusLabel(connector, undefined, m)
                    const needsReauth = connectorNeedsReauth(connector)
                    const isOAuth = Boolean(
                      meta?.auth_methods?.some(
                        (method) => method.key === connector.auth_method && method.type === 'oauth2',
                      ),
                    )

                    return (
                      <AppConnectorRow
                        key={connectionId || index}
                        app={appByConnection.get(connectionId)}
                        type={connector.connector_type}
                        name={displayName}
                        status={statusLabel}
                        error={connector.tool_discovery_error}
                        disabled={!connectorsEnabled}
                        connection={{
                          id: connectionId,
                          enabled: connector.enabled !== false,
                          pending: connectorPending,
                          needsReauth,
                          onReauthorize: needsReauth || isOAuth
                            ? () => void handleReauthorizeConnector(connectionId, connector.connector_type)
                            : undefined,
                          onToggle: (enabled) => void handleToggleConnector(connectionId, enabled),
                          onDisconnect: () => handleDisconnectConnector(connectionId),
                        }}
                      />
                    )
                  })}
                </>
              )}
            </SettingsSection>
          )}
        </div>
      )}

      {/* App-level dialogs */}
      <AppProgressDialog
        open={appProgressOpen}
        onOpenChange={(nextOpen) => {
          setAppProgressOpen(nextOpen)
          if (!nextOpen) {
            releaseAppPreViewer()
          }
        }}
        operationKey={activeAppOpKey}
      />

      <AppUpdateDialog
        open={Boolean(updateTarget)}
        onOpenChange={(open) => {
          if (!open) setUpdateTarget(null)
        }}
        item={updateTarget}
        onConfirm={handleUpdateConfirmed}
      />

      <AppRemoveDialog
        open={Boolean(removeTarget)}
        onOpenChange={(open) => {
          if (!open) setRemoveTarget(null)
        }}
        botId={botId}
        teamId={teamId}
        item={removeTarget}
        onConfirm={handleRemoveConfirmed}
      />

      <AppConnectorAuthDialog
        open={Boolean(authTarget)}
        onOpenChange={(open) => {
          if (!open) setAuthTarget(null)
        }}
        botId={botId}
        teamId={teamId}
        target={retainedAuthTarget?.target}
        installationId={retainedAuthTarget?.installationId ?? ''}
        appName={retainedAuthTarget?.appName ?? ''}
        connector={retainedAuthTarget?.connector ?? null}
        catalog={
          retainedAuthTarget?.connector.type
            ? connectorCatalog.get(retainedAuthTarget.connector.type)
            : undefined
        }
        onRefresh={() =>
          invalidateAppsAndConnectors(
            retainedAuthTarget?.installationId || selectedInstallationId || undefined,
          )
        }
      />

      {/* Dependency-level dialogs */}
      <DependencyConfirmDialog
        open={confirmState.open}
        onOpenChange={(open) => {
          setConfirmState((prev) => ({ ...prev, open }))
        }}
        mode={confirmState.mode}
        item={confirmState.item}
        loading={botDependenciesQuery.isPending}
        prerequisites={confirmPrerequisites}
        onConfirm={handleDependencyConfirmed}
      />

      <DependencyProgressDialog
        open={depProgressOpen}
        onOpenChange={(nextOpen) => {
          setDepProgressOpen(nextOpen)
          if (!nextOpen) {
            releaseDepPreViewer()
          }
        }}
        operationKey={activeDepOpKey}
      />

      <DependencyRollbackDialog
        open={Boolean(rollbackTarget)}
        onOpenChange={(open) => {
          if (!open && !rollbackDependency.isPending) {
            setRollbackTarget(null)
          }
        }}
        item={rollbackTarget}
        loading={rollbackDependency.isPending}
        onConfirm={() => {
          void handleRollbackConfirmed()
        }}
      />

      <DependencyScriptDialog
        open={Boolean(scriptTarget)}
        onOpenChange={(open) => {
          if (!open) setScriptTarget(null)
        }}
        botId={botId}
        teamId={teamId}
        item={scriptTarget?.item ?? null}
        initialAction={scriptTarget?.action}
      />
    </TargetScope>
  )
}

export function AppsConnectorsSettingsPanel(props: AppsConnectorsSettingsPanelProps) {
  return <AppsConnectorsSettingsPanelInner key={props.botId} {...props} />
}
