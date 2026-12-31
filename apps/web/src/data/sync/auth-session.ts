import { editionRuntime } from '@/infra/edition-runtime'
import { safeLocalRemove, safeSessionRemove } from '@/infra/tab-storage'
import { captureProviderReturn, clearProviderReturn, isProviderLink, isProviderReturn } from './provider-return'
export { EXCLUDED_QUERY_KEY_HEADS } from './query-keys'

export const PREFERENCES_V15_STORAGE_PREFIX = 'memoh:v15:prefs:'
export const COMPOSER_PAIR_DRAFT_PREFIX = 'memoh:composer-pair:'

export type AuthSessionClearReason = 'login' | 'logout' | 'token-cleared' | 'unauthorized'

export interface AuthSessionClearedDetail {
  reason: AuthSessionClearReason
}

export const AUTH_SESSION_CLEARED_EVENT = 'memoh:auth-session-cleared'
export const LEGACY_QUERY_CACHE_STORAGE_KEY = 'memoh:query-cache'
export const QUERY_CACHE_STORAGE_KEY = 'memoh:v15:query-cache'
export const FORCE_ONBOARDING_STORAGE_KEY = 'memoh:dev:force-onboarding'
export const ONBOARDING_IN_PROGRESS_STORAGE_KEY = 'memoh:v15:onboarding-in-progress'
export const CURRENT_TEAM_STORAGE_KEY = 'memoh.current_team_id'
export const INVITE_TOKEN_STORAGE_KEY = 'memoh.invite_token'
export const INVITE_TARGET_STORAGE_KEY = 'memoh:v15:pending-invitation'
export const RETURN_TO_STORAGE_KEY = 'memoh.return_to'

const SECRET_FIELD_PATTERN = /(^|_)(api_?key|apikey|access_?key|app_?key|auth_?key|setup_?key|signing_?key|encryption_?key|token|password|passwd|private_?key|credentials?|authorization|auth_?token|bearer)$|^secret(_|$)|_secret(_|$)/
const SCHEMA_SUBTREE_KEYS: ReadonlySet<string> = new Set(['config_schema', 'user_config_schema'])

export function isSecretField(key: string): boolean {
  const normalized = key.replace(/([a-z0-9])([A-Z])/g, '$1_$2').toLowerCase()
  return SECRET_FIELD_PATTERN.test(normalized)
}

/**
 * Recursively strip secret-bearing fields before persisting query data to disk,
 * while preserving `config_schema` / `user_config_schema` field descriptors.
 */
export function deepStripSecrets<T>(value: T): T {
  if (Array.isArray(value)) {
    return value.map((item) => deepStripSecrets(item)) as T
  }
  if (value && typeof value === 'object') {
    const entries = Object.entries(value as Record<string, unknown>)
      .filter(([key]) => !isSecretField(key))
      .map(([key, val]) => [key, SCHEMA_SUBTREE_KEYS.has(key) ? val : deepStripSecrets(val)])
    return Object.fromEntries(entries) as T
  }
  return value
}

const USER_SCOPED_STORAGE_KEYS = [
  CURRENT_TEAM_STORAGE_KEY,
  INVITE_TOKEN_STORAGE_KEY,
  INVITE_TARGET_STORAGE_KEY,
  RETURN_TO_STORAGE_KEY,
  'chat-bot-id',
  'chat-bot-route',
  'chat-session-id',
  'chat-explicit-selection',
  'chat-draft-intent',
  'chat-input-drafts',
  'pinned-bot-ids',
  'bot-order',
  'workspace-working-workdir',
  'memoh:workbench:v1',
  'workspace-layout',
  'memoh.onboarding.force',
  'user',
  FORCE_ONBOARDING_STORAGE_KEY,
  ONBOARDING_IN_PROGRESS_STORAGE_KEY,
  LEGACY_QUERY_CACHE_STORAGE_KEY,
  QUERY_CACHE_STORAGE_KEY,
] as const

const PENDING_AUTH_FLOW_STORAGE_KEYS: ReadonlySet<string> = new Set([
  INVITE_TOKEN_STORAGE_KEY,
  INVITE_TARGET_STORAGE_KEY,
  RETURN_TO_STORAGE_KEY,
])

