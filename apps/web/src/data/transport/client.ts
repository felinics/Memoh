import { useSyncExternalStore } from 'react'
import { parseApiError } from '@memoh/api-sdk'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, writeTabScopedRaw } from '@/infra/tab-storage'
import {
  CURRENT_TEAM_STORAGE_KEY,
  getAuthRequestVersion,
  handleUnauthorized,
  runTeamSwitchHooks,
  setUnauthorizedHandler,
} from '../sync/auth-session'
import { platformApiErrorFromResponse } from './errors'

export { CURRENT_TEAM_STORAGE_KEY }

const teamListeners = new Set<() => void>()

function emitTeamChange(): void {
  for (const listener of teamListeners) {
    listener()
  }
}

export function getCurrentTeamId(): string {
  return readTabScopedRaw(CURRENT_TEAM_STORAGE_KEY, { seed: true })?.trim() ?? ''
}

export function setCurrentTeamId(teamId: string): void {
  const previous = getCurrentTeamId()
  const next = teamId.trim()
  writeTabScopedRaw(CURRENT_TEAM_STORAGE_KEY, next || null, { seed: true })
  if (previous !== next) {
    void runTeamSwitchHooks(previous, next)
    emitTeamChange()
  }
}

export function subscribeCurrentTeamId(listener: () => void): () => void {
  teamListeners.add(listener)
  return () => {
    teamListeners.delete(listener)
  }
}

export function useCurrentTeamId(): {
  teamId: string
  setTeamId: (teamId: string) => void
} {
  const teamId = useSyncExternalStore(
    subscribeCurrentTeamId,
    getCurrentTeamId,
    getCurrentTeamId,
  )
  return {
    teamId,
    setTeamId: setCurrentTeamId,
  }
}

/**
 * Unified workspace scope gate for Data Plane queries:
 * - Multi-tenant hosts require a non-empty `teamId`.
 * - Single-tenant hosts allow an empty `teamId`.
 */
export function hasWorkspaceScope(teamId?: string): boolean {
  if (!getBrowserHost().getRuntimeConfig().requiresTeamScope) return true
  const resolved = (teamId ?? getCurrentTeamId()).trim()
  return Boolean(resolved)
}

export interface SetupApiClientOptions {
  baseUrl?: string
  platformBaseUrl?: string
  publicOrigin?: string
  fetch?: typeof fetch
  onUnauthorized?: () => void
}

let configuredBaseUrl: string | undefined
let configuredBaseFetch: typeof fetch | undefined
let configuredPlatformBaseUrl: string | undefined
let hasExplicitPlatformBaseUrl = false
let configuredPublicOrigin: string | undefined

