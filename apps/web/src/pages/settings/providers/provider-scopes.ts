import { getMessages, type Messages } from '@/infra/i18n'

export const PROVIDER_SCOPES = [
  { tab: 'models', detailQueryKey: 'provider' },
  { tab: 'voice', detailQueryKey: 'voiceProvider' },
  { tab: 'video', detailQueryKey: 'videoProvider' },
  { tab: 'web-search', detailQueryKey: 'webProvider' },
] as const

export type ProviderScopeTab = (typeof PROVIDER_SCOPES)[number]['tab']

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

  // Backward compatibility with legacy 1.5 `#settings/providers/capabilities/<kind>` hashes.
  if (first === 'capabilities') {
    if (second === 'speech' || second === 'transcription') {
      return { scope: 'voice', detailKey: undefined }
    }
    if (second === 'video') {
      return { scope: 'video', detailKey: undefined }
    }
    return { scope: 'web-search', detailKey: undefined }
  }

  // Fallback for direct provider id segment `#settings/providers/<id>`.
  return { scope: 'models', detailKey: first }
}

export function buildProvidersSubpath(
  scope: ProviderScopeTab,
  detailKey?: string,
): readonly string[] | undefined {
  const cleanDetail = detailKey?.trim()
  if (cleanDetail) {
    return [scope, cleanDetail]
  }
  return scope === 'models' ? undefined : [scope]
}

export function parseProvidersTargetScope(activeTarget: string | null): ProviderScopeTab | null {
  if (!activeTarget) return null
  if (activeTarget === 'settings.providers.capabilities') {
    return 'web-search'
  }
  const prefix = 'settings.providers.capabilities.'
  if (!activeTarget.startsWith(prefix)) return null
  const kind = activeTarget.slice(prefix.length).split('.')[0] ?? ''
  if (kind === 'speech' || kind === 'transcription') return 'voice'
  if (kind === 'video') return 'video'
  if (kind === 'search' || kind === 'fetch') return 'web-search'
  return null
}