const PRESERVED_ON_UNAUTHORIZED_STORAGE_KEYS: ReadonlySet<string> = new Set([
  'chat-draft-intent',
  'workspace-layout',
  'pinned-bot-ids',
  'bot-order',
])

export interface QueryCachePersistenceHooks {
  cancelPendingSave: () => void
  removeFromDisk: () => void
  clearInMemory?: () => void | Promise<void>
}

export type SessionResetHook = (reason: AuthSessionClearReason) => void | Promise<void>

export interface AccessSessionInvalidationOptions {
  readonly refresh?: boolean
}

export type AccessSessionInvalidationHook = (
  options?: AccessSessionInvalidationOptions,
) => void | Promise<void>

export interface TeamSwitchContext {
  previousTeamId: string
  nextTeamId: string
}

export type TeamSwitchHook = (context: TeamSwitchContext) => void | Promise<void>

let persistenceHooks: QueryCachePersistenceHooks | null = null
const sessionResetHooks = new Map<string, SessionResetHook>()
const beforeUnauthorizedHooks = new Map<string, () => void>()
const accessSessionInvalidationHooks = new Map<string, AccessSessionInvalidationHook>()
const teamSwitchHooks = new Map<string, TeamSwitchHook>()

export function registerQueryCachePersistenceHooks(hooks: QueryCachePersistenceHooks | null): void {
  persistenceHooks = hooks
}

export function registerSessionResetHook(id: string, fn: SessionResetHook): () => void {
  sessionResetHooks.set(id, fn)
  return () => {
    if (sessionResetHooks.get(id) === fn) {
      sessionResetHooks.delete(id)
    }
  }
}

export function registerBeforeUnauthorizedHook(id: string, fn: () => void): () => void {
  beforeUnauthorizedHooks.set(id, fn)
  return () => {
    if (beforeUnauthorizedHooks.get(id) === fn) {
      beforeUnauthorizedHooks.delete(id)
    }
  }
}

export function registerAccessSessionInvalidationHook(
  id: string,
  fn: AccessSessionInvalidationHook,
): () => void {
  accessSessionInvalidationHooks.set(id, fn)
  return () => {
    if (accessSessionInvalidationHooks.get(id) === fn) {
      accessSessionInvalidationHooks.delete(id)
    }
  }
}

export async function invalidateAccessSessionCache(
  options?: AccessSessionInvalidationOptions,
): Promise<void> {
  for (const hook of Array.from(accessSessionInvalidationHooks.values())) {
    try {
      await hook(options)
    } catch {
      // Keep remaining invalidation hooks running if one fails.
    }
  }
}

// Keep `memoh:v15:prefs:*` keys intact across 401/logout because every key is already
// strictly scoped by `(edition, userId, teamId)`; wiping them on session expiry destroyed
// bot groups, pinned sessions, and appearance settings and forced re-migration of stale 1.0 values.

export function registerTeamSwitchHook(id: string, fn: TeamSwitchHook): () => void {
  teamSwitchHooks.set(id, fn)
  return () => {
    if (teamSwitchHooks.get(id) === fn) {
      teamSwitchHooks.delete(id)
    }
  }
}

export async function runTeamSwitchHooks(previousTeamId: string, nextTeamId: string): Promise<void> {
  const context: TeamSwitchContext = { previousTeamId, nextTeamId }
  for (const hook of Array.from(teamSwitchHooks.values())) {
    try {
      await hook(context)
    } catch {
      // Keep remaining team-switch hooks running if one fails.
    }
  }
}

export function clearPersistedQueryCache(): void {
  persistenceHooks?.cancelPendingSave()
  persistenceHooks?.removeFromDisk()
  safeLocalRemove(QUERY_CACHE_STORAGE_KEY)
  safeLocalRemove(LEGACY_QUERY_CACHE_STORAGE_KEY)
}

