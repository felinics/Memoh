import type { ConnectitConnector } from '@memohai/sdk'
import type { AppOperation } from './app-operations.store'
import type { AppConnectorItem, AppItem } from './helpers'

export interface AppConnectorPlan {
  readonly revision?: string
  readonly connectors?: readonly Pick<AppConnectorItem, 'type' | 'required'>[]
}

const CONNECTOR_TYPE = /^[a-z][a-z0-9_]*$/
const SAFE_ICON_NAME = /^[a-z0-9][a-z0-9_-]*$/i

export function validConnectorCatalog(entries: ConnectitConnector[]) {
  return Array.isArray(entries) && entries.every(entry => typeof entry?.type === 'string' && CONNECTOR_TYPE.test(entry.type))
}

// Keep only local icon names so browsing a connector never triggers remote requests.
export function connectorCatalogForDisplay(entries: ConnectitConnector[]): ConnectitConnector[] {
  return entries.map(entry => {
    const icon = typeof entry.icon_url === 'string' ? entry.icon_url.trim() : ''
    return { ...entry, icon_url: SAFE_ICON_NAME.test(icon) ? icon : undefined }
  })
}

export function hasAppConnectorSetup(operation: AppOperation) {
  return operation.action !== 'remove' && (Boolean(operation.connectorPlan?.connectors?.length)
    || operation.steps.some(step => step.kind === 'connector'
      && (step.status === 'linked' || step.status === 'needs_auth')))
}

export function canAuthorizeAppConnector(ref: AppConnectorItem) {
  return ref.status === 'needs_auth' && !ref.connection_id && !ref.connector
}

export function appForAuthorization(operation: AppOperation, items: AppItem[] | undefined): AppItem | null {
  if (!Array.isArray(items)) return null
  const app = items.find(item =>
    operation.installationId
      ? item?.installation_id === operation.installationId
      : item?.registry_id === operation.registryId && item.app_id === operation.appId,
  )
  if (!app?.installation_id?.trim()
    || (app.status !== 'installed' && app.status !== 'partial')
    || !app.connectors?.length) {
    return null
  }
  return app
}
