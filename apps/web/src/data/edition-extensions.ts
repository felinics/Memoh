import type { AccountAdapter } from './account/auth.queries'
import type { GetPingResponse, HandlersGetContainerResponse, ProvidersGetResponse } from '@memohai/sdk'
import type { ServerCapabilities } from './account/capabilities.queries'
import type { Messages } from '@/infra/i18n'
import type { ComponentType, ReactNode } from 'react'

interface BotScope { botId: string; teamId?: string }
type Limits = NonNullable<NonNullable<ReturnType<typeof import('./bots/container.queries').useContainerMetricsQuery>['data']>['resource_limits']>
export type DisplayStatus = 'idle' | 'connecting' | 'connected' | 'disconnected' | 'unavailable'
export interface DisplayConnection {
  readonly socket: WebSocket | null
  readonly status: DisplayStatus
  readonly unavailableReason: string
  subscribe: (listener: () => void) => () => void
  addRef: () => void
  removeRef: () => void
  inputReady: () => boolean
  acquireConnection: () => Promise<boolean>
  disconnect: () => void
}

export interface WorkspaceExtensions {
  capabilities?: (data: GetPingResponse) => Partial<ServerCapabilities>
  lastError?: (container: HandlersGetContainerResponse) => string | undefined
  providerManaged?: (provider: ProvidersGetResponse) => boolean | undefined
  storageLabels?: (m: Messages) => {
    deletePreserveSuccess: string
    removingKeepHint: string
    emptyDescription: string
    deleteDialogBodyKeep: string
    deleteDialogBodyWipe: string
    deleteKeepLabel: string
    deleteKeepDesc: string
    templateHint: string
  }
  createDisplay?: (botId: string, options: { teamId?: string; scope: string }) => DisplayConnection
  members?: ComponentType<BotScope>
  resources?: ComponentType<BotScope & { target: string; limits: Limits | null; disabled: boolean; onRequiresRecreate?: () => void }>
  connectionSettings?: ComponentType<BotScope & { teamId: string; containerId: string; disabled: boolean; target: string }>
  maintenance?: ComponentType<BotScope & { onActivated: () => void }>
  resourceDialog?: ComponentType<BotScope & { limits: Limits | null; open: boolean; onOpenChange: (open: boolean) => void; disabled: boolean; onSaved: (result: { requiresRecreate: boolean }) => void }>
  restoreCreateOptions?: (saved: Readonly<Record<string, unknown>>) => Record<string, unknown>
  createMetadata?: (attempt: Readonly<Record<string, unknown>>) => Record<string, unknown>
  useCreateOptions: (teamId: string, enabled: boolean, submitting: boolean) => {
    canSubmit: boolean
    fields: ReactNode
    options: Record<string, unknown>
  }
}

export function workspaceExtensions(): WorkspaceExtensions {
  return extensions.workspace
}
import type { QueryClient } from '@tanstack/react-query'
import type { PreferencesRepository, PreferencesScope } from './preferences/types'

export interface PendingLegacyDraft {
  readonly botId: string
  readonly sessionId: string | null
  readonly text: string
}

export interface UsePendingLegacyDraftOptions {
  readonly scope?: { readonly userId: string; readonly teamId: string }
}

export interface UpgradeWelcomeEntry {
  readonly blocked: boolean
  readonly searchStr: string
  readonly searchOpen: boolean
  readonly workspaceOpen: boolean
}

export interface UpgradeWelcomeState {
  readonly open: boolean
  readonly markSeen: () => void
  readonly dismiss: () => void
  readonly deferAnnouncements: boolean
}

// State a browser carried over from an earlier release of the same deployment.
// Editions without such a release keep the inert defaults.
export interface LegacyUpgrade {
  /** Captures legacy ownership before sign-in or team restoration replaces it. */
  readonly stage: () => void
  readonly matchesWorkspace: (scope: string) => boolean
  readonly migrateUserPreferences: (
    scope: Pick<PreferencesScope, 'edition' | 'userId'>,
    repo: PreferencesRepository,
  ) => void
  readonly migrateWorkspacePreferences: (scope: PreferencesScope, repo: PreferencesRepository) => void
  readonly migrateSidebarWidth: (targetKey: string, minWidth: number, maxWidth: number) => boolean
  readonly usePendingDraft: (
    botId: string,
    sessionId: string | null,
    options?: UsePendingLegacyDraftOptions,
  ) => PendingLegacyDraft | null
  readonly claimDraft: (
    draft: PendingLegacyDraft,
    expectedTeamId: string | undefined,
    restore: () => boolean,
  ) => void
  readonly resolveDraftBotId: (userId?: string) => string | null
  readonly useWelcome: (scope: string, entry: UpgradeWelcomeEntry) => UpgradeWelcomeState
}

