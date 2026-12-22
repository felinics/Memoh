import type {
  HandlersAppConnectorItem,
  HandlersAppDependencyItem,
  HandlersAppItem,
  HandlersAppListResponse,
  HandlersAppRemovalPreviewResponse,
  HandlersAppSkillItem,
  HandlersSupermarketAppCategory,
  HandlersSupermarketAppTranslation,
  HandlersWorkspaceDependencyItem,
  HandlersWorkspaceDependencyListResponse,
  HandlersWorkspaceDependencyPreflightItem,
  HandlersWorkspaceDependencyPreflightResponse,
} from '@memohai/sdk'
import type { DependencyOperationAction } from '../integrations/integrations.queries'

export type AppItem = HandlersAppItem
export type AppListResponse = HandlersAppListResponse
export type AppDependencyItem = HandlersAppDependencyItem
export type AppConnectorItem = HandlersAppConnectorItem
export type AppSkillItem = HandlersAppSkillItem
export type AppStatus = NonNullable<AppItem['status']>
export type AppWorkspaceState = NonNullable<AppListResponse['workspace_state']>
export type AppRemovalPreview = HandlersAppRemovalPreviewResponse
export type AppCategory = HandlersSupermarketAppCategory
export type AppTranslations = Record<string, HandlersSupermarketAppTranslation>

export function normalizeSupermarketAppDetail<
  T extends {
    tags?: readonly string[] | null
    skills?: readonly unknown[] | null
    dependencies?: readonly string[] | null
    connectors?: readonly unknown[] | null
    revision?: string | null
  },
>(
  item: T,
): Omit<T, 'tags' | 'skills' | 'dependencies' | 'connectors' | 'revision'> & {
  tags: NonNullable<T['tags']>
  skills: NonNullable<T['skills']>
  dependencies: NonNullable<T['dependencies']>
  connectors: NonNullable<T['connectors']>
  revision: string
} {
  return {
    ...item,
    tags: (item.tags ?? []) as NonNullable<T['tags']>,
    skills: (item.skills ?? []) as NonNullable<T['skills']>,
    dependencies: (item.dependencies ?? []) as NonNullable<T['dependencies']>,
    connectors: (item.connectors ?? []) as NonNullable<T['connectors']>,
    revision: item.revision ?? '',
  }
}

export type DependencyItem = HandlersWorkspaceDependencyItem
export type DependencyListResponse = HandlersWorkspaceDependencyListResponse
export type DependencyWorkspaceState = NonNullable<DependencyListResponse['workspace_state']>
export type DependencyAvailableAction = NonNullable<DependencyItem['actions']>[number]
export type PreflightResponse = HandlersWorkspaceDependencyPreflightResponse
export type PreflightItem = HandlersWorkspaceDependencyPreflightItem

function localeKey(language: string): string {
  return language.toLowerCase().split(/[-_]/)[0] ?? 'en'
}

type AppText = {
  name?: string
  description?: string
  app_id?: string
  translations?: AppTranslations
}

export function appDisplayName(item: AppText, language = 'en'): string {
  return item.translations?.[localeKey(language)]?.name?.trim()
    || item.name?.trim()
    || item.app_id?.trim()
    || ''
}

export function appDisplayDescription(item: AppText, language = 'en'): string {
  return item.translations?.[localeKey(language)]?.description?.trim()
    || item.description?.trim()
    || ''
}

export function categoryDisplayName(
  category: Pick<AppCategory, 'name' | 'names'> | undefined,
  fallback: string,
  language = 'en',
): string {
  return category?.names?.[localeKey(language)]?.trim() || category?.name?.trim() || fallback
}

export function appInProgress(item: Pick<AppItem, 'status'>): boolean {
  return item.status === 'installing' || item.status === 'updating' || item.status === 'removing'
}

export function appUpdateAvailable(item: Pick<AppItem, 'available_revision' | 'revision'>): boolean {
  const available = item.available_revision?.trim() ?? ''
  return Boolean(available) && available !== (item.revision ?? '')
}

export function appNeedsAttention(item: AppItem): boolean {
  return item.status === 'partial' || item.status === 'failed'
}

