import {
  DEFAULT_PANEL_TABS,
  OVERVIEW_TAB_ID,
  type RightPanelActiveTabId,
  type RightPanelTabInput,
} from '@memohai/core/sidebar'
import { useLayoutStore } from '@/application/layout'
import { lazyPanel } from '@/embeds/lazy-panel'
import {
  RightPanelWorkspace,
  isBotSettingsPage,
  type BotSettingsTab,
  type RightPanelWorkspaceProps,
} from '@/modules/bots'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'

const BotCatalog = lazyPanel(async () => ({
  default: (await import('@/pages/settings/supermarket')).SupermarketSettingsPage,
}))

export interface RightPanelHostProps {
  readonly botId: string
  readonly sessionId?: string | null
  readonly sessionKey: string
  readonly teamId?: string
  readonly drawerState: RightPanelWorkspaceProps['drawerState']
  readonly onOpenSessionInMain?: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onBotDeleted?: (botId: string) => void
  readonly className?: string
}

export function RightPanelHost({
  botId,
  sessionId,
  sessionKey,
  teamId,
  drawerState,
  onOpenSessionInMain,
  onBotDeleted,
  className,
}: RightPanelHostProps) {
  const tabs = useLayoutStore(
    (state) => state.panelTabsBySession[sessionKey] ?? DEFAULT_PANEL_TABS,
  )
  const activeTabId = useLayoutStore(
    (state) => state.activePanelTabBySession[sessionKey] ?? OVERVIEW_TAB_ID,
  )
  const rawSubpage = useLayoutStore((state) => state.botSettingsSubpageByBot[botId] ?? null)
  const openPanelTab = useLayoutStore((state) => state.openPanelTab)
  const renamePanelFiles = useLayoutStore((state) => state.renamePanelFiles)
  const closePanelTab = useLayoutStore((state) => state.closePanelTab)
  const setActivePanelTab = useLayoutStore((state) => state.setActivePanelTab)
  const setBotSettingsSubpage = useLayoutStore((state) => state.setBotSettingsSubpage)

  const botSettingsTab: BotSettingsTab =
    rawSubpage && isBotSettingsPage(rawSubpage) ? rawSubpage : 'overview'

  return (
    <ScopedErrorBoundary resetKey={`${botId}:${sessionKey}:${activeTabId}:${botSettingsTab}`}>
      <RightPanelWorkspace
        Catalog={BotCatalog}
        botId={botId}
        teamId={teamId}
        sessionId={sessionId}
        tabs={tabs}
        activeTabId={activeTabId}
        onSelectTab={(nextTabId: RightPanelActiveTabId) => setActivePanelTab(sessionKey, nextTabId)}
        onOpenTab={(input: RightPanelTabInput) => openPanelTab(sessionKey, input)}
        onFileRenamed={renamePanelFiles}
        onCloseTab={(tabId: string) => closePanelTab(sessionKey, tabId)}
        botSettingsTab={botSettingsTab}
        drawerState={drawerState}
        onBotSettingsTabChange={(nextTab: BotSettingsTab) =>
          setBotSettingsSubpage(botId, nextTab === 'overview' ? null : nextTab)
        }
        onOpenSessionInMain={onOpenSessionInMain}
        onBotDeleted={onBotDeleted}
        className={className}
      />
    </ScopedErrorBoundary>
  )
}
