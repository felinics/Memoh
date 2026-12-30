import { ChevronRight, Lock } from 'lucide-react'
import { Suspense, useEffect, useLayoutEffect, useRef, useState, type ComponentType, type ReactNode } from 'react'
import {
  GroupedCard,
  Badge,
  BorderlessFields,
  Button,
  CompositorSpring,
  EmptyState,
  PAGE_SPRING,
  ScrollArea,
  Spinner,
  cn,
  prefersReducedMotion,
  useIsMobileViewport,
  useMobileSheetDismiss,
  useTargetGate,
  useTargetPendingBarrier,
  useUiTarget,
} from '@memohai/ui'
import {
  apiErrorStatus,
  toBotSummary,
  useBotQuery,
  useContainerQuery,
  useServerCapabilitiesQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { BotOverviewView, BotProfileHeader, type BotOverviewViewProps } from '../overview'
import { AccessSettingsPanel } from './AccessSettingsPanel'
import { AdvancedSettingsPanel } from './AdvancedSettingsPanel'
import { AgentsSettingsPanel } from './AgentsSettingsPanel'
import { AppsConnectorsSettingsPanel } from './AppsConnectorsSettingsPanel'
import { SectionIcon } from './BotSectionNav'
import { BotSettingsDialog } from './BotSettingsDialog'
import { ChannelsSettingsPanel } from './ChannelsSettingsPanel'
import { ContainerWorkdirsSettingsPanel } from './ContainerWorkdirsSettingsPanel'
import { getBotSettingsSectionLabel } from './labels'
import { McpSettingsPanel } from './McpSettingsPanel'
import { MemorySettingsPanel } from './MemorySettingsPanel'
import { ModelPromptSettingsPanel } from './ModelPromptSettingsPanel'
import { SchedulesHooksSettingsPanel } from './SchedulesHooksSettingsPanel'
import { SkillsSettingsPanel } from './SkillsSettingsPanel'
import {
  BOT_SETTINGS_GROUPS,
  canManageBotPermissions,
  filterBotSettingsSections,
  resolveBotWorkspaceBackend,
  type BotSettingsSectionId,
  type BotSettingsTab,
} from './types'

interface CatalogApp {
  registryId: string
  appId: string
}

export interface BotSettingsViewProps {
  readonly Catalog: ComponentType<{
    botId: string
    skillsOnly: boolean
    initialApp?: CatalogApp
    onBack: () => void
  }>
  readonly tools: BotOverviewViewProps['tools']
  readonly active: boolean
  readonly dialogOnly?: boolean
  readonly botId: string
  readonly teamId?: string
  readonly appAttentionCount?: number
  readonly activeTab?: BotSettingsTab
  readonly defaultTab?: BotSettingsTab
  readonly onTabChange?: (tab: BotSettingsTab) => void
  readonly desktopPreview?: (running: boolean | undefined) => ReactNode
  readonly onOpenDesktop?: () => void
  readonly onOpenSessionInMain?: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onOpenChannelSession?: (platform: string, sessionId: string, title?: string) => void
  readonly onBotDeleted?: (botId: string) => void
  readonly className?: string
}

// The workspace keeps live tabs mounted across drawer closes. Only retain
// settings once this bot's own overview or dialog has actually opened.
export function BotSettingsView(props: BotSettingsViewProps) {
  // Warm team capabilities for child panels even before opening this bot.
  useServerCapabilitiesQuery({ teamId: props.teamId })
  const [opened, setOpened] = useState(props.active)
  if (props.active && !opened) setOpened(true)
  return opened ? <BotSettingsContent {...props} /> : null
}

function BotSettingsContent({
  active,
  dialogOnly,
  Catalog,
  tools,
  botId,
  teamId,
  activeTab: controlledTab,
  appAttentionCount = 0,
  defaultTab = 'overview',
  onTabChange,
  desktopPreview,
  onOpenDesktop,
  onOpenChannelSession,
  onOpenSessionInMain,
  onBotDeleted,
  className,
}: BotSettingsViewProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const dismissSheet = useMobileSheetDismiss()
  const viewportRef = useRef<HTMLDivElement>(null)
  const mobileStageRef = useRef<HTMLDivElement>(null)
  const mobileSpringRef = useRef<CompositorSpring | null>(null)
  const mobileSlideDirRef = useRef(28)
  const mobileSlideSeqRef = useRef(0)
  const prevMobileTabRef = useRef<{ readonly botId: string; readonly tab: BotSettingsTab } | null>(null)
  const [uncontrolledTab, setUncontrolledTab] = useState<BotSettingsTab>(defaultTab)
  const activePage = controlledTab ?? uncontrolledTab
  // Keep the parent panel mounted while navigating to a detail page.
  const activeTab = activePage === 'memory.advanced' ? 'memory' : activePage

  const panelTab = isMobile ? activeTab : 'overview'

  useLayoutEffect(() => {
    if (viewportRef.current) viewportRef.current.scrollTop = 0
  }, [panelTab, botId])

  useEffect(() => {
    return () => {
      mobileSpringRef.current?.cancelAnims()
      mobileSpringRef.current = null
      prevMobileTabRef.current = null
    }
  }, [])

  useLayoutEffect(() => {
    const el = mobileStageRef.current
    if (!isMobile || !el) {
      mobileSpringRef.current?.cancelAnims()
      if (el) {
        el.style.transform = ''
        el.style.opacity = ''
      }
      prevMobileTabRef.current = { botId, tab: activeTab }
      return
    }

    const prev = prevMobileTabRef.current
    prevMobileTabRef.current = { botId, tab: activeTab }

    if (!prev || prev.botId !== botId || prev.tab === activeTab || prefersReducedMotion()) {
      mobileSpringRef.current?.cancelAnims()
      el.style.transform = ''
      el.style.opacity = ''
      return
    }

    const isPop = prev.tab !== 'overview' && activeTab === 'overview'
    const slideOffsetPercent = isPop ? -24 : 28
    mobileSlideDirRef.current = slideOffsetPercent

    let spring = mobileSpringRef.current
    if (!spring) {
      spring = new CompositorSpring(1, () => [
        {
          el: mobileStageRef.current,
          prop: 'transform',
          format: (p) => `translate3d(${(p * mobileSlideDirRef.current).toFixed(3)}%, 0, 0)`,
        },
        {
          el: mobileStageRef.current,
          prop: 'opacity',
          format: (p) => `${Math.max(0, Math.min(1, 1 - p)).toFixed(3)}`,
        },
      ])
      mobileSpringRef.current = spring
    }

    const seq = ++mobileSlideSeqRef.current
    const width = Math.max(1, el.clientWidth || (typeof window !== 'undefined' ? window.innerWidth : 375))
    const velocity = (isPop ? 400 : -400) / width
    spring.setImmediate(1)
    spring.springTo(0, velocity, {
      ...PAGE_SPRING,
      onRest: () => {
        if (mobileSlideSeqRef.current !== seq) return
        if (mobileStageRef.current) {
          mobileStageRef.current.style.transform = ''
          mobileStageRef.current.style.opacity = ''
        }
      },
    })
  }, [activeTab, botId, isMobile])

  const botQuery = useBotQuery(botId, { teamId })

  const bot = botQuery.data
  const canManageBot = bot ? canManageBotPermissions(bot.current_user_permissions) : false
  const containerQuery = useContainerQuery(botId, {
    teamId,
    enabled: Boolean(bot) && canManageBot,
  })
  const workspaceBackend = resolveBotWorkspaceBackend(containerQuery.data?.workspace_backend)
  const visibleSections = filterBotSettingsSections({ canManageBot, workspaceBackend })
  const groupedSections = BOT_SETTINGS_GROUPS.map(({ id }) => ({
    id,
    sections: visibleSections.filter((section) => section.group === id),
  })).filter((entry) => entry.sections.length > 0)

  const botError = botQuery.isError ? botQuery.error : undefined
  const isBotMissing = !bot && apiErrorStatus(botError) === 404
  const isBotLoadFailed = !bot && Boolean(botError) && !isBotMissing

  // With the drawer closed there is no profile header to display a failed load.
  useEffect(() => {
    if (!dialogOnly || bot || !botError) return
    onTabChange?.('overview')
    toastApiError(botError)
  }, [dialogOnly, bot, botError, onTabChange])

  const sectionTargetKey = activePage === 'overview' ? 'bot' : `bot.${activePage}`
  const isSectionForbidden = !botQuery.isLoading && !canManageBot && activeTab !== 'overview'
  useTargetPendingBarrier(botQuery.isLoading, 'bot')
  useTargetGate(isSectionForbidden ? sectionTargetKey : undefined, 'forbidden', {
    absolute: true,
  })
  const { ref: rootTargetRef, targetProps: rootTargetProps } = useUiTarget<HTMLDivElement>(
    isBotMissing || isBotLoadFailed || (isMobile && isSectionForbidden)
      ? undefined
      : panelTab === 'overview' ? 'bot' : sectionTargetKey,
    { absolute: true },
  )

  function handleTabChange(nextTab: BotSettingsTab) {
    if (!canManageBot && nextTab !== 'overview') {
      return
    }
    if (controlledTab === undefined) {
      setUncontrolledTab(nextTab)
    }
    onTabChange?.(nextTab)
  }

  function handleNavigateSettings(section: BotSettingsSectionId) {
    handleTabChange(section)
  }

  function renderSection(tab: BotSettingsTab) {
    return <BorderlessFields value={tab !== 'overview'}>{renderBody(tab)}</BorderlessFields>
  }

  function renderBody(tab: BotSettingsTab) {
    if (isBotMissing || isBotLoadFailed) {
      return null
    }

    if (!canManageBot && tab !== 'overview') {
      return (
        <EmptyState
          bordered
          size="sm"
          icon={<Lock size={18} strokeWidth={1.65} aria-hidden="true" />}
          title={m.bots_tabs_settings()}
          description={m.errors_http_forbidden()}
          action={
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => handleTabChange('overview')}
            >
              {m.bots_tabs_overview()}
            </Button>
          }
        />
      )
    }

    switch (tab) {
      case 'overview':
        return (
          <BotOverviewView
            active={active}
            botId={botId}
            teamId={teamId}
            onNavigateSettings={handleNavigateSettings}
            tools={tools}
            desktopPreview={desktopPreview}
            onOpenDesktop={onOpenDesktop}
            onOpenChannelSession={onOpenChannelSession}
          />
        )
      case 'model':
        return <ModelPromptSettingsPanel botId={botId} teamId={teamId} />
      case 'channels':
        return (
          <ChannelsSettingsPanel
            botId={botId}
            teamId={teamId}
            onNavigateSettings={handleNavigateSettings}
          />
        )
      case 'mcp':
        return <McpSettingsPanel botId={botId} teamId={teamId} />
      case 'agents':
        return (
          <AgentsSettingsPanel
            botId={botId}
            teamId={teamId}
            onNavigateSettings={handleNavigateSettings}
          />
        )
      case 'apps':
      case 'skills':
        return (
          <BotExtensions
            key={`${botId}:${tab}`}
            Catalog={Catalog}
            section={tab}
            botId={botId}
            teamId={teamId}
            onNavigateSettings={handleNavigateSettings}
            onCloseSettings={() => {
              handleTabChange('overview')
              if (isMobile) dismissSheet?.()
            }}
          />
        )
      case 'memory':
      case 'memory.advanced':
        return (
          <MemorySettingsPanel
            botId={botId}
            teamId={teamId}
            advanced={tab === 'memory.advanced'}
            onAdvancedChange={(open) => handleTabChange(open ? 'memory.advanced' : 'memory')}
          />
        )
      case 'container':
        return (
          <ContainerWorkdirsSettingsPanel
            botId={botId}
            teamId={teamId}
            workspaceBackend={workspaceBackend}
          />
        )
      case 'access':
        return <AccessSettingsPanel botId={botId} teamId={teamId} />
      case 'schedules':
        return (
          <SchedulesHooksSettingsPanel
            onOpenSession={onOpenSessionInMain && ((sessionId, scheduleId) => {
              handleTabChange('overview')
              onOpenSessionInMain(botId, sessionId, scheduleId)
            })}
            botId={botId}
            teamId={teamId}
            workspaceBackend={workspaceBackend}
            onNavigateSettings={handleNavigateSettings}
          />
        )
      case 'advanced':
        return (
          <AdvancedSettingsPanel
            botId={botId}
            teamId={teamId}
            workspaceBackend={workspaceBackend}
            onBotDeleted={onBotDeleted}
          />
        )
    }
  }

  const dialog = !isMobile && bot && (
    <BotSettingsDialog
      bot={toBotSummary(bot)}
      groups={groupedSections}
      appAttentionCount={appAttentionCount}
      page={activePage === 'overview' ? null : activePage}
      onSelect={handleNavigateSettings}
      onClose={() => handleTabChange('overview')}
      renderSection={renderSection}
    />
  )
  if (dialogOnly) return dialog

  const detail = panelTab !== 'overview' && !isBotMissing && !isBotLoadFailed

  return (
    <div className={cn('flex h-full min-h-0 flex-col bg-page text-ink', className)}>
      <ScrollArea
        viewportRef={viewportRef}
        className="relative min-h-0 flex-1"
        viewportClassName={cn(
          'px-4 pb-7',
          !detail && 'pt-4',
          isMobile && 'px-4 pt-3 pb-[calc(var(--safe-bottom)+28px)]',
        )}
        targetScrollContainer
      >
        <div
          ref={mobileStageRef}
          className={cn(
            '@container/pane mx-auto w-full max-w-[540px]',
            isMobile && 'will-change-[transform,opacity]',
          )}
        >
          {!detail && (
            <BotProfileHeader
              key={`${teamId ?? ''}:${botId}`}
              botId={botId}
              bot={bot}
              teamId={teamId}
              canManage={canManageBot}
              botError={botError}
              botLoading={botQuery.isPending}
              onRetryBot={() => {
                void botQuery.refetch()
              }}
            />
          )}
          <div
            ref={rootTargetRef}
            {...rootTargetProps}
            key={`${teamId ?? ''}:${botId}:${panelTab}`}
            className={cn(
              'rounded-card',
              !isMobile && 'ui-fade-in',
              !detail && 'mt-5',
              isMobile && detail && 'mt-1',
            )}
          >
            {renderSection(isMobile ? activePage : 'overview')}
            {isMobile &&
              panelTab === 'overview' &&
              !isBotMissing &&
              !isBotLoadFailed &&
              canManageBot &&
              groupedSections.length > 0 && (
                <div className="mt-6 space-y-4">
                  <h3 className="mb-2 px-3.5 text-[12.5px] font-medium text-ink-3">{m.bots_tabs_settings()}</h3>
                  {groupedSections.map(({ id, sections }) => (
                    <GroupedCard
                      key={id}
                      mobile
                      dividerInset="50px 1rem"
                    >
                      {sections.map((section) => (
                        <button
                          key={section.id}
                          type="button"
                          data-settings-destination={section.id}
                          onClick={() => handleTabChange(section.id)}
                          className="relative flex min-h-[52px] w-full items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none"
                        >
                          <span className="shrink-0 text-ink-2">
                            <SectionIcon id={section.id} size={20} />
                          </span>
                          <span className="min-w-0 flex-1 truncate">
                            {getBotSettingsSectionLabel(section.id, m)}
                          </span>
                          {section.id === 'apps' && appAttentionCount > 0 && (
                            <Badge variant="danger" size="xs" className="shrink-0 tabular-nums">
                              {appAttentionCount}
                            </Badge>
                          )}
                          <ChevronRight
                            size={14}
                            strokeWidth={1.75}
                            className="shrink-0 text-ink-3"
                            aria-hidden="true"
                          />
                        </button>
                      ))}
                    </GroupedCard>
                  ))}
                </div>
              )}
          </div>
        </div>
      </ScrollArea>
      {dialog}
    </div>
  )
}

function BotExtensions({
  Catalog, section, botId, teamId, onNavigateSettings, onCloseSettings,
}: Pick<BotSettingsViewProps, 'Catalog' | 'botId' | 'teamId'> & {
  section: 'apps' | 'skills'
  onNavigateSettings: (section: BotSettingsSectionId) => void
  onCloseSettings: () => void
}) {
  const [catalog, setCatalog] = useState<{ app?: CatalogApp } | null>(null)
  if (catalog) {
    return (
      <Suspense fallback={<div className="grid place-items-center py-10"><Spinner /></div>}>
        <Catalog
          botId={botId}
          skillsOnly={section === 'skills'}
          initialApp={catalog.app}
          onBack={() => setCatalog(null)}
        />
      </Suspense>
    )
  }
  const props = { botId, teamId, onNavigateSettings }
  return section === 'skills' ? (
    <SkillsSettingsPanel {...props} onBrowse={() => setCatalog({})} />
  ) : (
    <AppsConnectorsSettingsPanel
      {...props}
      onBrowse={(app) => setCatalog({ app })}
      onCloseSettings={onCloseSettings}
    />
  )
}
