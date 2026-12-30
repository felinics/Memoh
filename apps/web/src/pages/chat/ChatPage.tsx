import { legacyUpgrade } from '@/data/edition-extensions'
import { useRouter, useRouterState, type HistoryState } from '@tanstack/react-router'
import { Button, TargetScope, TopOverlayHeader } from '@memohai/ui'
import { lazy, Suspense, useLayoutEffect, useState, type ReactNode } from 'react'
import {
  apiErrorStatus,
  canUseBotList,
  readDraftBot,
  rememberDraftBot,
  toBotSummaries,
  useBotsQuery,
  useCurrentTeamId,
  useCurrentUserQuery,
  supportActions,
  useSessionQuery,
  useSessionsQuery,
  workspaceSessionKey,
  type BotSummary,
  type SessionRecord,
} from '@/data'
import { activeEdition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { canManageBotPermissions, ScheduleRunLink, type BotSettingsSectionId } from '@/modules/bots'
import { ChatStage, useSessionViewing, type ReportIssuePayload, type SessionPromotedEvent } from '@/modules/chat'
import { canSelectMain } from '@/modules/chat/session/useMainSession'
import { ConnectorInstallContext, type ConnectorSelection } from '@/modules/chat/composer-ui/ConnectorMenu'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import {
  buildSessionPath,
  findBotByRouteHandle,
  normalizeLocationHash,
  normalizeRouteHandle,
  openSettingsOverlay,
} from '@/shared/routing'
import { useTargetOrchestrator } from '@/shared/targets'

declare module '@tanstack/react-router' {
  interface HistoryState {
    // Bare Bot and draft routes have no session in their URL. Bind the
    // resolved selection to this visit, scoped to the authenticated workspace.
    chatSelection?: { scope: string; botId: string; sessionId: string | null }
  }
}

// A scoped retry must get a new loader if the first chunk request failed.
function ConnectorDialog(props: { selection: ConnectorSelection; botId: string; onClose: () => void }) {
  const [Install] = useState(() => lazy(() => import('./ChatConnectorInstall')))
  return (
    <Suspense fallback={null}>
      <Install {...props} />
    </Suspense>
  )
}

function isChannelSession(session: SessionRecord): boolean {
  const channel = (session.channel_type ?? '').trim().toLowerCase()
  return Boolean(channel && channel !== 'web' && channel !== 'local')
}

function isSubagentSession(session: SessionRecord): boolean {
  return (
    Boolean(session.parent_session_id?.trim())
    || (session.type ?? '').trim().toLowerCase() === 'subagent'
  )
}

function isScheduleSession(session: SessionRecord): boolean {
  return (session.type ?? '').trim().toLowerCase() === 'schedule'
}

export function isReadOnlySession(session: SessionRecord | null | undefined): boolean {
  if (!session) return false
  return isChannelSession(session) || isSubagentSession(session)
}

export interface ChatPageProps {
  readonly routeHandle: string
  readonly routeSessionId: string
  readonly initialDraftBotId?: string | null
  readonly teamId?: string
  readonly reserveLeadingNav?: boolean
  readonly reserveTrailingNav?: boolean
  readonly headerLeading?: ReactNode
  readonly headerTrailing?: ReactNode
  readonly onOpenFile?: (path: string, botId: string, source?: 'markdown') => void
  readonly onOpenBrowserPreview?: (url: string) => void
  readonly onOpenBotSettings?: (botId: string, section?: BotSettingsSectionId) => void
  readonly onOpenSubSession?: (botId: string, sessionId: string) => void
  readonly onRequestCreateBot?: () => void
}

export function ChatPage({
  routeHandle,
  routeSessionId,
  initialDraftBotId,
  teamId,
  reserveLeadingNav = false,
  reserveTrailingNav = false,
  headerLeading,
  headerTrailing,
  onOpenFile,
  onOpenBrowserPreview,
  onOpenBotSettings,
  onOpenSubSession,
  onRequestCreateBot,
}: ChatPageProps) {
  const m = useMessages()
  const router = useRouter()
  // A guide can be opened over another Bot's chat. In that history entry
  // prefer the explicit draft selection in this workspace over the old view.
  const openSelectedDraft = useRouterState({
    select: ({ location: { state } }) => 'openSelectedDraft' in state && state.openSelectedDraft === true,
  })
  const targetOrchestrator = useTargetOrchestrator()
  const botsQuery = useBotsQuery({ teamId, verifyOnFocus: true })
  const hasSupportSlot = Boolean(activeEdition.slots.supportDialog)
  const destination = activeEdition.planDestination
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId
  const currentUserQuery = useCurrentUserQuery({ enabled: false })
  const canManagePlan = activeEdition.usePlanAccess(effectiveTeamId)

  function handleReportIssue(payload: ReportIssuePayload) {
    supportActions().openSupport(payload)
  }

  function handleOpenPlan() {
    if (!destination) return
    if (targetOrchestrator) {
      targetOrchestrator.invokeTarget({ target: destination.target })
      return
    }
    openSettingsOverlay(router, destination.section)
  }

  function handleOpenProviders() {
    if (targetOrchestrator) {
      targetOrchestrator.invokeTarget({ target: 'settings.providers' })
      return
    }
    openSettingsOverlay(router, 'providers')
  }
  const rosterReady = canUseBotList(botsQuery)
  const rawBots = rosterReady ? botsQuery.data?.items ?? [] : []
  const bots: readonly BotSummary[] = toBotSummaries(rawBots)

  const normalizedHandle = normalizeRouteHandle(routeHandle)
  const normalizedRouteSessionId = routeSessionId.trim() || null
  const isRootDraftRoute = !normalizedHandle && !normalizedRouteSessionId

  const scope = workspaceSessionKey(currentUserQuery.data?.id, effectiveTeamId)
  const saved = useRouterState({ select: ({ location }) => location.state.chatSelection })
  const selection = scope && saved?.scope === scope ? saved : null

  // A committed choice replaces the picker so Back returns to the prior
  // chat. No intermediate back() can race the navigation to the new chat.
  function chooseChat(path: string, state?: HistoryState) {
    if (router.history.location.state.mobileLayer?.kind === 'chat-switcher') router.history.replace(path, state)
    else router.history.push(path, state)
  }

  function setSelectedDraftBotId(botId: string, replace = false) {
    if (botId === activeBotId && isRootDraftRoute) return
    rememberDraftBot(scope, botId)
    const state = { chatSelection: { scope, botId, sessionId: null } }
    if (replace) router.history.replace('/', state)
    else chooseChat('/', state)
  }

  let activeBot: BotSummary | null = null
  if (isRootDraftRoute) {
    const preferredId = selection?.botId ?? (openSelectedDraft ? null : initialDraftBotId)
      ?? readDraftBot(scope)
      ?? legacyUpgrade().resolveDraftBotId(currentUserQuery.data?.id)
    activeBot =
      (preferredId ? bots.find((bot) => bot.id === preferredId) : null)
      ?? bots[0]
      ?? null
  } else {
    activeBot = findBotByRouteHandle(bots, normalizedHandle)
  }

  const activeBotId = activeBot?.id ?? null
  const activeBotHandle = activeBot
    ? (activeBot.handle?.trim() || activeBot.name.trim() || activeBot.id)
    : undefined
  const rawActiveBot = activeBotId
    ? rawBots.find((item) => item.id?.trim() === activeBotId)
    : undefined
  const canManageBot = canManageBotPermissions(rawActiveBot?.current_user_permissions)
  const [connector, setConnector] = useState<(ConnectorSelection & { scopeKey: string }) | null>(null)
  const connectorScope = JSON.stringify([scope, activeBotId, normalizedRouteSessionId])
  if (connector && (!canManageBot || connector.scopeKey !== connectorScope)) setConnector(null)

  // A bare bot URL always belongs to this user's main conversation. Older
  // clients stored the last active chat in history state, even on this URL.
  const isMainRoute = !isRootDraftRoute && !normalizedRouteSessionId
  const botSessionsQuery = useSessionsQuery(activeBotId ?? '', undefined, {
    enabled: Boolean(isMainRoute && activeBotId),
    verifyOnOpen: isMainRoute,
    teamId,
  })
  // The activity feed can publish the new main session before the sender
  // accepts it. Keep this visit's optimistic transcript until promotion
  // changes the route or a failed send releases the draft.
  const entry = useRouterState({ select: ({ location }) => location.state.__TSR_key })
  const mainVisit = isMainRoute ? JSON.stringify([scope, activeBotId, entry]) : null
  const [pendingMainVisit, setPendingMainVisit] = useState<string | null>(null)
  if (pendingMainVisit && pendingMainVisit !== mainVisit) setPendingMainVisit(null)
  const mainSessionId = isMainRoute && pendingMainVisit !== mainVisit
    ? botSessionsQuery.data?.main_session_id?.trim() || null
    : null
  const effectiveSessionId = normalizedRouteSessionId ?? mainSessionId
  const listedMain = mainSessionId
    ? botSessionsQuery.data?.items?.find((session) => session.id === mainSessionId)
    : undefined
  const isDraft = !effectiveSessionId
  const sessionDetailQuery = useSessionQuery(activeBotId ?? '', effectiveSessionId ?? '', {
    enabled: Boolean(activeBotId && effectiveSessionId && !listedMain),
    verifyOnOpen: Boolean(normalizedRouteSessionId),
    teamId,
  })
  // Keep the live transport attached while looking up the session the
  // server just created for this draft. This handoff lives only in the
  // originating page and ends at the first lookup result or navigation.
  const [promotion, setPromotion] = useState<{
    from: string | undefined
    scope: string
    botId: string
    sessionId: string
  } | null>(null)
  const scheduleId = useRouterState({
    select: ({ location }) => new URLSearchParams(location.searchStr).get('schedule') ?? '',
  })
  const noticeRequested = useRouterState({
    select: ({ location }) => new URLSearchParams(location.searchStr).get('notice') === '1',
  })
  function consumeNotice() {
    // Router searchStr can serialize repeated keys into a single array.
    // Consume just this flag on the still-current browser history entry.
    const location = router.history.location
    if (entry !== location.state.__TSR_key) return
    const params = new URLSearchParams(location.search)
    if (!params.has('notice')) return
    params.delete('notice')
    const remaining = params.toString()
    router.history.replace(location.pathname + (remaining ? '?' + remaining : '') + normalizeLocationHash(location.hash), location.state)
  }

  const openingCreatedSession = Boolean(promotion && promotion.scope === scope
    && promotion.botId === activeBotId && promotion.sessionId === normalizedRouteSessionId
    && !sessionDetailQuery.isFetchedAfterMount
    // REST-created sessions have already been read back by the sender.
    // Keep its transport until this route gets its own first response.
    && (sessionDetailQuery.isPending || (sessionDetailQuery.isSuccess
      && sessionDetailQuery.data?.id === promotion.sessionId
      && sessionDetailQuery.data.bot_id === promotion.botId)))
  if (promotion && promotion.from !== entry && !openingCreatedSession) setPromotion(null)

  // A direct link or a cached session still needs a fresh access check.
  const checkingSession = Boolean(activeBotId && normalizedRouteSessionId
    && !openingCreatedSession && !sessionDetailQuery.isError
    && (sessionDetailQuery.isPending || !sessionDetailQuery.isFetchedAfterMount))
  const wrongSession = Boolean(activeBotId && normalizedRouteSessionId
    && sessionDetailQuery.isSuccess
    && (sessionDetailQuery.data?.id !== effectiveSessionId || sessionDetailQuery.data.bot_id !== activeBotId))
  const sessionBlocked = checkingSession || wrongSession || sessionDetailQuery.isError
  const resolvedSession = listedMain ?? sessionDetailQuery.data ?? null
  const readOnly = isReadOnlySession(resolvedSession)

  useSessionViewing(
    scope,
    effectiveTeamId,
    activeBotId ?? '',
    isDraft || sessionBlocked || openingCreatedSession ? '' : effectiveSessionId ?? '',
    botSessionsQuery.data?.items?.find((item) => item.id === effectiveSessionId),
  )

  function resolveBotHandle(botId: string): string {
    const matched = bots.find((item) => item.id === botId)
    return matched?.handle?.trim() || matched?.name?.trim() || matched?.id || botId
  }

  function handleSelectBot(botId: string) {
    if (isRootDraftRoute) {
      // Changing the recipient edits this draft. Back should return to the
      // previous chat, not an empty copy of the same welcome page.
      setSelectedDraftBotId(botId, true)
      return
    }
    const handle = resolveBotHandle(botId)
    chooseChat(buildSessionPath(handle))
  }

  function handleSelectSession(nextSessionId: string) {
    if (!activeBotId || nextSessionId === effectiveSessionId) return
    chooseChat(buildSessionPath(resolveBotHandle(activeBotId), nextSessionId))
  }

  function handleSessionPromoted(event: SessionPromotedEvent) {
    const { location } = router.history
    if (location.state.__TSR_key !== entry) return
    if (scope && event.botId === activeBotId && event.invocationId) {
      setPromotion({ from: entry, scope, botId: event.botId, sessionId: event.sessionId })
    }
    const handle = resolveBotHandle(event.botId)
    router.history.replace(buildSessionPath(handle, event.sessionId) + location.search + location.hash, {
      ...location.state,
      chatOrigin: location.state.chatOrigin ?? location.state.__TSR_key,
      chatSelection: { scope, botId: event.botId, sessionId: event.sessionId },
    })
  }

  function handleSessionForked(botId: string, forkedSessionId: string) {
    const handle = resolveBotHandle(botId)
    router.history.push(buildSessionPath(handle, forkedSessionId))
  }

  function handleNewSession() {
    if (activeBotId) {
      setSelectedDraftBotId(activeBotId)
      return
    }
    router.history.push('/')
  }

  function handleReturnFromReadOnly() {
    if (!activeBotId) {
      router.history.push('/')
      return
    }
    router.history.push(buildSessionPath(resolveBotHandle(activeBotId)))
  }

  const isResolvingBots = !rosterReady && !botsQuery.isError
  const isResolvingBotLanding = isResolvingBots || Boolean(isMainRoute && activeBotId
    && (botSessionsQuery.isPending || (mainSessionId && !listedMain && sessionDetailQuery.isPending)))
  const mainLookupFailed = isMainRoute && botSessionsQuery.isError && !botSessionsQuery.data

  // A pending destination can still redirect. Only bind a committed chat,
  // including its workspace when the URL already names a session.
  const visit = useRouterState({ select: ({ resolvedLocation }) => resolvedLocation?.state.__TSR_key })
  const needsBotContext = targetOrchestrator?.needsBotContext
  useLayoutEffect(() => {
    if (!scope || !activeBotId || isResolvingBotLanding || mainLookupFailed) return
    const { location } = router.history
    if (!visit || location.state.__TSR_key !== visit) return
    // A public catalog cannot name a user's Bot. Bind an unscoped Bot
    // destination to the same selection as the welcome composer.
    if (location.pathname === '/' && activeBotHandle && needsBotContext) {
      router.history.replace(buildSessionPath(activeBotHandle) + location.search + location.hash, location.state)
      return
    }
    if (selection?.botId === activeBotId && selection.sessionId === effectiveSessionId) return
    router.history.replace(location.href, {
      ...location.state,
      chatSelection: { scope, botId: activeBotId, sessionId: effectiveSessionId },
    })
  }, [activeBotId, activeBotHandle, effectiveSessionId, isResolvingBotLanding, mainLookupFailed, router, scope, selection, visit, needsBotContext])

  if (isResolvingBotLanding || checkingSession) {
    return (
      <TargetScope prefix="chat">
        <main className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page">
          <TopOverlayHeader
            leading={headerLeading}
            trailing={headerTrailing}
            reserveLeadingNav={reserveLeadingNav}
            reserveTrailingNav={reserveTrailingNav}
          />
          <div className="flex flex-1 items-center justify-center" aria-busy="true">
            <div className="h-5 w-32 animate-pulse rounded-lg bg-surface" />
          </div>
        </main>
      </TargetScope>
    )
  }

  const botsFailedOnEmpty = botsQuery.isError && bots.length === 0
  if ((!isRootDraftRoute && !activeBot) || (isRootDraftRoute && botsFailedOnEmpty)) {
    const botsFailed = botsFailedOnEmpty
    const botsErrorView = botsFailed
      ? formatLocalizedApiError(botsQuery.error, m.common_requestFailed(), { m })
      : null
    return (
      <TargetScope prefix="chat">
        <main className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page">
          <TopOverlayHeader
            leading={headerLeading}
            trailing={headerTrailing}
            reserveLeadingNav={reserveLeadingNav}
            reserveTrailingNav={reserveTrailingNav}
          />
          <div className="flex flex-1 flex-col items-center justify-center px-6 pb-16 text-center">
            <div className="flex max-w-[420px] flex-col items-center gap-2.5">
              <h1 className="text-[18px] font-medium text-ink">
                {botsFailed ? botsErrorView?.message : m.bots_notFound()}
              </h1>
              {!botsFailed && (
                <p className="text-[13.5px] leading-relaxed text-ink-3">
                  {m.bots_notFoundDescription()}
                </p>
              )}
              {botsFailed && <ErrorCorrelation error={botsQuery.error} compact />}
              <div className="mt-2 flex flex-wrap items-center justify-center gap-2">
                {botsFailed && (
                  <Button
                    variant={isRootDraftRoute ? 'primary' : 'secondary'}
                    size="sm"
                    onClick={() => {
                      void botsQuery.refetch()
                    }}
                  >
                    {m.common_retry()}
                  </Button>
                )}
                {!isRootDraftRoute && (
                  <Button
                    variant="primary"
                    size="sm"
                    onClick={() => {
                      router.history.push('/')
                    }}
                  >
                    {m.desktopNotFound_backHome()}
                  </Button>
                )}
              </div>
            </div>
          </div>
        </main>
      </TargetScope>
    )
  }

  const isSessionLoadError = mainLookupFailed || Boolean(
    activeBotId && effectiveSessionId && !listedMain && sessionBlocked,
  )
  if (isSessionLoadError) {
    const failedQuery = mainLookupFailed ? botSessionsQuery : sessionDetailQuery
    const status = apiErrorStatus(failedQuery.error)
    const fallback =
      status === 404 ? m.errors_session_not_found() : m.chat_sessionsLoadFailed()
    const message = wrongSession
      ? m.errors_session_not_found()
      : formatLocalizedApiError(failedQuery.error, fallback, { m }).message
    return (
      <TargetScope prefix="chat">
        <main className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page">
          <TopOverlayHeader
            leading={headerLeading}
            trailing={headerTrailing}
            reserveLeadingNav={reserveLeadingNav}
            reserveTrailingNav={reserveTrailingNav}
          />
          <div className="flex flex-1 flex-col items-center justify-center px-6 pb-16 text-center">
            <div className="flex max-w-[420px] flex-col items-center gap-2.5">
              <h1 className="text-[17px] font-medium text-ink">{message}</h1>
              <ErrorCorrelation error={failedQuery.error} compact />
              <div className="mt-2 flex flex-wrap items-center justify-center gap-2">
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => {
                    void failedQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  onClick={() => {
                    if (activeBotId) {
                      router.history.push(buildSessionPath(resolveBotHandle(activeBotId)))
                    } else {
                      router.history.push('/')
                    }
                  }}
                >
                  {activeBotId ? m.common_back() : m.desktopNotFound_backHome()}
                </Button>
              </div>
            </div>
          </div>
        </main>
      </TargetScope>
    )
  }

  const recentChats = isMainRoute && isDraft && !pendingMainVisit && botSessionsQuery.isSuccess
    ? botSessionsQuery.data.items?.filter((session) => canSelectMain(session, activeBot ?? undefined, currentUserQuery.data?.id))
    : undefined
  const stage = (
    <TargetScope prefix="chat">
      <ChatStage
        bots={bots}
        activeBotId={activeBotId}
        botHandle={activeBotHandle}
        sessionId={effectiveSessionId}
        noticeFocus={noticeRequested && normalizedRouteSessionId && !isDraft
          ? { sessionId: normalizedRouteSessionId, key: entry ?? normalizedRouteSessionId, consume: consumeNotice }
          : undefined}
        sessionTitle={resolvedSession?.title ?? null}
        isDraft={isDraft}
        recentChats={recentChats}
        allowOnboardingMessage={isMainRoute && isDraft && botSessionsQuery.isFetchedAfterMount
          && botSessionsQuery.isSuccess && !botSessionsQuery.data.items?.length
          && Boolean(currentUserQuery.data?.id && rawActiveBot?.owner_user_id === currentUserQuery.data.id)}
        isMainSession={isMainRoute || Boolean(effectiveSessionId && effectiveSessionId === botSessionsQuery.data?.main_session_id)}
        readOnly={readOnly}
        teamId={teamId}
        reserveLeadingNav={reserveLeadingNav}
        reserveTrailingNav={reserveTrailingNav}
        headerLeading={headerLeading}
        headerTrailing={
          activeBotId && canManageBot && normalizedRouteSessionId && normalizedRouteSessionId === effectiveSessionId
          && resolvedSession && isScheduleSession(resolvedSession) && !isDraft
          && /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i.test(scheduleId) ? (
            <>
              <ScheduleRunLink
                key={JSON.stringify([scope, activeBotId, normalizedRouteSessionId, scheduleId])}
                teamId={effectiveTeamId}
                botId={activeBotId}
                sessionId={normalizedRouteSessionId}
                scheduleId={scheduleId}
                botTimezone={rawActiveBot?.timezone}
              />
              {headerTrailing}
            </>
          ) : headerTrailing
        }
        canManagePlan={canManagePlan}
        onSelectBot={handleSelectBot}
        onSelectSession={handleSelectSession}
        onSessionPromoted={handleSessionPromoted}
        onPendingDraftInvocation={mainVisit && isDraft ? (id) => {
          if (id) setPendingMainVisit(mainVisit)
          else setPendingMainVisit(current => current === mainVisit ? null : current)
        } : undefined}
        onSessionForked={handleSessionForked}
        onNewSession={handleNewSession}
        onOpenPlan={destination ? handleOpenPlan : undefined}
        onOpenProviders={handleOpenProviders}
        onReportIssue={hasSupportSlot ? handleReportIssue : undefined}
        onOpenBotSettings={
          activeBotId && canManageBot && onOpenBotSettings
            ? () => onOpenBotSettings(activeBotId)
            : undefined
        }
        onOpenAgentsSettings={
          activeBotId && canManageBot && onOpenBotSettings
            ? () => onOpenBotSettings(activeBotId, 'agents')
            : undefined
        }
        onOpenAppsSettings={
          activeBotId && canManageBot && onOpenBotSettings
            ? () => onOpenBotSettings(activeBotId, 'apps')
            : undefined
        }
        onOpenModelSettings={
          activeBotId && canManageBot && onOpenBotSettings
            ? () => {
                if (targetOrchestrator) {
                  targetOrchestrator.invokeTarget({
                    target: 'bot.model.chat-model',
                    params: activeBotHandle ? { handle: activeBotHandle } : undefined,
                  })
                  return
                }
                onOpenBotSettings(activeBotId, 'model')
              }
            : undefined
        }
        onOpenFile={
          activeBotId && onOpenFile
            ? (path, source) => onOpenFile(path, activeBotId, source)
            : undefined
        }
        onOpenBrowserPreview={onOpenBrowserPreview}
        onOpenSubSession={
          activeBotId && onOpenSubSession
            ? (subSessionId) => onOpenSubSession(activeBotId, subSessionId)
            : undefined
        }
        onRequestCreateBot={onRequestCreateBot}
        onReturnFromReadOnly={readOnly ? handleReturnFromReadOnly : undefined}
      />
    </TargetScope>
  )

  return (
    <ConnectorInstallContext value={app => setConnector({ ...app, scopeKey: connectorScope })}>
      {stage}
      {connector && activeBotId && canManageBot && (
        <ScopedErrorBoundary
          key={connector.kind === 'install'
            ? JSON.stringify([connector.registryId, connector.appId, connector.type])
            : JSON.stringify([connector.installationId, connector.connector.type])}
          compact
          className="fixed bottom-4 left-1/2 z-50 -translate-x-1/2"
        >
          <ConnectorDialog
            selection={connector}
            botId={activeBotId}
            onClose={() => setConnector(null)}
          />
        </ScopedErrorBoundary>
      )}
    </ConnectorInstallContext>
  )
}
