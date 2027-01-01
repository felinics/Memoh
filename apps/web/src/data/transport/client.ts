import { useSyncExternalStore } from 'react'
import { parseApiError } from '@memoh/api-sdk'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, writeTabScopedRaw } from '@/infra/tab-storage'
import {
  CURRENT_TEAM_STORAGE_KEY,
  getAuthRequestVersion,
  runTeamSwitchHooks,
  setUnauthorizedHandler,
} from '../sync/auth-session'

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
  publicOrigin?: string
  onUnauthorized?: () => void
}

let configuredPublicOrigin: string | undefined

export function getPublicOrigin(): string {
  const explicit = configuredPublicOrigin?.trim() || getBrowserHost().getRuntimeConfig().publicOrigin?.trim()
  if (explicit) return explicit.replace(/\/+$/, '')
  if (typeof window !== 'undefined' && window.location) {
    return (window.location.origin || `${window.location.protocol}//${window.location.host}`).replace(/\/+$/, '')
  }
  return ''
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
  configuredPublicOrigin = options.publicOrigin ?? getBrowserHost().getRuntimeConfig().publicOrigin

  if (options.onUnauthorized !== undefined) {
    setUnauthorizedHandler(options.onUnauthorized)
  }
}
