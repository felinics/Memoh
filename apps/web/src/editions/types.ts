import type { ReactNode } from 'react'
import type { EditionRuntime } from '@/infra/edition-runtime'
import type { EditionId } from '@memohai/core/host'
import type { TargetManifest } from '@memohai/core/targets'

export type RouteAccessLevel = 'public' | 'auth' | 'team'
export type RouteLayoutKind = 'workbench' | 'fullscreen'

export interface RouteAccessMeta {
  accessLevel: RouteAccessLevel
  layout: RouteLayoutKind
  exemptUnauthorizedRedirect?: boolean
}

export interface EditionRouteDefinition {
  id: string
  path: string
  label: string
  access?: RouteAccessMeta
  component: () => ReactNode
}

export interface EditionAuthProvider {
  id: string
  supportsEmailCode: boolean
  supportsOAuth: boolean
  supportsPasswordLogin: boolean
  supportsMultiTeam: boolean
  isTeamLimitError?: (error: unknown) => boolean
  supportsPlatformAccount: boolean
  loginPath: string
}

export interface LegacyRedirectLocation {
  pathname: string
  search: string
  hash: string
}

export interface LegacyRedirectRule {
  id: string
  match: (location: LegacyRedirectLocation) => string | null
}

export interface AccessTeamSummary {
  team_id: string
  role?: string
  name?: string
}

export type AccessGateDecision =
  | { kind: 'allow' }
  | { kind: 'redirect'; to: string; replace: true }

export interface AccessPolicyReturnToBridge {
  captureCurrent: () => string | undefined
  resolve: (queryReturnTo?: string, fallback?: string) => string
  consume: (queryReturnTo?: string, fallback?: string) => string
  buildLoginRedirect: (target?: unknown) => string
  buildSetupRedirect: (mode: 'create' | 'no-team' | 'provisioning', target?: unknown) => string
}

export interface AccessPolicyContext {
  pathname: string
  search: string
  hash: string
  query: Record<string, string | undefined>
  meta: RouteAccessMeta
  teams: readonly AccessTeamSummary[]
  currentTeamId: string
  setCurrentTeamId: (teamId: string) => void | Promise<void>
  teamCreationAllowed: boolean
  returnTo: AccessPolicyReturnToBridge
}

export interface AccessPolicy {
  evaluate: (context: AccessPolicyContext) => Promise<AccessGateDecision>
}

export interface Edition {
  readonly id: EditionId
  readonly displayName: string
  readonly runtime?: EditionRuntime
  readonly routes: readonly EditionRouteDefinition[]
  readonly legacyRedirects: readonly LegacyRedirectRule[]
  readonly accessPolicy: AccessPolicy
  readonly authProvider: EditionAuthProvider
  readonly targetManifest: TargetManifest
}
