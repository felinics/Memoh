import {
  captureProviderReturn,
  clearProviderReturn,
  isUnauthorizedRedirectExempt,
  normalizeLocationHash,
  normalizeLocationSearch,
  normalizeRoutePath,
  readInterruptedWorkspace,
  RETURN_TO_DISALLOWED_PREFIXES,
  RETURN_TO_STORAGE_KEY,
  sanitizeReturnTo,
} from '@/data'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'

export {
  isUnauthorizedRedirectExempt,
  normalizeLocationHash,
  normalizeLocationSearch,
  normalizeRoutePath,
  RETURN_TO_DISALLOWED_PREFIXES,
  RETURN_TO_STORAGE_KEY,
  sanitizeReturnTo,
}

export {
  parseHandleParam,
  type ParsedHandleParam,
} from './bot-route'

export function isWorkbenchPathname(pathname: string): boolean {
  const normalized = normalizeRoutePath(pathname)
  return normalized === '/' || normalized.startsWith('/@')
}

export interface ReturnToLocationLike {
  pathname: string
  search?: string
  searchStr?: string
  hash?: string
}

export function toReturnToParam(raw: unknown): string | undefined {
  const safe = sanitizeReturnTo(raw, '')
  if (!safe || safe === '/') return undefined
  return safe
}

export function captureReturnTo(location: ReturnToLocationLike): string | undefined {
  const search = normalizeLocationSearch(location.searchStr ?? location.search)
  const hash = normalizeLocationHash(location.hash)
  return captureProviderReturn(normalizeRoutePath(location.pathname), hash)
    ?? toReturnToParam(`${location.pathname}${search}${hash}`)
}

export function savePendingReturnTo(raw: unknown): string | undefined {
  const valid = toReturnToParam(raw)
  if (!valid) return undefined
  safeSessionSet(RETURN_TO_STORAGE_KEY, valid)
  return valid
}

export function peekPendingReturnTo(): string | undefined {
  return toReturnToParam(safeSessionGet(RETURN_TO_STORAGE_KEY))
}

export function clearPendingReturnTo(): void {
  safeSessionRemove(RETURN_TO_STORAGE_KEY)
}

export function consumePendingReturnTo(): string | undefined {
  const pending = peekPendingReturnTo()
  clearPendingReturnTo()
  return pending
}

export function resolveReturnTo(queryReturnTo: unknown, fallback = '/'): string {
  return toReturnToParam(queryReturnTo) ?? peekPendingReturnTo() ?? fallback
}

export function consumeReturnTo(queryReturnTo: unknown, fallback = '/'): string {
  const resolved = resolveReturnTo(queryReturnTo, fallback)
  clearPendingReturnTo()
  return resolved
}

export function consumeSignInReturnTo(queryReturnTo: unknown): string {
  const saved = peekPendingReturnTo()
  const target = consumeReturnTo(queryReturnTo)
  // A shared team ID does not make the interrupted account's private task
  // a destination for another user. Keep intentional new links intact.
  if (saved !== target || readInterruptedWorkspace()?.sameUser !== false) return target
  const url = new URL(target, 'https://memoh.invalid')
  const path = normalizeRoutePath(url.pathname)
  // The invitation verifies its own binding after sign-in.
  if (path === '/invite' || path === '/invite/accept') return target
  clearProviderReturn()
  return '/'
}

export function buildLoginRedirectPath(target?: unknown): string {
  const returnTo = toReturnToParam(target) ?? peekPendingReturnTo()
  if (!returnTo) return '/login'
  savePendingReturnTo(returnTo)
  return `/login?return_to=${encodeURIComponent(returnTo)}`
}

// A standalone development route can survive sign-in without making the
// regular /onboarding flow a valid return target for itself.
export const ONBOARDING_REPLAY_PATH = import.meta.env.DEV ? '/try-onboarding' : undefined
export const ONBOARDING_GUEST_PATH = import.meta.env.DEV ? '/try-onboarding/guest' : undefined

export function buildOnboardingRedirectPath(target?: unknown): string {
  const returnTo = toReturnToParam(target) ?? peekPendingReturnTo()
  if (!returnTo) return '/onboarding'
  if (ONBOARDING_REPLAY_PATH && returnTo.split(/[?#]/, 1)[0] === ONBOARDING_REPLAY_PATH) return returnTo
  savePendingReturnTo(returnTo)
  return `/onboarding?return_to=${encodeURIComponent(returnTo)}`
}

export function buildSetupRedirectPath(
  mode: 'create' | 'no-team' | 'provisioning',
  target?: unknown,
): string {
  const params = new URLSearchParams({ mode })
  const returnTo = toReturnToParam(target) ?? peekPendingReturnTo()
  if (returnTo) {
    savePendingReturnTo(returnTo)
    params.set('return_to', returnTo)
  }
  return `/setup?${params.toString()}`
}
