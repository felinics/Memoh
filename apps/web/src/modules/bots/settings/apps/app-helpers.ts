import { parseSafeHttpUrl } from '@memohai/core/host'
import {
  appHasUpdates,
  appInProgress,
  dependencyAllows,
  dependencyInProgress,
  dependencyPlatformUnsupported,
  dependencyUpdateAvailable,
  dependencyUpdateOperation,
  formatDependencyVersion,
  workspaceDependencyIconUrl,
  type AppConnectorItem,
  type AppItem,
  type DependencyAvailableAction,
  type DependencyItem,
  type DependencyOperationAction,
  type DependencyWorkspaceState,
} from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'

export type AppRowAction =
  | 'open'
  | 'openSupermarket'
  | 'resume'
  | 'retry'
  | 'update'
  | 'viewProgress'
  | 'remove'
  | 'tryIt'

export interface AppPrimaryAction {
  readonly action: AppRowAction
  readonly label: string
  readonly variant: 'primary' | 'secondary'
  readonly disabled: boolean
}

export function appPrimaryAction(
  item: AppItem,
  options: { readonly busy: boolean; readonly ownsStream: boolean; readonly readonly: boolean },
  m: Messages = getMessages(),
): AppPrimaryAction | null {
  if (appInProgress(item)) {
    if (!options.ownsStream) return null
    return {
      action: 'viewProgress',
      label: m.apps_action_viewProgress(),
      variant: 'secondary',
      disabled: false,
    }
  }
  if (item.status === 'failed') {
    return {
      action: 'resume',
      label: m.apps_action_restore(),
      variant: 'primary',
      disabled: options.busy || options.readonly,
    }
  }
  if (item.status === 'partial') {
    return {
      action: 'resume',
      label: m.apps_action_resume(),
      variant: 'primary',
      disabled: options.busy || options.readonly,
    }
  }
  if (appHasUpdates(item)) {
    return {
      action: 'update',
      label: m.apps_action_update(),
      variant: 'primary',
      disabled: options.busy || options.readonly,
    }
  }
  return null
}

export function appCanTry(
  item: Pick<AppItem, 'status'>,
  options: { readonly readonly: boolean },
): boolean {
  return (item.status === 'installed' || item.status === 'discovered') && !options.readonly
}

export { resolveAppLastError, resolveDependencyLastError } from '@/data'

const DEPENDENCY_ICON_PATH_RE = /^\/workspace-dependencies\/icons\/([a-f0-9]{64})$/

export function resolveDependencyIconUrl(item: Pick<DependencyItem, 'icon_url'>): string {
  const path = item.icon_url?.trim() ?? ''
  const match = DEPENDENCY_ICON_PATH_RE.exec(path)
  if (!match?.[1]) return ''
  return workspaceDependencyIconUrl(match[1])
}

export function resolveAppFallbackIconUrl(item: AppItem): string {
  if (item.icon) return ''
  const dependencies = item.dependencies ?? []
  const dependency = dependencies.find((entry) => entry.id === item.app_id) ?? dependencies[0]
  return dependency?.dependency ? resolveDependencyIconUrl(dependency.dependency) : ''
}

export function safeExternalHref(rawUrl: string | undefined | null): string {
  const trimmed = rawUrl?.trim() ?? ''
  if (!trimmed) return ''
  try {
    return parseSafeHttpUrl(trimmed)
  } catch {
    return ''
  }
}

export type DependencyBadgeVariant = 'neutral' | 'surface' | 'accent' | 'ok' | 'warning' | 'danger'

export interface DependencyStatusBadge {
  readonly variant: DependencyBadgeVariant
  readonly label: string
  readonly spinner: boolean
  readonly tooltip?: string
}