export function formatDependencyVersion(version: string | undefined | null): string {
  const trimmed = (version ?? '').trim()
  return trimmed.replace(/^[vV](?=\d)/, '')
}

export function validDependencyVersion(value: string): boolean {
  const version = value.trim()
  return !version || (/^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$/.test(version) && !version.includes('..'))
}

export function dependencyInProgress(item: Pick<DependencyItem, 'status'>): boolean {
  return item.status === 'installing' || item.status === 'updating' || item.status === 'removing'
}

export function dependencyPlatformUnsupported(item: Pick<DependencyItem, 'platform_supported'>): boolean {
  return item.platform_supported === false
}

export function dependencyUpdateAvailable(
  item: Pick<DependencyItem, 'status' | 'update_available' | 'latest_version' | 'installed_version'>,
): boolean {
  if (item.status !== 'installed') return false
  if (item.update_available === true) return true
  const latest = formatDependencyVersion(item.latest_version)
  return Boolean(latest) && latest !== formatDependencyVersion(item.installed_version)
}

export function dependencyAllows(
  item: Pick<DependencyItem, 'actions'>,
  action: DependencyAvailableAction,
): boolean {
  return Array.isArray(item.actions) && item.actions.includes(action)
}

export function dependencyUpdateOperation(
  item: Pick<DependencyItem, 'actions'>,
): DependencyOperationAction | null {
  if (dependencyAllows(item, 'update')) return 'update'
  if (dependencyAllows(item, 'install')) return 'install'
  return null
}

type DependencyText = Pick<DependencyItem, 'id' | 'name' | 'description' | 'translations'>

export function dependencyText(
  item: DependencyText,
  field: 'name' | 'description',
  language = 'en',
): string {
  const locale = localeKey(language)
  return item.translations?.[locale]?.[field]?.trim()
    || item.translations?.en?.[field]?.trim()
    || item[field]?.trim()
    || (field === 'name' ? item.id?.trim() ?? '' : '')
}

export function dependencyDisplayName(item: DependencyText, language = 'en'): string {
  return dependencyText(item, 'name', language)
}

export function appDependencyUpdates(item: Pick<AppItem, 'dependencies'>): AppDependencyItem[] {
  return (item.dependencies ?? []).filter(
    (dep) => Boolean(dep.dependency) && dependencyUpdateAvailable(dep.dependency!),
  )
}

export function appHasUpdates(item: AppItem): boolean {
  return appUpdateAvailable(item) || appDependencyUpdates(item).length > 0
}

export function appKey(item: Pick<AppItem, 'registry_id' | 'app_id'>): string {
  return `${item.registry_id ?? ''}/${item.app_id ?? ''}`
}

export function prerequisiteOrder(
  rootIds: string[],
  requiresOf: (id: string) => string[] | undefined,
): string[] {
  const roots = new Set(rootIds)
  const seen = new Set<string>()
  const order: string[] = []
  const visit = (id: string) => {
    if (seen.has(id)) return
    seen.add(id)
    for (const required of requiresOf(id) ?? []) visit(required)
    if (!roots.has(id)) order.push(id)
  }
  rootIds.forEach(visit)
  return order
}

export function missingPrerequisites(
  item: DependencyItem,
  items: DependencyItem[],
): DependencyItem[] {
  const byId = new Map(items.map((entry) => [entry.id ?? '', entry]))
  return prerequisiteOrder([item.id ?? ''], (id) => byId.get(id)?.requires)
    .map((id) => byId.get(id) ?? ({ id, name: id } as DependencyItem))
    .filter((entry) => entry.status !== 'installed')
}

export function prerequisiteRevisions(
  item: DependencyItem,
  items: DependencyItem[],
): Record<string, string> {
  const byId = new Map(items.map((entry) => [entry.id ?? '', entry]))
  const revisions: Record<string, string> = {}
  for (const id of prerequisiteOrder([item.id ?? ''], (other) => byId.get(other)?.requires)) {
    const revision = byId.get(id)?.definition_revision
    if (revision) revisions[id] = revision
  }
  return revisions
}