export function clearPersistedUserScopedState(reason?: AuthSessionClearReason): void {
  const preservePendingAuthFlow = reason === 'login' || reason === 'unauthorized'
  editionRuntime.clearUserStorage?.(preservePendingAuthFlow)
  const preserveUserDraftsAndPrefs = reason === 'unauthorized'
  for (const key of USER_SCOPED_STORAGE_KEYS) {
    if (preservePendingAuthFlow && PENDING_AUTH_FLOW_STORAGE_KEYS.has(key)) {
      continue
    }
    if (preserveUserDraftsAndPrefs && PRESERVED_ON_UNAUTHORIZED_STORAGE_KEYS.has(key)) {
      continue
    }
    // The composer only reads this tab's account- and team-scoped entries.
    // Keep the 1.0 seed until sign-in, and purge both stores on sign-out.
    if (preservePendingAuthFlow && key === 'chat-input-drafts') {
      if (reason === 'login') safeLocalRemove(key)
      continue
    }
    safeLocalRemove(key)
    safeSessionRemove(key)
  }
  if (!preserveUserDraftsAndPrefs && typeof localStorage !== 'undefined') {
    try {
      for (let i = localStorage.length - 1; i >= 0; i -= 1) {
        const key = localStorage.key(i)
        if (key?.startsWith(COMPOSER_PAIR_DRAFT_PREFIX)) {
          localStorage.removeItem(key)
        }
      }
    } catch {
      // Ignore storage access failures in private/restricted environments.
    }
  }
}

let sessionVersion = 0
// A cookie can change without remounting the workspace (another tab may
// simply renew the same account). Retire earlier requests immediately.
let authRequestVersion = 0

export function getAuthRequestVersion(): number {
  return authRequestVersion
}

export function getAuthSessionVersion(): number {
  return sessionVersion
}

export async function notifyAuthSessionCleared(reason: AuthSessionClearReason): Promise<void> {
  authRequestVersion++
  if (reason === 'logout' || reason === 'token-cleared') clearProviderReturn()
  persistenceHooks?.cancelPendingSave()
  await persistenceHooks?.clearInMemory?.()
  persistenceHooks?.cancelPendingSave()
  persistenceHooks?.removeFromDisk()
  clearPersistedUserScopedState(reason)

  for (const hook of Array.from(sessionResetHooks.values())) {
    try {
      await hook(reason)
    } catch {
      // Keep remaining reset hooks running if one fails.
    }
  }

  sessionVersion += 1
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent<AuthSessionClearedDetail>(AUTH_SESSION_CLEARED_EVENT, {
      detail: { reason },
    }))
  }
}

export function onAuthSessionCleared(
  callback: (detail: AuthSessionClearedDetail) => void,
): () => void {
  if (typeof window === 'undefined') return () => {}
  const listener = (event: Event) => {
    callback((event as CustomEvent<AuthSessionClearedDetail>).detail)
  }
  window.addEventListener(AUTH_SESSION_CLEARED_EVENT, listener)
  return () => window.removeEventListener(AUTH_SESSION_CLEARED_EVENT, listener)
}

// ---------------------------------------------------------------------------
// Global 401 deduplication lock
// ---------------------------------------------------------------------------

let unauthorizedNotified = false
let onUnauthorizedHandler: (() => void) | undefined

export function setUnauthorizedHandler(handler: (() => void) | undefined): void {
  onUnauthorizedHandler = handler
}

export function isUnauthorizedNotified(): boolean {
  return unauthorizedNotified
}

export function handleUnauthorized(requestVersion = authRequestVersion): void {
  if (requestVersion !== authRequestVersion || unauthorizedNotified) return
  unauthorizedNotified = true
  // Run synchronous pre-redirect invalidation hooks (e.g. cachedAccessSession) so
  // route guards on `/login` never bounce back to `/` while async cleanup runs.
  for (const hook of Array.from(beforeUnauthorizedHooks.values())) {
    try {
      hook()
    } catch {
      // Keep remaining hooks running if one fails.
    }
  }
  void notifyAuthSessionCleared('unauthorized')
  onUnauthorizedHandler?.()
}

/** Reset the 401 dedup lock after a successful login so future expiry triggers redirect again. */
export function resetUnauthorizedNotice(): void {
  authRequestVersion++
  unauthorizedNotified = false
}

// ---------------------------------------------------------------------------
// `return_to` redirect whitelist
// ---------------------------------------------------------------------------

const CONTROL_CHARS = /[\u0000-\u001f\u007f]/
const INTERNAL_ORIGIN = 'https://memoh.invalid'
const MAX_RETURN_TO_LENGTH = 2048

export const RETURN_TO_DISALLOWED_PREFIXES = [
  '/login',
  '/logout',
  '/signup',
  '/auth',
  '/settings/email-change',
  '/setup',
  '/oauth',
  '/onboarding',
  '/api',
  '/dev',
] as const

