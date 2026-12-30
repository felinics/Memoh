import type { LucideProps } from 'lucide-react'
import type { NativeGroup } from '@/shared/settings/native-panel'
import type { QueryClient } from '@tanstack/react-query'
import type { DataEditionExtensions } from '@/data'
import type { ComponentType, ReactNode } from 'react'
import type { EditionId } from '@memohai/core/host'
import type { TargetManifest } from '@memohai/core/targets'
import type { BotSummary, TeamSessionItem } from '@/data'
import type { Messages } from '@/infra/i18n'

export interface UserAccountMenuItem {
  readonly id: string
  readonly label: string
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly danger?: boolean
  readonly disabled?: boolean
  readonly onSelect: () => void
}

export interface UserMenuSlotProps {
  readonly onAction: (action: () => void) => void
  readonly onWarmSettings?: () => void
}

export type RouteAccessLevel = 'public' | 'auth' | 'team' | 'runtime'
export type RouteLayoutKind = 'workbench' | 'fullscreen'

export interface RouteAccessMeta {
  accessLevel: RouteAccessLevel
  layout: RouteLayoutKind
  exemptUnauthorizedRedirect?: boolean
  allowMissingWorkspace?: boolean
  allowTeamIdQuerySwitch?: boolean
}

export interface EditionRouteDefinition {
  id: string
  path: string
  label: string
  access?: RouteAccessMeta
  component: () => ReactNode
}

export interface EditionSettingsNavItem {
  adminOnly?: boolean
  icon?: ComponentType<LucideProps>
  id: string
  getLabel: (m: Messages) => string
  group: 'workspace' | 'team' | 'system'
  order: number
  component?: ComponentType
}

export interface UpgradeWelcomeProps {
  readonly scope: string
  readonly teamId: string
  readonly pathname: string
  readonly routeBot: BotSummary | null | undefined
  readonly routeSessionId: string
  readonly selectedBotId?: string | null
  readonly lastRuntimeBotId?: string | null
  readonly botById: ReadonlyMap<string, BotSummary>
  readonly sessions: readonly TeamSessionItem[]
  readonly onSeen: () => void
  readonly onSelectBot: (botId: string) => void
  readonly onSelectSession: (botId: string, sessionId: string) => void
  readonly onCloseSidebar?: () => void
  readonly onDismiss: () => void
}

export interface EditionSlotMap {
  security?: ComponentType<{ supportsPlatformAccount: boolean }>
  devices?: ComponentType
  switchWorkspace?: ComponentType<{ teamId: string }>
  workspaceAccess?: ComponentType<{ children: ReactNode; requireTeam?: boolean }>
  upgradeWelcome?: ComponentType<UpgradeWelcomeProps>
  sidebarUsage?: ComponentType<{ onOpenSettings: (section: string) => void }>
  headerBadge?: ComponentType
  useUserMenuWorkspaceItems?: () => readonly UserAccountMenuItem[]
  /** Keeps the account menu's data observed while its trigger is mounted, so the menu opens complete. */
  useUserMenuData?: (enabled: boolean) => void
  userMenuPrimarySection?: ComponentType<UserMenuSlotProps>
  userMenuSupportItems?: ComponentType<UserMenuSlotProps>
  userMenuTeamSection?: ComponentType<UserMenuSlotProps>
  supportDialog?: ComponentType<{ readonly deferAnnouncements: boolean }>
}

export interface EditionAuthProvider {
  pendingSignInKey?: string
  recheckPrefixes?: readonly string[]
  id: string
  supportsEmailCode: boolean
  supportsOAuth: boolean
  supportsPasswordLogin: boolean
  supportsMultiTeam: boolean
  supportsPlatformAccount: boolean
  supportsDeviceSessions: boolean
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

export type TeamRuntimeRouteState =
  | 'active'
  | 'provisioning'
  | 'missing'
  | 'failed'
  | 'unavailable'
  | 'unknown'
  | 'unauthorized'

export type RuntimeStateReader = (
  teamId: string,
) => Promise<TeamRuntimeRouteState>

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
  buildOnboardingRedirect: (target?: unknown) => string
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
  readRuntimeState: RuntimeStateReader
  hasOnboardingInProgress: () => boolean
  ensureOnboarding: () => Promise<boolean>
  resetOnboarding?: () => Promise<boolean>
  returnTo: AccessPolicyReturnToBridge
}

export interface AccessPolicy {
  evaluate: (context: AccessPolicyContext) => Promise<AccessGateDecision>
}

export type AddSearchEntry = (id: string, label: (messages: Messages) => string, destination: string, aliases?: string) => void

export interface UsagePresentation {
  readonly recordCost?: (record: object) => number | undefined
  readonly formatCostValue?: (micros: number | undefined) => string
  readonly formatCost?: (micros: number | undefined, messages: Messages) => string
  readonly nativePanel?: ComponentType<{ teamId: string; groups: NativeGroup[]; loading: boolean }>
  readonly periodSection?: ComponentType<{ teamId: string }>
  readonly metricsSection?: ComponentType<{ teamId: string }>
  readonly costLabel?: (m: Messages) => string
  readonly showCost?: boolean
}
export interface Edition {
  readonly register?: () => void
  readonly usage?: UsagePresentation
  readonly useAccountAccess: (teamId: string) => { owner: boolean; isLoading: boolean }
  readonly useSearchOptions: (enabled: boolean) => { passwordLogin: boolean; addEntries?: (add: AddSearchEntry, managed: boolean) => void }
  readonly usePasswordEnabled: () => boolean
  readonly usePasswordUpdate: () => ((input: { current_password: string; new_password: string }) => Promise<unknown>) | undefined
  readonly useCatalog: (providerId: string | undefined, managed: boolean) => { refresh: () => Promise<void>; pending: boolean }
  readonly useReadiness: (teamId: string, enabled: boolean) => {
    query: { error: unknown; data: unknown; refetch: () => void; isFetching: boolean }
    state: TeamRuntimeRouteState | null; failed: boolean; title: string; subtitle: string
  }
  readonly usePlanAccess: (teamId: string) => boolean
  readonly planDestination?: { section: string; target: string }
  readonly loginPage: () => ReactNode
  readonly extensions?: Partial<DataEditionExtensions>
  readonly readRuntimeState?: RuntimeStateReader
  readonly loadMemberships?: (signal: AbortSignal) => Promise<AccessTeamSummary[]>
  readonly cacheMemberships?: (client: QueryClient, data: AccessTeamSummary[]) => void
  readonly prefetchSettings?: (client: QueryClient, scope: string, staleTime: number) => void
  readonly refreshMenu?: (client: QueryClient, scope: string) => void
  readonly id: EditionId
  readonly displayName: string
  readonly routes: readonly EditionRouteDefinition[]
  readonly legacyRedirects: readonly LegacyRedirectRule[]
  readonly accessPolicy: AccessPolicy
  readonly settingsNavItems: readonly EditionSettingsNavItem[]
  readonly preloadSettingsChunks?: () => void
  readonly slots: EditionSlotMap
  readonly authProvider: EditionAuthProvider
  readonly targetManifest: TargetManifest
}
