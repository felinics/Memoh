import { getMessages, type Messages } from '@/infra/i18n'

export const LEGACY_PROVIDER_SCOPES = [
  { tab: 'models', detailQueryKey: 'provider' },
  { tab: 'voice', detailQueryKey: 'voiceProvider' },
  { tab: 'video', detailQueryKey: 'videoProvider' },
  { tab: 'web-search', detailQueryKey: 'webProvider' },
] as const

export const PROVIDER_SCOPES = LEGACY_PROVIDER_SCOPES.filter(scope => scope.tab === 'models')
export type ProviderScopeTab = (typeof LEGACY_PROVIDER_SCOPES)[number]['tab']

export const SCOPES_WITH_ADD: ReadonlySet<ProviderScopeTab> = new Set(['models', 'voice', 'video'])

export function isProviderScopeTab(value: unknown): value is ProviderScopeTab {
  return (
    typeof value === 'string'
    && (PROVIDER_SCOPES as readonly { tab: string }[]).some((scope) => scope.tab === value)
  )
}

export function getProviderScopeLabel(
  tab: ProviderScopeTab,
  m: Messages = getMessages(),
): string {
  switch (tab) {
    case 'models':
      return m.models_title()
    case 'voice':
      return m.sidebar_voice()
    case 'video':
      return m.sidebar_video()
    case 'web-search':
      return m.sidebar_webSearch()
  }
}

export interface ParsedProvidersRoute {
  readonly scope: ProviderScopeTab
  readonly detailKey: string | undefined
}

export function parseProvidersSubpath(subpath: readonly string[] | undefined): ParsedProvidersRoute {
  const first = subpath?.[0]?.trim()
  const second = subpath?.[1]?.trim()

  if (!first) {
    return { scope: 'models', detailKey: undefined }
  }

  if (isProviderScopeTab(first)) {
    return {
      scope: first,
      detailKey: second || undefined,
    }
  }

  // Removed scopes must not be interpreted as provider IDs.
  if (first === 'capabilities' || LEGACY_PROVIDER_SCOPES.some(scope => scope.tab === first)) {
    return { scope: 'models', detailKey: undefined }
  }

  // Fallback for direct provider id segment `#settings/providers/<id>`.
  return { scope: 'models', detailKey: first }
}

export function buildProvidersSubpath(
  scope: ProviderScopeTab,
  detailKey?: string,
): readonly string[] | undefined {
  if (!isProviderScopeTab(scope)) return undefined
  const cleanDetail = detailKey?.trim()
  if (cleanDetail) {
    return [scope, cleanDetail]
  }
  return scope === 'models' ? undefined : [scope]
}

export function parseProvidersTargetScope(activeTarget: string | null): ProviderScopeTab | null {
  if (!activeTarget) return null
  if (activeTarget === 'settings.providers.capabilities' || activeTarget.startsWith('settings.providers.capabilities.')) return 'models'
  return null
}
