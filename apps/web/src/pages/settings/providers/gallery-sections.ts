import type {
  fetchCapabilityQueries,
  searchCapabilityQueries,
  speechCapabilityQueries,
  transcriptionCapabilityQueries,
  useModelsQuery,
  useProviderOAuthStatusQuery,
  useProvidersQuery,
  useProviderTemplatesQuery,
  videoCapabilityQueries,
} from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'

export type ProviderRecord = NonNullable<ReturnType<typeof useProvidersQuery>['data']>[number]
export type ModelRecord = NonNullable<ReturnType<typeof useModelsQuery>['data']>[number]
export type ProviderTemplateRecord = NonNullable<ReturnType<typeof useProviderTemplatesQuery>['data']>[number]
export type ProviderOAuthStatusRecord = NonNullable<ReturnType<typeof useProviderOAuthStatusQuery>['data']>

export type SearchProviderRecord = NonNullable<
  ReturnType<typeof searchCapabilityQueries.useListQuery>['data']
>[number]
export type SearchProviderMetaRecord = NonNullable<
  ReturnType<typeof searchCapabilityQueries.useMetaQuery>['data']
>[number]
export type FetchProviderRecord = NonNullable<
  ReturnType<typeof fetchCapabilityQueries.useListQuery>['data']
>[number]
export type FetchProviderMetaRecord = NonNullable<
  ReturnType<typeof fetchCapabilityQueries.useMetaQuery>['data']
>[number]
export type SpeechProviderRecord = NonNullable<
  ReturnType<typeof speechCapabilityQueries.useListQuery>['data']
>[number]
export type SpeechProviderMetaRecord = NonNullable<
  ReturnType<typeof speechCapabilityQueries.useMetaQuery>['data']
>[number]
export type SpeechModelRecord = NonNullable<
  ReturnType<typeof speechCapabilityQueries.useModelsQuery>['data']
>[number]
export type TranscriptionModelRecord = NonNullable<
  ReturnType<typeof transcriptionCapabilityQueries.useModelsQuery>['data']
>[number]
export type VideoProviderRecord = NonNullable<
  ReturnType<typeof videoCapabilityQueries.useListQuery>['data']
>[number]
export type VideoProviderMetaRecord = NonNullable<
  ReturnType<typeof videoCapabilityQueries.useMetaQuery>['data']
>[number]
export type VideoModelRecord = NonNullable<
  ReturnType<typeof videoCapabilityQueries.useModelsQuery>['data']
>[number]

export interface GallerySection<T> {
  readonly key: string
  readonly items: readonly T[]
}

/**
 * Slices one page across stacked gallery sections so all sections share a single pagination bar.
 */
export function pageSections<S extends GallerySection<unknown>>(
  sections: readonly S[],
  page: number,
  pageSize: number,
): S[] {
  const start = (page - 1) * pageSize
  const end = start + pageSize
  const out: S[] = []
  let offset = 0

  for (const section of sections) {
    const from = Math.max(start - offset, 0)
    const to = Math.min(end - offset, section.items.length)
    if (from < to) {
      out.push({ ...section, items: section.items.slice(from, to) })
    }
    offset += section.items.length
  }

  return out
}

export function avatarInitials(name: string | null | undefined, fallback = '?'): string {
  const trimmed = name?.trim() ?? ''
  if (!trimmed) return fallback
  const parts = trimmed.split(/\s+/).filter(Boolean)
  if (parts.length >= 2) {
    const first = Array.from(parts[0] ?? '')[0] ?? ''
    const second = Array.from(parts[1] ?? '')[0] ?? ''
    return `${first}${second}`.toUpperCase() || fallback
  }
  return Array.from(trimmed).slice(0, 2).join('').toUpperCase()
}

export function sanitizeConfigRecord(input: Record<string, unknown>): Record<string, unknown> {
  const result: Record<string, unknown> = {}
  for (const [key, value] of Object.entries(input)) {
    if (value === '' || value === null || value === undefined) continue
    result[key] = value
  }
  return result
}

export function cloneConfigRecord(raw: Record<string, unknown> | null | undefined): Record<string, unknown> {
  if (!raw) return {}
  const out: Record<string, unknown> = {}
  for (const [key, value] of Object.entries(raw)) {
    if (value && typeof value === 'object' && !Array.isArray(value)) {
      out[key] = { ...(value as Record<string, unknown>) }
    } else if (Array.isArray(value)) {
      out[key] = [...value]
    } else {
      out[key] = value
    }
  }
  return out
}

export interface ProviderTestProbeResult {
  readonly status?: string
  readonly reachable?: boolean
  readonly code?: string
  readonly latency_ms?: number
  readonly args?: Record<string, unknown>
}

export function asProviderTestProbeResult(value: unknown): ProviderTestProbeResult | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null
  return value as ProviderTestProbeResult
}

export function resolveProbeFailureText(
  result: ProviderTestProbeResult | null,
  kind: 'provider' | 'model',
  m: Messages = getMessages(),
): string {
  if (kind === 'model' && result?.status === 'model_not_supported') {
    return m.models_testModelNotSupported()
  }
  if (result?.code) {
    const localized = lookupErrorMessage(
      result.code,
      result.args as Record<string, string | number> | undefined,
      undefined,
      m,
    )
    if (localized) return localized
  }
  if (kind === 'provider') {
    return result?.reachable === false ? m.provider_unreachable() : m.provider_testFailed()
  }
  return m.models_testFailed()
}

export function extractUpstreamError(value: unknown): string {
  if (!value || typeof value !== 'object') return ''
  const args = (value as { args?: Record<string, unknown> }).args
  const upstream = args?.upstream
  return typeof upstream === 'string' ? upstream.trim() : ''
}
