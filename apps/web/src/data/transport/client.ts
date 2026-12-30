import { readToken, usesTokenAuth } from '../account/token'
import { supportActions } from '../edition-extensions'
import { useSyncExternalStore } from 'react'
import { client } from '@memohai/sdk/client'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, writeTabScopedRaw } from '@/infra/tab-storage'
import {
  getAuthRequestVersion,
  handleUnauthorized,
  runTeamSwitchHooks,
  setUnauthorizedHandler,
} from '../sync/auth-session'
import {
  withErrorResponse,
} from './errors'

const teamListeners = new Set<() => void>()

function emitTeamChange(): void {
  for (const listener of teamListeners) {
    listener()
  }
}

export function getCurrentTeamId(): string {
  const key = supportActions().scope?.storageKey
  return key ? readTabScopedRaw(key, { seed: true })?.trim() ?? '' : ''
}

export function setCurrentTeamId(teamId: string): void {
  const key = supportActions().scope?.storageKey
  if (!key) return
  const previous = getCurrentTeamId()
  const next = teamId.trim()
  writeTabScopedRaw(key, next || null, { seed: true })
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
  return resolved ? supportActions().scopeHeaders?.(resolved) : undefined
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
  teamId?: string
  subresource?: boolean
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
  const raw = client.getConfig().baseUrl?.trim() || getBrowserHost().getRuntimeConfig().apiBaseUrl || '/api'
  return raw.replace(/\/+$/, '') || '/api'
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

export function apiToken(input: RequestInfo | URL): string {
  if (!usesTokenAuth()) return ''
  const origin = typeof window === 'undefined' ? 'http://localhost' : window.location.href
  const base = new URL(`${getApiBase()}/`, origin)
  const url = new URL(input instanceof Request ? input.url : input, origin)
  if (url.protocol !== base.protocol || url.host !== base.host || !url.pathname.startsWith(base.pathname)) return ''
  return readToken()
}

function authorizedInit(input: RequestInfo | URL, init?: RequestInit, token = apiToken(input)): RequestInit {
  const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined))
  if (token && !headers.has('Authorization')) headers.set('Authorization', `Bearer ${token}`)
  return { ...init, credentials: 'omit', headers }
}

export function sdkRawFetch(): typeof fetch {
  if (!usesTokenAuth()) return configuredBaseFetch ?? globalThis.fetch
  return (input, init) => {
    const fetchImpl = configuredBaseFetch ?? globalThis.fetch
    return fetchImpl(input, authorizedInit(input, init))
  }
}

/**
 * Build a Data Plane URL for browser subresources (`<img>`, `<a>`,
 * raw fetch, WebSocket) that cannot send custom headers.
 */
export function sdkApiUrl(options: SdkUrlOptions): string {
  const query: Record<string, unknown> = { ...options.query }
  const scopeKey = supportActions().scope?.queryKey
  if (scopeKey && query[scopeKey] === undefined) {
    const teamId = options.teamId?.trim() || getCurrentTeamId()
    if (teamId) query[scopeKey] = teamId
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
  const result = client.buildUrl({
    ...client.getConfig(),
    baseUrl: getApiBase(),
    ...options,
    query,
  })
  if (!options.subresource) return result
  const token = apiToken(result)
  if (!token) return result
  const resource = new URL(result, window.location.href)
  resource.searchParams.set('token', token)
  return resource.href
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
  const server = usesTokenAuth() && getBrowserHost().serverConnection?.storageScope
  const url = server && resolved.startsWith('/api/')
    ? new URL(server + resolved.slice('/api'.length))
    : new URL(resolved, `${fallbackOrigin}/`)
  const token = apiToken(resolved)
  if (token) url.searchParams.set('token', token)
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

export async function withWsTicket(url: string): Promise<string> {
  return supportActions().socketUrl?.(url) ?? url
}

let sessionProbe: { version: number; pending: Promise<boolean> } | undefined

// A workspace can reject access while the account session is still valid,
// e.g. during provisioning. Preserve the request error but only reset the
// entire app on confirmed expiry. Concurrent requests share the same check.
export async function handleWorkspaceUnauthorized(version: number): Promise<void> {
  if (version !== getAuthRequestVersion()) return
  const config = getBrowserHost().getRuntimeConfig()
  if (config.hostKind === 'browser' && config.requiresTeamScope) {
    if (sessionProbe?.version !== version) {
      const pending = (supportActions().browserSessionEnded?.() ?? Promise.resolve(true)).finally(() => {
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
    const bearer = usesTokenAuth()
    const token = apiToken(input)
    const requestInit = bearer
      ? authorizedInit(input, init, token)
      : input instanceof Request ? init : { ...init, credentials: init?.credentials ?? 'include' } as RequestInit
    const response = await fetchImpl(input, requestInit)
    if (response.status === 401 && (!bearer || (token && token === readToken()))) {
      await handleWorkspaceUnauthorized(version)
    }
    return response
  }
}

function addDataPlaneTeamHeader(request: Request): Request {
  for (const [name, value] of Object.entries(dataPlaneTeamHeaders() ?? {})) {
    if (!request.headers.has(name)) request.headers.set(name, value)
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
 * Configure the dual-plane `@memohai/sdk` Data Plane and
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
    credentials: usesTokenAuth() ? 'omit' : 'include',
    fetch: createApiFetch(options.fetch),
  })

  installSdkInterceptors()
}

export { client as sdkClient }
