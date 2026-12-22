import type {
  BotGroup,
  PinnedSessionRef,
  SessionViewPrefs,
} from '@memohai/core/sidebar'
import type { EditionId } from '@memohai/core/host'
import type { ComposerSendKey, MermaidTheme } from './appearance-helpers'

export interface PreferencesScope {
  readonly edition: EditionId
  readonly userId: string
  readonly teamId: string
}

export type SidebarSectionId = 'pinned' | 'sessions'

export interface SidebarCollapseState {
  readonly collapsedSections: readonly SidebarSectionId[]
  readonly unassignedBotsCollapsed: boolean
  readonly collapsedSessionGroups: readonly string[]
}

export interface WorkspacePreferencesV1 {
  readonly version: 1
  readonly botGroups: {
    readonly groups: readonly BotGroup[]
    readonly looseBotOrder: readonly string[]
  }
  readonly sessions: {
    readonly pinned: readonly PinnedSessionRef[]
    readonly viewPrefs: SessionViewPrefs
  }
  readonly sidebar: SidebarCollapseState
}

export interface UserPreferencesV1 {
  readonly version: 1
  readonly composerSendKey?: ComposerSendKey
  readonly shikiThemeLight?: string
  readonly shikiThemeDark?: string
  readonly mermaidTheme?: MermaidTheme
  readonly uiFontFamily?: string
  readonly codeFontFamily?: string
  readonly showExamplesEntry?: boolean
  readonly systemNotificationsEnabled?: boolean
}

export interface PreferencesRepository {
  getWorkspacePreferences(scope: PreferencesScope): WorkspacePreferencesV1
  setWorkspacePreferences(
    scope: PreferencesScope,
    updater: (current: WorkspacePreferencesV1) => WorkspacePreferencesV1,
  ): WorkspacePreferencesV1
  subscribeWorkspacePreferences(
    scope: PreferencesScope,
    listener: () => void,
  ): () => void

  getUserPreferences(scope: Pick<PreferencesScope, 'edition' | 'userId'>): UserPreferencesV1
  setUserPreferences(
    scope: Pick<PreferencesScope, 'edition' | 'userId'>,
    updater: (current: UserPreferencesV1) => UserPreferencesV1,
  ): UserPreferencesV1
  subscribeUserPreferences(
    scope: Pick<PreferencesScope, 'edition' | 'userId'>,
    listener: () => void,
  ): () => void

  clearAll(): void
}