export function dependencyStatusBadge(
  item: DependencyItem,
  m: Messages = getMessages(),
): DependencyStatusBadge {
  if (dependencyPlatformUnsupported(item)) {
    return {
      variant: 'surface',
      label: m.bots_dependencies_status_unsupported(),
      spinner: false,
      tooltip: m.bots_dependencies_status_unsupportedTooltip(),
    }
  }
  if (dependencyInProgress(item)) {
    let label = m.bots_dependencies_status_installing()
    if (item.status === 'updating') label = m.bots_dependencies_status_updating()
    else if (item.status === 'removing') label = m.bots_dependencies_status_removing()
    return {
      variant: 'neutral',
      label,
      spinner: true,
    }
  }
  if (item.status === 'failed') {
    return {
      variant: 'danger',
      label: m.bots_dependencies_status_failed(),
      spinner: false,
    }
  }
  if (item.status === 'missing') {
    return {
      variant: 'warning',
      label: m.bots_dependencies_status_missing(),
      spinner: false,
    }
  }
  if (dependencyUpdateAvailable(item)) {
    return {
      variant: 'accent',
      label: m.bots_dependencies_status_updateAvailable({
        version: formatDependencyVersion(item.latest_version),
      }),
      spinner: false,
    }
  }
  if (item.status === 'installed') {
    return {
      variant: 'ok',
      label: m.bots_dependencies_status_installed(),
      spinner: false,
    }
  }
  return {
    variant: 'surface',
    label: m.bots_dependencies_status_notInstalled(),
    spinner: false,
  }
}

export type DependencyPrimaryActionKind = 'install' | 'reinstall' | 'retry' | 'update' | 'viewProgress'

export interface DependencyPrimaryAction {
  readonly kind: DependencyPrimaryActionKind
  readonly label: string
  readonly operation?: DependencyOperationAction
  readonly variant: 'primary' | 'secondary'
  readonly disabled: boolean
}

export function dependencyRetryOperation(item: DependencyItem): DependencyOperationAction {
  if (dependencyAllows(item, 'reinstall') || dependencyAllows(item, 'update')) {
    if (dependencyUpdateAvailable({ ...item, status: 'installed' }) && dependencyAllows(item, 'update')) {
      return 'update'
    }
    return 'reinstall'
  }
  return 'install'
}

export function dependencyPrimaryAction(
  item: DependencyItem,
  workspaceState: DependencyWorkspaceState | undefined,
  options: { readonly ownsStream?: boolean } = {},
  m: Messages = getMessages(),
): DependencyPrimaryAction | null {
  if (dependencyPlatformUnsupported(item)) return null
  const disabled = workspaceState !== 'running' && workspaceState !== undefined

  if (dependencyInProgress(item)) {
    if (!options.ownsStream) return null
    return {
      kind: 'viewProgress',
      label: m.bots_dependencies_action_viewProgress(),
      variant: 'secondary',
      disabled: false,
    }
  }
  if (item.status === 'failed') {
    if (!item.actions?.length) return null
    return {
      kind: 'retry',
      label: m.common_retry(),
      operation: dependencyRetryOperation(item),
      variant: 'primary',
      disabled,
    }
  }
  if (item.status === 'missing') {
    if (!dependencyAllows(item, 'install')) return null
    return {
      kind: 'reinstall',
      label: m.bots_dependencies_action_reinstall(),
      operation: 'install',
      variant: 'primary',
      disabled,
    }
  }
  if (!item.status) {
    if (!dependencyAllows(item, 'install')) return null
    return {
      kind: 'install',
      label: m.bots_dependencies_action_install(),
      operation: 'install',
      variant: 'primary',
      disabled,
    }
  }
  if (dependencyUpdateAvailable(item)) {
    const operation = dependencyUpdateOperation(item)
    if (!operation) return null
    return {
      kind: 'update',
      label: m.bots_dependencies_action_update(),
      operation,
      variant: 'primary',
      disabled,
    }
  }
  return null
}

export type DependencyMenuActionKind = 'install' | 'reinstall' | 'rollback' | 'viewScript'

