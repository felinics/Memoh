import { useSyncExternalStore } from 'react'
import { parseApiError } from '@memoh/api-sdk'
import { client } from '@memohai/sdk/client'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, writeTabScopedRaw } from '@/infra/tab-storage'
import {
  CURRENT_TEAM_STORAGE_KEY,
  getAuthRequestVersion,
  handleUnauthorized,
  runTeamSwitchHooks,
  setUnauthorizedHandler,
} from '../sync/auth-session'
import {
  apiErrorFromResponse,
  platformApiErrorFromResponse,
  withErrorResponse,
} from './errors'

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

export function dataPlaneTeamHeaders(teamId?: string): Record<string, string> | undefined {
  const resolved = (teamId ?? getCurrentTeamId()).trim()
  return resolved ? { 'X-Team-ID': resolved } : undefined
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

export interface SdkUrlOptions {
  url: string
  path?: Record<string, unknown>
  query?: Record<string, unknown>
}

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

export function getApiBase(): string {
  const raw = client.getConfig().baseUrl?.trim() || getBrowserHost().getRuntimeConfig().apiBaseUrl || '/api/memoh'
  return raw.replace(/\/+$/, '') || '/api/memoh'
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
    const apiOrigin = parseAbsoluteOrigin(getApiBase())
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

export function sdkRawFetch(): typeof fetch {
  return configuredBaseFetch ?? globalThis.fetch
}

/**
 * Build a Data Plane (`/api/memoh`) URL for browser subresources (`<img>`, `<a>`,
 * raw fetch, WebSocket) that cannot send `X-Team-ID`. Always appends `?team_id=`
 * when a team is active.
 */
export function sdkApiUrl(options: SdkUrlOptions): string {
  const query: Record<string, unknown> = { ...options.query }
  const teamId = getCurrentTeamId()
  if (teamId && query.team_id === undefined) {
    query.team_id = teamId
  }
  const trimmedUrl = options.url.trim()
  if (/^https?:\/\//i.test(trimmedUrl)) {
    const absolute = new URL(trimmedUrl)
    for (const [key, value] of Object.entries(query)) {
      if (value !== undefined && value !== null) {
        absolute.searchParams.set(key, String(value))
      }
    }
    return absolute.toString()
  }
  return client.buildUrl({
    ...client.getConfig(),
    baseUrl: getApiBase(),
    ...options,
    query,
  })
}

export function sdkApiBaseUrl(): string {
  const configured = getApiBase()
  const normalized = configured.endsWith('/') ? configured : `${configured}/`
  try {
    return new URL(normalized).toString().replace(/\/$/, '')
  } catch {
    return new URL(normalized, `${getPublicOrigin() || 'http://localhost'}/`).toString().replace(/\/$/, '')
  }
}

export function sdkWebSocketUrl(options: SdkUrlOptions): string {
  const resolved = sdkApiUrl(options)
  const fallbackOrigin = parseAbsoluteOrigin(getApiBase()) || getPublicOrigin() || 'http://localhost'
  const url = new URL(resolved, `${fallbackOrigin}/`)
  url.protocol = url.protocol === 'https:' || url.protocol === 'wss:' ? 'wss:' : 'ws:'
  return url.toString()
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
  const fetchImpl = sdkRawFetch()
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

export function platformJsonOrNull<T>(
  path: string,
  init: RequestInit = {},
  options: PlatformJsonOptions = {},
): Promise<T | null> {
  return requestPlatformJson<T>(path, init, options, true)
}

/**
 * Request a 30-second single-use WebSocket ticket via Control Plane (`POST /api/v1/ws-tickets`).
 */
export async function requestWsTicket(): Promise<string> {
  const version = getAuthRequestVersion()
  const response = await platformFetch('/ws-tickets', { method: 'POST' })
  if (response.status === 401) {
    handleUnauthorized(version)
  }
  if (!response.ok) {
    throw await apiErrorFromResponse(response, `ws ticket request failed: ${response.status}`)
  }
  const payload = (await response.json()) as { ticket?: string }
  if (!payload.ticket) {
    throw withErrorResponse(new Error('ws ticket response missing ticket'), response)
  }
  return payload.ticket
}

export async function withWsTicket(wsUrl: string): Promise<string> {
  const ticket = await requestWsTicket()
  const url = new URL(wsUrl)
  url.searchParams.set('ticket', ticket)
  return url.toString()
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

let sessionProbe: { version: number; pending: Promise<boolean> } | undefined

// A workspace can reject access while the platform cookie is still valid,
// e.g. during provisioning. Preserve the request error but only reset the
// entire app on confirmed expiry. Concurrent requests share the same check.
export async function handleWorkspaceUnauthorized(version: number): Promise<void> {
  if (version !== getAuthRequestVersion()) return
  const config = getBrowserHost().getRuntimeConfig()
  if (config.hostKind === 'browser' && config.requiresTeamScope) {
    if (sessionProbe?.version !== version) {
      const pending = browserSessionEnded().finally(() => {
        if (sessionProbe?.pending === pending) sessionProbe = undefined
      })
      sessionProbe = { version, pending }
    }
    if (!await sessionProbe.pending) return
  }
  handleUnauthorized(version)
}

function createApiFetch(baseFetch?: typeof fetch): typeof fetch {
  return async (input, init) => {
    const version = getAuthRequestVersion()
    const fetchImpl = baseFetch ?? globalThis.fetch
    const response =
      input instanceof Request
        ? await fetchImpl(input, init)
        : await fetchImpl(input, { ...init, credentials: init?.credentials ?? 'include' })
    if (response.status === 401) {
      await handleWorkspaceUnauthorized(version)
    }
    return response
  }
}

function addDataPlaneTeamHeader(request: Request): Request {
  const teamId = getCurrentTeamId()
  if (teamId && !request.headers.has('X-Team-ID')) {
    request.headers.set('X-Team-ID', teamId)
  }
  return request
}

function attachErrorResponseStatus(error: unknown, response?: Response): unknown {
  const status = response?.status
  if (typeof status !== 'number') return error
  if (error instanceof Error) {
    if (typeof (error as { status?: unknown }).status !== 'number') {
      ;(error as Error & { status?: number }).status = status
    }
    return error
  }
  if (error && typeof error === 'object' && !Array.isArray(error)) {
    if (typeof (error as { status?: unknown }).status === 'number') return error
    return { ...(error as Record<string, unknown>), status }
  }
  if (typeof error === 'string') {
    return error ? { status, message: error } : { status }
  }
  return { status }
}

function installSdkInterceptors(): void {
  if (!client.interceptors.error.exists(withErrorResponse)) {
    client.interceptors.error.use(withErrorResponse)
  }
  if (!client.interceptors.error.exists(attachErrorResponseStatus)) {
    client.interceptors.error.use(attachErrorResponseStatus)
  }
  if (!client.interceptors.request.exists(addDataPlaneTeamHeader)) {
    client.interceptors.request.use(addDataPlaneTeamHeader)
  }
}

/**
 * Configure the dual-plane `@memohai/sdk` Data Plane (`/api/memoh`) and
 * Control Plane (`/api/v1`) clients.
 */
export function setupApiClient(options: SetupApiClientOptions = {}): void {
  const hostConfig = getBrowserHost().getRuntimeConfig()
  configuredBaseFetch = options.fetch
  hasExplicitPlatformBaseUrl = options.platformBaseUrl !== undefined
  configuredPlatformBaseUrl = options.platformBaseUrl ?? hostConfig.platformApiBaseUrl
  configuredPublicOrigin = options.publicOrigin ?? hostConfig.publicOrigin

  if (options.onUnauthorized !== undefined) {
    setUnauthorizedHandler(options.onUnauthorized)
  }

  client.setConfig({
    baseUrl: options.baseUrl ?? hostConfig.apiBaseUrl,
    credentials: 'include',
    fetch: createApiFetch(options.fetch),
  })

  installSdkInterceptors()
}

export { client as sdkClient }
