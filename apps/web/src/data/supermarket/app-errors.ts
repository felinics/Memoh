import { getMessages, type Messages } from '@/infra/i18n'
import type { AppItem, DependencyItem } from './helpers'

export function resolveCatalogErrorCode(
  code: string | undefined,
  m: Messages = getMessages(),
): string | undefined {
  const normalized = (code ?? '').trim().replace(/\./g, '_')
  switch (normalized) {
    case 'app_busy':
      return m.errors_app_busy()
    case 'app_dependencies_unavailable':
      return m.errors_app_dependencies_unavailable()
    case 'app_not_found':
      return m.errors_app_not_found()
    case 'app_operation_failed':
      return m.errors_app_operation_failed()
    case 'app_operation_timeout':
      return m.errors_app_operation_timeout()
    case 'app_prerequisite_failed':
      return m.errors_app_prerequisite_failed()
    case 'app_request_invalid':
      return m.errors_app_request_invalid()
    case 'connector_conflict':
      return m.errors_connector_conflict()
    case 'connector_not_configured':
      return m.errors_connector_not_configured()
    case 'connector_not_found':
      return m.errors_connector_not_found()
    case 'connector_operation_failed':
      return m.errors_connector_operation_failed()
    case 'connector_request_invalid':
      return m.errors_connector_request_invalid()
    case 'connector_request_rejected':
      return m.errors_connector_request_rejected()
    case 'connector_upstream_unavailable':
      return m.errors_connector_upstream_unavailable()
    case 'workspace_dependency_action_unsupported':
      return m.errors_workspace_dependency_action_unsupported()
    case 'workspace_dependency_busy':
      return m.errors_workspace_dependency_busy()
    case 'workspace_dependency_catalog_unavailable':
      return m.errors_workspace_dependency_catalog_unavailable()
    case 'workspace_dependency_definition_invalid':
      return m.errors_workspace_dependency_definition_invalid()
    case 'workspace_dependency_definition_unavailable':
      return m.errors_workspace_dependency_definition_unavailable()
    case 'workspace_dependency_discovery_failed':
      return m.errors_workspace_dependency_discovery_failed()
    case 'workspace_dependency_not_found':
      return m.errors_workspace_dependency_not_found()
    case 'workspace_dependency_operation_failed':
      return m.errors_workspace_dependency_operation_failed()
    case 'workspace_dependency_operation_interrupted':
      return m.errors_workspace_dependency_operation_interrupted()
    case 'workspace_dependency_operation_unknown':
      return m.errors_workspace_dependency_operation_unknown()
    case 'workspace_dependency_platform_unsupported':
      return m.errors_workspace_dependency_platform_unsupported()
    case 'workspace_dependency_prerequisites_changed':
      return m.errors_workspace_dependency_prerequisites_changed()
    case 'workspace_dependency_request_invalid':
      return m.errors_workspace_dependency_request_invalid()
    case 'workspace_dependency_rollback_unavailable':
      return m.errors_workspace_dependency_rollback_unavailable()
    case 'workspace_dependency_workspace_missing':
      return m.errors_workspace_dependency_workspace_missing()
    case 'workspace_dependency_workspace_not_running':
      return m.errors_workspace_dependency_workspace_not_running()
    default:
      return undefined
  }
}

export function resolveAppLastError(
  item: Pick<AppItem, 'last_error' | 'last_error_code'>,
  m: Messages = getMessages(),
): string {
  const fromCode = resolveCatalogErrorCode(item.last_error_code, m)
  if (fromCode) return fromCode
  return item.last_error?.trim() || item.last_error_code?.trim() || ''
}

export function resolveDependencyLastError(
  item: Pick<DependencyItem, 'last_error' | 'last_error_code'>,
  m: Messages = getMessages(),
): string {
  const fromCode = resolveCatalogErrorCode(item.last_error_code, m)
  if (fromCode) return fromCode
  return item.last_error?.trim() || item.last_error_code?.trim() || ''
}