export interface ErrorPresentation {
  readonly title: string
  readonly description: string
  readonly warning: boolean
  readonly hideFooter: boolean
  readonly rules: readonly { phrase: string; target: string }[]
  readonly actions: ReactNode
}

export interface ErrorPresentationOptions {
  code: string
  args?: Readonly<Record<string, unknown>>
  message: string
  m: Messages
  canManage: boolean
  openPlan?: () => void
  openProviders?: () => void
  invoke?: (target: string) => void
}
export interface DataEditionExtensions {
  readonly scope?: {
    readonly storageKey: string
    readonly queryKey: string
    readonly remember: (id: string) => void
    readonly interruptedByDifferentUser: () => boolean
    readonly unavailablePath: string
    readonly isProvisioning: (path: string, search: string) => boolean
  }
  readonly disallowedReturnPrefixes?: readonly string[]
  readonly gateSearchParams?: readonly string[]
  readonly scopeHeaders?: (scope: string) => Record<string, string>
  readonly logoutError?: (error: unknown, m: Messages) => string
  readonly account?: AccountAdapter
  readonly socketUrl?: (url: string) => Promise<string>
  readonly browserSessionEnded?: () => Promise<boolean>
  readonly errorTarget?: (code: string, m: Messages) => { target: string; inlinePhrase: string; actionLabel: string } | null
  readonly presentError?: (options: ErrorPresentationOptions) => ErrorPresentation | undefined
  readonly clearSession?: (preservePending: boolean) => void
  readonly exemptRedirect?: (path: string) => boolean
  readonly preserveReturn?: (path: string, url: URL) => boolean
  readonly workspace: WorkspaceExtensions
  readonly useSupportState: <T>(select: (state: SupportState) => T) => T
  readonly switchTitle?: (m: Messages) => string
  readonly switchLabel?: (m: Messages) => string
  readonly discardDraftLabel?: (m: Messages) => string
  readonly openSupport: (payload?: { subject?: string; body?: string; botId?: string }) => void
  readonly deferSwitch: (proceed: () => void) => boolean
  readonly cancelSwitch: () => void
  readonly legacyUpgrade: LegacyUpgrade
  /** Runs after Bot creation or deletion changes what a team has allocated. */
  readonly onWorkspaceResourcesChanged: (queryClient: QueryClient, teamId: string) => void
}

const noop = () => {}

const DEFAULT_EXTENSIONS: DataEditionExtensions = {
  workspace: { useCreateOptions: () => ({ canSubmit: true, fields: null, options: {} }) },
  useSupportState: select => select({ open: false, hasDraft: false, pendingSwitch: null }),
  openSupport: noop,
  deferSwitch: () => false,
  cancelSwitch: noop,
  legacyUpgrade: {
    stage: noop,
    matchesWorkspace: () => false,
    migrateUserPreferences: noop,
    migrateWorkspacePreferences: noop,
    migrateSidebarWidth: () => false,
    usePendingDraft: () => null,
    claimDraft: noop,
    resolveDraftBotId: () => null,
    useWelcome: (_scope, entry) => ({
      open: false,
      markSeen: noop,
      dismiss: noop,
      deferAnnouncements: entry.searchOpen,
    }),
  },
  onWorkspaceResourcesChanged: noop,
}

let extensions = DEFAULT_EXTENSIONS

// The active edition registers once while `@/editions` evaluates, before the
// first render. Readers must look the value up at call time, never cache it.
export function registerDataEditionExtensions(next: Partial<DataEditionExtensions>): void {
  extensions = { ...DEFAULT_EXTENSIONS, ...next }
}

export function legacyUpgrade(): LegacyUpgrade {
  return extensions.legacyUpgrade
}

export function usePendingLegacyDraft(
  botId: string,
  sessionId: string | null,
  options?: UsePendingLegacyDraftOptions,
): PendingLegacyDraft | null {
  return extensions.legacyUpgrade.usePendingDraft(botId, sessionId, options)
}

export function useUpgradeWelcome(scope: string, entry: UpgradeWelcomeEntry): UpgradeWelcomeState {
  return extensions.legacyUpgrade.useWelcome(scope, entry)
}

export function notifyWorkspaceResourcesChanged(queryClient: QueryClient, teamId: string): void {
  extensions.onWorkspaceResourcesChanged(queryClient, teamId)
}

interface SupportState {
  readonly open: boolean
  readonly hasDraft: boolean
  readonly pendingSwitch: { proceed: () => void } | null
}

export function useSupportState<T>(select: (state: SupportState) => T): T {
  return extensions.useSupportState(select)
}

export function supportActions() {
  return extensions
}