function parseAbsoluteOrigin(value: string): string | null {
  const trimmed = value.trim()
  if (!/^https?:\/\//i.test(trimmed)) return null
  try {
    return new URL(trimmed).origin
  } catch {
    return null
  }
}

export function getPlatformApiBase(): string {
  const raw = (
    configuredPlatformBaseUrl
    ?? getBrowserHost().getRuntimeConfig().platformApiBaseUrl
    ?? '/api/v1'
  ).trim().replace(/\/+$/, '')
  if (/^https?:\/\//i.test(raw)) {
    return raw
  }
  if (!hasExplicitPlatformBaseUrl) {
    const apiOrigin = parseAbsoluteOrigin(configuredBaseUrl || getBrowserHost().getRuntimeConfig().apiBaseUrl)
    const currentOrigin =
      typeof window !== 'undefined' && window.location
        ? window.location.origin
        : ''
    if (apiOrigin && (!currentOrigin || apiOrigin !== currentOrigin)) {
      const normalized = raw.startsWith('/') ? raw : `/${raw}`
      return `${apiOrigin}${normalized}`
    }
  }
  return raw
}

export function getPublicOrigin(): string {
  const explicit = configuredPublicOrigin?.trim() || getBrowserHost().getRuntimeConfig().publicOrigin?.trim()
  if (explicit) return explicit.replace(/\/+$/, '')
  if (typeof window !== 'undefined' && window.location) {
    return (window.location.origin || `${window.location.protocol}//${window.location.host}`).replace(/\/+$/, '')
  }
  return ''
}

export function platformApiUrl(path: string): string {
  const trimmed = path.trim()
  if (/^https?:\/\//i.test(trimmed)) {
    return trimmed
  }
  const normalized = trimmed.startsWith('/') ? trimmed : `/${trimmed}`
  return `${getPlatformApiBase()}${normalized}`
}

function platformRequest(
  path: string,
  init: RequestInit,
  includeTeamContext: boolean,
  explicitTeamId?: string,
): Promise<Response> {
  const headers = new Headers(init.headers)
  if (includeTeamContext) {
    const teamId = (explicitTeamId ?? getCurrentTeamId()).trim()
    if (teamId && !headers.has('X-Team-Id')) {
      headers.set('X-Team-Id', teamId)
    }
  } else {
    headers.delete('X-Team-Id')
    headers.delete('X-Team-ID')
  }
  const fetchImpl = configuredBaseFetch ?? globalThis.fetch
  return fetchImpl(platformApiUrl(path), {
    ...init,
    credentials: 'include',
    headers,
  })
}

export interface PlatformJsonOptions {
  unscoped?: boolean
  triggerUnauthorized?: boolean
  teamId?: string
  fallback?: string
}

export function platformFetch(
  path: string,
  init: RequestInit = {},
  teamId?: string,
): Promise<Response> {
  return platformRequest(path, init, true, teamId)
}

export function platformFetchUnscoped(path: string, init: RequestInit = {}): Promise<Response> {
  return platformRequest(path, init, false)
}

async function requestPlatformJson<T>(
  path: string,
  init: RequestInit,
  options: PlatformJsonOptions,
  allowMissing: boolean,
): Promise<T | null> {
  const version = getAuthRequestVersion()
  const response = options.unscoped
    ? await platformFetchUnscoped(path, init)
    : await platformFetch(path, init, options.teamId)
  if (allowMissing && response.status === 404) return null
  if (!response.ok) {
    const error = await platformApiErrorFromResponse(
      response,
      options.fallback ?? `Control-plane request failed (${response.status})`,
    )
    // IAM uses 401 for an incorrect current password as well as expiry.
    // Reject that form submission without clearing the active session.
    if (response.status === 401 && options.triggerUnauthorized !== false && error.reason !== 'INVALID_PASSWORD') {
      handleUnauthorized(version)
    }
    throw error
  }
  if (response.status === 204) {
    return undefined as T
  }
  return (await response.json()) as T
}

export function platformJson<T>(
  path: string,
  init: RequestInit = {},
  options: PlatformJsonOptions = {},
): Promise<T> {
  return requestPlatformJson<T>(path, init, options, false) as Promise<T>
}

// The tab may have been suspended while a second sign-in replaced the
// cookie. Only a current 401 can authorize clearing this tab's local drafts.
export async function browserSessionEnded(): Promise<boolean> {
  const version = getAuthRequestVersion()
  try {
    // The IAM transport gets its active tenant from this module. Resolve it
    // lazily and probe the cookie directly, never a cached workspace profile.
    const { accountClient } = await import('../v2')
    await accountClient.getMe({}, { signal: AbortSignal.timeout(8_000) })
    return false
  } catch (error) {
    return version === getAuthRequestVersion() && parseApiError(error).kind === 'unauthenticated'
  }
}

export function setupApiClient(options: SetupApiClientOptions = {}): void {
  const hostConfig = getBrowserHost().getRuntimeConfig()
  configuredBaseUrl = options.baseUrl?.trim() || hostConfig.apiBaseUrl
  configuredBaseFetch = options.fetch
  hasExplicitPlatformBaseUrl = options.platformBaseUrl !== undefined
  configuredPlatformBaseUrl = options.platformBaseUrl ?? hostConfig.platformApiBaseUrl
  configuredPublicOrigin = options.publicOrigin ?? hostConfig.publicOrigin

  if (options.onUnauthorized !== undefined) {
    setUnauthorizedHandler(options.onUnauthorized)
  }
}