export interface DependencyMenuAction {
  readonly kind: DependencyMenuActionKind
  readonly operation?: DependencyOperationAction
  readonly label: string
  readonly destructive: boolean
  readonly disabled: boolean
  readonly separatorBefore: boolean
}

const SCRIPTED_ACTIONS: readonly DependencyAvailableAction[] = [
  'install',
  'update',
  'reinstall',
  'remove',
]

export function dependencyMenuActions(
  item: DependencyItem,
  workspaceState: DependencyWorkspaceState | undefined,
  m: Messages = getMessages(),
): DependencyMenuAction[] {
  const scripted =
    dependencyInProgress(item) || SCRIPTED_ACTIONS.some((action) => dependencyAllows(item, action))

  const viewScript: DependencyMenuAction = {
    kind: 'viewScript',
    label: m.bots_dependencies_action_viewScript(),
    destructive: false,
    disabled: false,
    separatorBefore: false,
  }

  if (dependencyPlatformUnsupported(item)) {
    return scripted ? [viewScript] : []
  }

  const readonly = (workspaceState !== 'running' && workspaceState !== undefined) || dependencyInProgress(item)
  const items: DependencyMenuAction[] = []

  const reinstallOperation: DependencyOperationAction | undefined = dependencyAllows(item, 'reinstall')
    ? 'reinstall'
    : item.status === 'installed' && dependencyAllows(item, 'install')
      ? 'install'
      : undefined
  if (reinstallOperation) {
    items.push({
      kind: 'reinstall',
      operation: reinstallOperation,
      label: m.bots_dependencies_action_reinstall(),
      destructive: false,
      disabled: readonly,
      separatorBefore: false,
    })
  }

  const previous = formatDependencyVersion(item.previous_version)
  if (previous && dependencyAllows(item, 'rollback')) {
    items.push({
      kind: 'rollback',
      label: m.bots_dependencies_action_rollback({ version: previous }),
      destructive: false,
      disabled: readonly,
      separatorBefore: false,
    })
  }

  if (scripted) {
    items.push({
      ...viewScript,
      separatorBefore: items.length > 0,
    })
  }

  return items
}

export type DependencyConfirmMode = 'install' | 'update' | 'reinstall'

export type DependencyScriptAction = 'install' | 'update' | 'remove' | 'reinstall' | 'rollback'

export function scriptActionsForDependency(item: DependencyItem): DependencyScriptAction[] {
  const actions: DependencyScriptAction[] = ['install']
  if (dependencyAllows(item, 'update')) actions.push('update')
  if (dependencyAllows(item, 'remove')) actions.push('remove')
  return actions
}

export function formatConnectorStatusLabel(
  connection: { readonly enabled?: boolean; readonly status?: string } | null | undefined,
  options: { readonly linked?: boolean } = {},
  m: Messages = getMessages(),
): string {
  if (options.linked === false || !connection) {
    return m.apps_connector_needsAuth()
  }
  if (connection.enabled === false) {
    return m.connectors_status_disabled()
  }
  switch ((connection.status ?? '').trim().toLowerCase()) {
    case 'active':
    case 'connected':
      return m.connectors_status_active()
    case 'pending':
      return m.connectors_status_pending()
    case 'reauth_required':
      return m.connectors_status_reauthRequired()
    case 'authorization_failed':
      return m.connectors_status_authorizationFailed()
    case 'disabled':
      return m.connectors_status_disabled()
    default:
      return m.connectors_status_unavailable()
  }
}

export function connectorNeedsReauth(
  connection: { readonly status?: string } | null | undefined,
): boolean {
  const status = (connection?.status ?? '').trim().toLowerCase()
  return status === 'pending' || status === 'reauth_required' || status === 'authorization_failed'
}

export function appConnectorNeedsReauth(connector: AppConnectorItem): boolean {
  return Boolean(connector.connection_id) && connectorNeedsReauth(connector.connector)
}
