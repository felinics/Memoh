export const OVERVIEW_TAB_ID = 'overview' as const
export const LAUNCHER_TAB_ID = 'launcher' as const

export interface OverviewRightPanelTab {
  readonly id: typeof OVERVIEW_TAB_ID
  readonly kind: 'overview'
}

export interface SessionRightPanelTab {
  readonly id: string
  readonly kind: 'session'
  readonly botId: string
  readonly sessionId: string
  readonly title?: string
  readonly channelType?: string
  readonly readOnly?: boolean
}

export interface FilesRightPanelTab {
  readonly id: string
  readonly kind: 'files'
  readonly botId: string
  readonly initialPath?: string
  readonly title?: string
}

export interface FileRightPanelTab {
  readonly id: string
  readonly kind: 'file'
  readonly botId: string
  readonly path: string
  readonly title?: string
}

export interface TerminalRightPanelTab {
  readonly id: string
  readonly kind: 'terminal'
  readonly botId: string
  readonly title?: string
}

export interface BrowserRightPanelTab {
  readonly id: string
  readonly kind: 'browser'
  readonly botId: string
  readonly url?: string
  readonly port?: number
  readonly path?: string
  readonly title?: string
}

export interface DesktopRightPanelTab {
  readonly id: string
  readonly kind: 'desktop'
  readonly botId: string
  readonly title?: string
}

export type DynamicRightPanelTab =
  | SessionRightPanelTab
  | FilesRightPanelTab
  | FileRightPanelTab
  | TerminalRightPanelTab
  | BrowserRightPanelTab
  | DesktopRightPanelTab

export type RightPanelTab =
  | OverviewRightPanelTab
  | DynamicRightPanelTab

export type RightPanelTabKind = RightPanelTab['kind']
export type DynamicRightPanelTabKind = DynamicRightPanelTab['kind']
export type RightPanelActiveTabId = typeof OVERVIEW_TAB_ID | typeof LAUNCHER_TAB_ID | (string & {})

export type RightPanelTabInput =
  | { readonly id?: typeof OVERVIEW_TAB_ID; readonly kind: 'overview' }
  | (Omit<SessionRightPanelTab, 'id'> & { readonly id?: string })
  | (Omit<FilesRightPanelTab, 'id'> & { readonly id?: string })
  | (Omit<FileRightPanelTab, 'id'> & { readonly id?: string })
  | (Omit<TerminalRightPanelTab, 'id'> & { readonly id?: string })
  | (Omit<BrowserRightPanelTab, 'id'> & { readonly id?: string })
  | (Omit<DesktopRightPanelTab, 'id'> & { readonly id?: string })

export const DEFAULT_OVERVIEW_TAB: OverviewRightPanelTab = {
  id: OVERVIEW_TAB_ID,
  kind: 'overview',
}

export const DEFAULT_PANEL_TABS: readonly RightPanelTab[] = [DEFAULT_OVERVIEW_TAB]

export function buildLayoutSessionKey(botId: string, sessionId?: string | null): string {
  return sessionId ? `${botId}:${sessionId}` : `draft:${botId}`
}

export function isDraftSessionKey(sessionKey: string): boolean {
  return sessionKey.startsWith('draft:')
}
