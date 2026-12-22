import type {
  AccessGateDecision,
  AccessPolicy,
  AccessTeamSummary,
  RouteAccessMeta,
  RuntimeStateReader,
} from '@/editions/types'
import {
  buildLoginRedirectPath,
  buildOnboardingRedirectPath,
  buildSetupRedirectPath,
  captureReturnTo,
  consumeReturnTo,
  consumeSignInReturnTo,
  normalizeLocationHash,
  normalizeLocationSearch,
  normalizeRoutePath,
  resolveReturnTo,
} from '@/shared/routing/return-to'

export interface AccessGateInput {
  pathname: string
  search?: string
  hash?: string
  meta: RouteAccessMeta
  isAuthenticated: boolean
  teams: readonly AccessTeamSummary[]
  currentTeamId: string
  setCurrentTeamId: (teamId: string) => void | Promise<void>
  teamCreationAllowed: boolean
  readRuntimeState: RuntimeStateReader
  hasOnboardingInProgress: () => boolean
  ensureOnboarding: () => Promise<boolean>
  resetOnboarding?: () => Promise<boolean>
  accessPolicy: AccessPolicy
}

function parseQueryRecord(search: string): Record<string, string | undefined> {
  const params = new URLSearchParams(search.startsWith('?') ? search.slice(1) : search)
  const record: Record<string, string | undefined> = {}
  for (const [key, value] of params.entries()) {
    if (record[key] === undefined) {
      record[key] = value
    }
  }
  return record
}

export async function evaluateAccessGate(input: AccessGateInput): Promise<AccessGateDecision> {
  const normalizedPath = normalizeRoutePath(input.pathname)
  const search = normalizeLocationSearch(input.search)
  const hash = normalizeLocationHash(input.hash)
  const query = parseQueryRecord(search)

  if (input.meta.accessLevel === 'public') {
    return { kind: 'allow' }
  }

  if (normalizedPath === '/login') {
    if (input.isAuthenticated) {
      return {
        kind: 'redirect',
        to: consumeSignInReturnTo(query.return_to),
        replace: true,
      }
    }
    return { kind: 'allow' }
  }

  if (!input.isAuthenticated) {
    const returnTarget = query.return_to ?? captureReturnTo({
      pathname: input.pathname,
      search,
      hash,
    })
    return {
      kind: 'redirect',
      to: buildLoginRedirectPath(returnTarget),
      replace: true,
    }
  }

  return input.accessPolicy.evaluate({
    pathname: normalizedPath,
    search,
    hash,
    query,
    meta: input.meta,
    teams: input.teams,
    currentTeamId: input.currentTeamId,
    setCurrentTeamId: input.setCurrentTeamId,
    teamCreationAllowed: input.teamCreationAllowed,
    readRuntimeState: input.readRuntimeState,
    hasOnboardingInProgress: input.hasOnboardingInProgress,
    ensureOnboarding: input.ensureOnboarding,
    resetOnboarding: input.resetOnboarding,
    returnTo: {
      captureCurrent: () => captureReturnTo({ pathname: input.pathname, search, hash }),
      resolve: (queryReturnTo, fallback = '/') => resolveReturnTo(queryReturnTo, fallback),
      consume: (queryReturnTo, fallback = '/') => consumeReturnTo(queryReturnTo, fallback),
      buildLoginRedirect: buildLoginRedirectPath,
      buildOnboardingRedirect: buildOnboardingRedirectPath,
      buildSetupRedirect: buildSetupRedirectPath,
    },
  })
}