export function normalizeRoutePath(pathname: string): string {
  const lower = pathname.toLowerCase()
  return lower.length > 1 ? lower.replace(/\/+$/, '') || '/' : lower
}

export function normalizeLocationSearch(search: string | undefined | null): string {
  if (!search) return ''
  return search.startsWith('?') ? search : `?${search}`
}

export function normalizeLocationHash(hash: string | undefined | null): string {
  if (!hash) return ''
  return hash.startsWith('#') ? hash : `#${hash}`
}

function isSafeRawPath(value: string): boolean {
  if (!value.startsWith('/') || value.startsWith('//') || value.startsWith('/\\')) return false
  if (value.includes('\\') || CONTROL_CHARS.test(value)) return false
  return true
}

function parseAllowedReturnUrl(input: string): URL | null {
  if (!isSafeRawPath(input)) return null
  let parsed: URL
  try {
    parsed = new URL(input, INTERNAL_ORIGIN)
  } catch {
    return null
  }
  if (parsed.origin !== INTERNAL_ORIGIN) return null
  if (!parsed.pathname.startsWith('/') || parsed.pathname.includes('//')) return null
  const canonical = normalizeRoutePath(parsed.pathname)
  if (isProviderLink(canonical) && (parsed.hash || parsed.search)) return null
  if (RETURN_TO_DISALLOWED_PREFIXES.some((prefix) => canonical === prefix || canonical.startsWith(`${prefix}/`))) {
    return null
  }
  return parsed
}

export function sanitizeReturnTo(raw: unknown, fallback = '/'): string {
  const candidate = Array.isArray(raw) ? raw[0] : raw
  if (typeof candidate !== 'string') return fallback
  const trimmed = candidate.trim()
  if (!trimmed || trimmed.length > MAX_RETURN_TO_LENGTH) return fallback

  // This fixed local destination contains only a random, document-local ID.
  if (isProviderReturn(trimmed)) return trimmed
  const parsed = parseAllowedReturnUrl(trimmed)
  if (!parsed) return fallback

  let decodedPathname = parsed.pathname
  for (let pass = 0; pass < 3; pass += 1) {
    let next: string
    try {
      next = decodeURIComponent(decodedPathname)
    } catch {
      return fallback
    }
    if (!parseAllowedReturnUrl(next)) return fallback
    if (next === decodedPathname) break
    decodedPathname = next
  }

  return `${parsed.pathname}${parsed.search}${parsed.hash}`
}

export function isUnauthorizedRedirectExempt(pathname: unknown): boolean {
  if (typeof pathname !== 'string' || !pathname) return false
  const normalized = normalizeRoutePath(pathname)
  return (
    normalized === '/login'
    || normalized.startsWith('/login/')
    || normalized === '/signup/complete'
    || normalized === '/settings/email-change'
    || normalized === '/invite'
    || normalized === '/invite/accept'
  )
}

export interface UnauthorizedRedirectRouter {
  state: { location: { pathname: string; searchStr: string; hash: string } }
  history: { replace: (path: string) => void }
}

export interface UnauthorizedRedirectOptions {
  isExempt?: (pathname: string) => boolean
  sanitize?: (raw: unknown, fallback?: string) => string
  onBeforeRedirect?: (safeReturnTo: string) => void
}

export function createUnauthorizedRedirectHandler(
  router: UnauthorizedRedirectRouter,
  options: UnauthorizedRedirectOptions = {},
): () => void {
  const isExempt = options.isExempt ?? isUnauthorizedRedirectExempt
  const sanitize = options.sanitize ?? sanitizeReturnTo

  return () => {
    const { pathname, searchStr, hash } = router.state.location
    if (isExempt(pathname)) return
    const fullPath = `${pathname}${normalizeLocationSearch(searchStr)}${normalizeLocationHash(hash)}`
    const provider = captureProviderReturn(normalizeRoutePath(pathname), hash)
    const safeReturnTo = sanitize(provider ?? fullPath, '/')
    options.onBeforeRedirect?.(safeReturnTo)
    const target = safeReturnTo === '/'
      ? '/login'
      : `/login?return_to=${encodeURIComponent(safeReturnTo)}`
    router.history.replace(target)
  }
}
