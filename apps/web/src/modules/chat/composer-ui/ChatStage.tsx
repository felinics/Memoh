import {
  isRuntimeRunActive,
  normalizedRuntimeType,
  type UIToolApproval,
  type UIUserInput,
  type WSUserInputAnswer,
} from '@memohai/core/chat-engine'
import { Upload } from 'lucide-react'
import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type DragEvent,
  type ReactNode,
} from 'react'
import { Button, CalloutBanner, TopOverlayHeader, cn, useIsMobileViewport, useUiPageTarget } from '@memohai/ui'
import {
  ACP_RESUME_FAILED,
  toBotSummaries,
  useBotsQuery,
  useBotSettingsQuery,
  usePreferencesScope,
  useSessionQuery,
  type BotSummary,
  type SessionRecord,
} from '@/data'
import { carriesFiles } from '@/infra/file-drop-guard'
import { useMessages } from '@/infra/i18n'
import { registerPageLeaveGuard } from '@/infra/page-leave'
import { canConnectWebChat, canStartWebChat } from '@/modules/bots/shared/permissions'
import { resolveBotAccent } from '@/shared'
import { droppedChatFiles } from '../composer/useComposerAttachments'
import { composerDraftKey, moveWelcomeDraft, useDraftLocation } from '../composer/useComposerDrafts'
import { FirstChatWelcome } from '../session/FirstChatWelcome'
import { MainChatHistory } from '../session/MainChatHistory'
import { SessionCapsuleHeader } from '../header'
import { useLivePromptMessages } from '../prompts/live-prompts'
import { findLatestPendingPrompt, type PendingPrompt } from '../prompts/pending-prompts'
import { DRAFT_SESSION_KEY, useChatRuntimeStore } from '../runtime/chat-runtime-store'
import {
  getChatRuntimeHost,
  type ChatRuntimeHost,
  type SessionPromotedEvent,
} from '../runtime/runtime-host'
import {
  ChatTranscript,
  SendFlightContext,
  useSendFlightController,
  type ReportIssuePayload,
} from '../transcript'
import type { ChatTranscriptProps, ScrollToMessageRequest } from '../transcript/ChatTranscript'
import { ChatComposer } from './ChatComposer'
import { getIosComposer } from './IosComposer'
import { useComposerWorkspace } from './ComposerWorkspace'
import { ComposerPendingPromptBar } from './ComposerPendingPromptBar'
import { useExternalAgentControls } from './ExternalAgentControlBar'
import { SingleBotPicker } from './SingleBotPicker'
import { computerSelectionError, draftFolderError, sessionComputerId } from './session-computer'
import { useChatModelSelection } from './useChatModelSelection'
import { useSendChatAction } from './useSendChatAction'

export const CHAT_STAGE_DROP_EVENT = 'memoh:chat-stage-drop'

export interface ChatStageDropDetail {
  readonly botId: string
  readonly sessionId: string | null
  readonly files: readonly File[]
}

export interface ChatStageProps {
  readonly bots?: readonly BotSummary[]
  readonly activeBotId: string | null
  readonly botHandle?: string
  readonly sessionId: string | null
  readonly sessionTitle?: string | null
  readonly isDraft?: boolean
  readonly isMainSession?: boolean
  readonly recentChats?: readonly SessionRecord[]
  readonly allowOnboardingMessage?: boolean
  readonly readOnly?: boolean
  readonly readOnlyReturnLabel?: string
  readonly teamId?: string
  readonly viewId?: string
  readonly host?: ChatRuntimeHost
  readonly reserveLeadingNav?: boolean
  readonly reserveTrailingNav?: boolean
  readonly headerLeading?: ReactNode
  readonly headerTrailing?: ReactNode
  readonly canManagePlan?: boolean
  readonly onSelectBot?: (botId: string) => void
  readonly onSelectSession: (sessionId: string) => void
  readonly onSessionPromoted?: (event: SessionPromotedEvent) => void
  readonly onPendingDraftInvocation?: (invocationId: string | null) => void
  readonly noticeFocus?: ChatTranscriptProps['noticeFocus']
  readonly onSessionForked?: (botId: string, sessionId: string) => void
  readonly onNewSession?: () => void
  readonly onOpenBotSettings?: () => void
  readonly onOpenAgentsSettings?: () => void
  readonly onOpenAppsSettings?: () => void
  readonly onOpenModelSettings?: () => void
  readonly onOpenPlan?: () => void
  readonly onOpenProviders?: () => void
  readonly onReportIssue?: (payload: ReportIssuePayload) => void
  readonly onOpenFile?: (path: string, source?: 'markdown') => void
  readonly onOpenBrowserPreview?: (address: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onRequestCreateBot?: () => void
  readonly onReturnFromReadOnly?: () => void
  readonly className?: string
}

export function ChatStage({
  bots: botsProp,
  activeBotId,
  botHandle,
  sessionId,
  sessionTitle,
  isDraft: isDraftProp,
  isMainSession = false,
  recentChats,
  allowOnboardingMessage = false,
  readOnly = false,
  readOnlyReturnLabel,
  teamId,
  viewId = 'primary',
  host: hostProp,
  reserveLeadingNav = false,
  reserveTrailingNav = false,
  headerLeading,
  headerTrailing,
  canManagePlan = false,
  onSelectBot,
  onSelectSession,
  onSessionPromoted,
  onPendingDraftInvocation,
  noticeFocus,
  onSessionForked,
  onNewSession,
  onOpenBotSettings,
  onOpenAgentsSettings,
  onOpenAppsSettings,
  onOpenModelSettings,
  onOpenPlan,
  onOpenProviders,
  onReportIssue,
  onOpenFile,
  onOpenBrowserPreview,
  onOpenSubSession,
  onRequestCreateBot,
  onReturnFromReadOnly,
  className,
}: ChatStageProps) {
  const m = useMessages()
  const host = hostProp ?? getChatRuntimeHost()
  useEffect(() => registerPageLeaveGuard(host.engine.hasPendingChanges), [host])
  const sendFlight = useSendFlightController()
  const draftScope = usePreferencesScope({ teamId })
  const [scrollToBottomSignal, setScrollToBottomSignal] = useState(0)
  const [scrollToMessageRequest, setScrollToMessageRequest] =
    useState<ScrollToMessageRequest | null>(null)
  const botsQuery = useBotsQuery({
    enabled: botsProp === undefined,
    teamId,
  })

  const availableBots: readonly BotSummary[] =
    botsProp ?? toBotSummaries(botsQuery.data?.items)

  const normalizedSessionId = sessionId?.trim() || null
  const isDraft = isDraftProp ?? !normalizedSessionId
  const isMainDraft = isMainSession && isDraft

  const activeBot =
    availableBots.find((item) => item.id === activeBotId?.trim())
    ?? (isDraft ? (availableBots[0] ?? null) : null)

  const effectiveBotId = (activeBot?.id ?? activeBotId?.trim() ?? '').trim()
  const permissions = activeBot?.current_user_permissions
  const canConnect = isDraft ? canStartWebChat(permissions) : canConnectWebChat(permissions)
  const scope = composerDraftKey(effectiveBotId, viewId, normalizedSessionId, draftScope, isMainSession)
  const selectBot = onSelectBot && ((botId: string) => {
    if (isDraft && !isMainSession && effectiveBotId && botId !== effectiveBotId) {
      moveWelcomeDraft(scope, composerDraftKey(botId, viewId, null, draftScope))
    }
    onSelectBot(botId)
  })
  const activeSelection = useChatRuntimeStore(state => state.composerSelection?.scope === scope ? state.composerSelection : null)
  const stored = useDraftLocation(isDraft && !normalizedSessionId ? scope : '')
  const selection = stored
    ? {
        ...activeSelection, scope,
        folderId: stored.folderId ?? undefined,
        folderTargetId: stored.folderTargetId,
        targetId: stored.targetId ?? undefined,
      }
    : activeSelection
  const promotedComputer = useChatRuntimeStore(state => state.promotedComputer)
  const firstComputer = promotedComputer?.sessionId === normalizedSessionId
    && promotedComputer.botId === effectiveBotId && promotedComputer.viewId === viewId
    ? promotedComputer.targetId
    : undefined
  const transcriptSessionKey = normalizedSessionId ?? DRAFT_SESSION_KEY

  useEffect(() => {
    if (!effectiveBotId || !canConnect) return
    return host.retainBot(effectiveBotId)
  }, [host, effectiveBotId, canConnect])

  useEffect(() => {
    if (!effectiveBotId || !normalizedSessionId || !canConnect) return
    return host.retainSession(effectiveBotId, normalizedSessionId)
  }, [host, effectiveBotId, normalizedSessionId, canConnect])

  useEffect(() => {
    useChatRuntimeStore
      .getState()
      .setActiveTarget(effectiveBotId || null, normalizedSessionId, viewId, scope)
  }, [effectiveBotId, normalizedSessionId, viewId, scope])

  const emitSessionPromoted = useEffectEvent((event: SessionPromotedEvent) => {
    if (!isDraft || event.botId !== effectiveBotId || event.viewId !== viewId) return
    sendFlight.promoteScopeKey(
      `${event.botId}:${DRAFT_SESSION_KEY}`,
      `${event.botId}:${event.sessionId}`,
    )
    if (onSessionPromoted) onSessionPromoted(event)
    else onSelectSession(event.sessionId)
  })

  useLayoutEffect(() => {
    return host.subscribeSessionPromoted((event) => {
      emitSessionPromoted(event)
    })
  }, [host])

  const botSettings = useBotSettingsQuery(effectiveBotId, undefined, { teamId })
  const sessionQuery = useSessionQuery(effectiveBotId, normalizedSessionId ?? '', {
    enabled: Boolean(effectiveBotId && normalizedSessionId),
    teamId,
  })

  const transcript = effectiveBotId
    ? host.engine.getOrCreateTranscript(effectiveBotId, transcriptSessionKey)
    : null
  const transcriptSnapshot = useSyncExternalStore(
    (listener) => (transcript ? transcript.subscribe(listener) : () => {}),
    () => transcript?.getSnapshot() ?? null,
    () => transcript?.getSnapshot() ?? null,
  )
  const visibleMessages = useLivePromptMessages(
    host.engine.livePrompts, normalizedSessionId, transcriptSnapshot?.visibleMessages ?? [],
  )

  const activeRun = useChatRuntimeStore((state) =>
    normalizedSessionId ? (state.activeRunsBySession[normalizedSessionId] ?? null) : null,
  )
  const isRunning = Boolean(activeRun && isRuntimeRunActive(activeRun.status))
  const isStreaming =
    isRunning
    || visibleMessages.some((msg) => msg.streaming)

  const selectedComputer = selection?.targetId || sessionComputerId(sessionQuery.data) || firstComputer
  const workspace = useComposerWorkspace({
    scope,
    stored,
    selection: selectedComputer ? { ...selection, scope, targetId: selectedComputer } : selection,
    bot: activeBot,
    botId: effectiveBotId,
    teamId,
    sessionId: normalizedSessionId,
    boundFolderId: sessionQuery.data?.workdir_id,
    isDraft,
    locked: isStreaming || sessionQuery.isLoading || Boolean(findLatestPendingPrompt(visibleMessages)),
  })
  const latest = visibleMessages.at(-1)
  const externalAgentControls = useExternalAgentControls({
    isMainDraft,
    defaultAgentId: botSettings.data?.default_bot_agent_id,
    defaultRuntime: botSettings.data?.chat_runtime,
    failedAcpTurnId: !isStreaming && latest?.role === 'assistant'
      && latest.messages.some(block => block.type === 'error' && block.code === ACP_RESUME_FAILED)
      ? latest.turnId : undefined,
    allowSessionControls: canConnect && !readOnly && (isDraft || sessionQuery.isSuccess) && workspace.canExecute,
    scope,
    selection,
    onOpenAgentsSettings,
    canExecute: workspace.canExecute,
    workdirId: isDraft ? workspace.folderId ?? undefined : undefined,
    projectPath: isDraft ? workspace.folder?.path : undefined,
    botId: effectiveBotId,
    sessionId: normalizedSessionId,
    viewId,
    isDraft,
    session: sessionQuery.data ?? null,
    teamId,
  })

  const botModelId = botSettings.data?.chat_model_id?.trim() ?? ''
  const modelSelection = useChatModelSelection({
    session: sessionQuery.data,
    botModelId,
    botSettingsReady: !botSettings.isPending,
    botId: effectiveBotId,
    sessionId: normalizedSessionId,
    teamId,
    externalAgent: externalAgentControls.modelBridge,
  })

  const unsupportedMode = modelSelection.activeModel?.unavailablePermissionModes?.includes(externalAgentControls.currentModeId)
  const computerError = externalAgentControls.isExternalAgent || workspace.folderId
    ? null
    : computerSelectionError(selectedComputer, workspace.canRead, workspace.targetsQuery, m)
  const scopeError = externalAgentControls.draftError
    ?? (stored?.invalid ? m.chat_draftLocationChanged() : null)
    ?? computerError
    ?? (workspace.pickable
      ? draftFolderError(workspace.folderId, workspace.canRead, selection?.folderTargetId, workspace.foldersQuery, workspace.targetsQuery, m)
      : null)
    ?? workspace.sendError(externalAgentControls.isExternalAgent)
    ?? (unsupportedMode ? m.chat_runtimeModeModelUnavailable() : null)

  const sendAction = useSendChatAction({
    isMainDraft,
    onPendingDraftInvocation,
    botId: effectiveBotId,
    sessionId: normalizedSessionId,
    isStreaming,
    host,
    onNewSession,
  })

  const resolvedSessionTitle =
    sessionTitle?.trim()
    || sessionQuery.data?.title?.trim()
    || null
  const resolvedTitle =
    resolvedSessionTitle
    || activeBot?.name?.trim()
    || ''

  const hasLiveDraftMessages = visibleMessages.length > 0
  const isMobile = useIsMobileViewport()
  const nativeDock = isMobile && Boolean(getIosComposer()) && canConnect && !readOnly && Boolean(effectiveBotId)
  const showDraftWelcome = isDraft && !hasLiveDraftMessages && (!isMainDraft || !activeBot || !canConnect)
  // A main session with no history yet opens on the Bot's own welcome instead
  // of an empty transcript.
  const firstChatBot = isMainDraft && canConnect && !hasLiveDraftMessages && recentChats?.length === 0
    ? activeBot
    : null
  const welcome = showDraftWelcome || Boolean(firstChatBot)
  const chatTarget = useUiPageTarget(activeBotId && !showDraftWelcome ? 'chat' : undefined)
  const botAccent = resolveBotAccent(activeBot)
  const isNativeModelRuntime =
    !externalAgentControls.isExternalAgent
    && (!sessionQuery.data || normalizedRuntimeType(sessionQuery.data) === 'model')

  const canDropFiles = canConnect && !readOnly && Boolean(effectiveBotId)
  const dragDepthRef = useRef(0)
  const [fileDragActive, setFileDragActive] = useState(false)
  const showFileDropOverlay = canDropFiles && fileDragActive

  useEffect(() => {
    if (!fileDragActive) return
    const resetDrag = () => {
      dragDepthRef.current = 0
      setFileDragActive(false)
    }
    window.addEventListener('drop', resetDrag, true)
    window.addEventListener('dragend', resetDrag)
    window.addEventListener('blur', resetDrag)
    return () => {
      window.removeEventListener('drop', resetDrag, true)
      window.removeEventListener('dragend', resetDrag)
      window.removeEventListener('blur', resetDrag)
    }
  }, [fileDragActive])

  function handleDragEnter(event: DragEvent<HTMLElement>) {
    if (!canDropFiles || !carriesFiles(event.dataTransfer ?? null)) return
    event.preventDefault()
    dragDepthRef.current += 1
    if (dragDepthRef.current === 1) {
      setFileDragActive(true)
    }
  }

  function handleDragOver(event: DragEvent<HTMLElement>) {
    if (!canDropFiles || !carriesFiles(event.dataTransfer ?? null)) return
    event.preventDefault()
    if (event.dataTransfer) {
      event.dataTransfer.dropEffect = 'copy'
    }
  }

  function handleDragLeave() {
    if (dragDepthRef.current === 0) return
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1)
    if (dragDepthRef.current === 0) {
      setFileDragActive(false)
    }
  }

  function handleDrop(event: DragEvent<HTMLElement>) {
    dragDepthRef.current = 0
    setFileDragActive(false)
    if (!canDropFiles) return
    if (event.defaultPrevented || event.isDefaultPrevented()) return
    if (!carriesFiles(event.dataTransfer ?? null)) return
    event.preventDefault()
    const files = droppedChatFiles(event.dataTransfer)
    if (files.length === 0) return
    window.dispatchEvent(
      new CustomEvent<ChatStageDropDetail>(CHAT_STAGE_DROP_EVENT, {
        detail: {
          botId: effectiveBotId,
          sessionId: showDraftWelcome ? null : normalizedSessionId,
          files,
        },
      }),
    )
  }

  function handleRespondApproval(
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) {
    if (!effectiveBotId || !normalizedSessionId) return
    void host.engine.decisions.respondToolApproval(
      approval,
      decision,
      { botId: effectiveBotId, sessionId: normalizedSessionId, viewId },
      optionId,
    )
  }

  function handleRespondUserInput(
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) {
    if (!effectiveBotId || !normalizedSessionId) return
    void host.engine.decisions.respondUserInput(
      userInput,
      payload,
      { botId: effectiveBotId, sessionId: normalizedSessionId, viewId },
    )
  }

  function handleJumpToPrompt(prompt: PendingPrompt) {
    const promptId =
      prompt.kind === 'tool_approval'
        ? prompt.approval.approval_id
        : prompt.userInput.user_input_id
    setScrollToMessageRequest((prev) => ({
      messageId: prompt.messageId,
      promptId,
      nonce: (prev?.nonce ?? 0) + 1,
    }))
  }

  const blockTurns = externalAgentControls.modeChanging || externalAgentControls.modeUnverified || externalAgentControls.acpNeedsSelection
    || Boolean(unsupportedMode)
  const promptPendingRef = useRef(false)
  const canSendInlinePrompt = Boolean(
    effectiveBotId && canConnect && !readOnly && !scopeError && !blockTurns && !isStreaming && !sendAction.sending
    && (!normalizedSessionId || (sessionQuery.data && sessionQuery.data.type?.trim().toLowerCase() !== 'schedule'))
    && (!isNativeModelRuntime || modelSelection.activeModel || botModelId || sessionQuery.data?.preferred_chat_model_id),
  )

  async function handleSendPrompt(prompt: string) {
    if (promptPendingRef.current || !canSendInlinePrompt) return
    if (transcript?.getSnapshot().visibleMessages.some((msg) => msg.streaming)) return
    promptPendingRef.current = true
    try {
      if (externalAgentControls.verifyAcpTurn && !await externalAgentControls.verifyAcpTurn()) return
      setScrollToBottomSignal((count) => count + 1)
      const captured = modelSelection.captureSend()
      try {
        await sendAction.send({
          text: prompt,
          directMessage: true,
          ...workspace.sendOptions(externalAgentControls.isExternalAgent),
          folderTargetId: workspace.folder?.workspace_target_id,
          attachments: [],
          wireOptions: captured.wire,
          tabId: viewId,
          draftScope,
          acpCommandNames: externalAgentControls.acpCommandNames,
          createExternalSession: externalAgentControls.shouldCreateViaRest
            ? externalAgentControls.createFirstSession
            : undefined,
        })
        captured.finish(true)
      } catch {
        captured.finish(false)
      }
    } finally {
      promptPendingRef.current = false
    }
  }

  const accessNotice = !canConnect && (
    <CalloutBanner
      title={m.chat_webPermissions()}
      description={botsQuery.isError ? m.common_loadFailed() : m.chat_reviewAccess()}
      action={
        <Button
          variant="secondary"
          size="sm"
          loading={botsQuery.isFetching}
          onClick={() => void botsQuery.refetch()}
        >
          {m.common_retry()}
        </Button>
      }
      details={isDraft && selectBot && availableBots.length > 1 ? (
        <SingleBotPicker
          bots={availableBots}
          selectedBotId={effectiveBotId}
          onSelectBot={selectBot}
        />
      ) : undefined}
    />
  )

  const composer = (
    <ChatComposer
      effectiveBotId={effectiveBotId}
      normalizedSessionId={normalizedSessionId}
      isDraft={isDraft}
      welcome={welcome}
      welcomeHeader={firstChatBot ? <FirstChatWelcome bot={firstChatBot} /> : undefined}
      allowOnboardingMessage={allowOnboardingMessage && isMainDraft && canConnect && !readOnly
        && !hasLiveDraftMessages && botSettings.isSuccess}
      isMainSession={isMainSession}
      showStarterPrompts={activeBot?.isActive && activeBot.status === 'ready' && Boolean(permissions?.length)}
      availableBots={availableBots}
      onSelectBot={selectBot}
      contextModelId={sessionQuery.data?.preferred_chat_model_id?.trim() || botModelId}
      modelSelection={modelSelection}
      sendAction={sendAction}
      workspace={workspace}
      scopeError={scopeError}
      externalAgentControls={externalAgentControls}
      host={host}
      transcript={transcript}
      isStreaming={isStreaming}
      tabId={viewId}
      teamId={teamId}
      draftScope={draftScope}
      onNewSession={onNewSession}
      onOpenAppsSettings={onOpenAppsSettings}
      onOpenModelSettings={onOpenModelSettings}
      onBeforeSend={() => setScrollToBottomSignal((count) => count + 1)}
    >
      {normalizedSessionId && (
        <ComposerPendingPromptBar
          messages={visibleMessages}
          onRespondApproval={handleRespondApproval}
          onRespondUserInput={handleRespondUserInput}
          onJumpToPrompt={handleJumpToPrompt}
        />
      )}
    </ChatComposer>
  )

  return (
    <SendFlightContext.Provider value={sendFlight}>
      <main
        {...chatTarget}
        data-chat-stage
        data-ime-layout={welcome && !nativeDock ? 'center' : 'bottom'}
        data-bot-accent={botAccent === 'neutral' ? undefined : botAccent}
        onDragEnter={handleDragEnter}
        onDragOver={handleDragOver}
        onDragLeave={handleDragLeave}
        onDrop={handleDrop}
        className={cn('relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page', className)}
      >
      <TopOverlayHeader
        className={cn(
          'max-md:has-[[data-schedule-origin]]:grid-cols-[minmax(max-content,1fr)_minmax(0,auto)_minmax(max-content,1fr)]',
          normalizedSessionId && 'max-md:[--chat-header-reserve:208px]',
        )}
        leading={headerLeading}
        trailing={headerTrailing}
        reserveLeadingNav={reserveLeadingNav}
        reserveTrailingNav={reserveTrailingNav}
        center={
          <SessionCapsuleHeader
            bot={activeBot}
            bots={availableBots}
            sessionId={normalizedSessionId}
            sessionTitle={resolvedTitle}
            isDraft={isDraft}
            isMainDraft={isMainDraft}
            isRunning={isRunning}
            runStartedAt={activeRun?.started_at ?? null}
            teamId={teamId}
            onSelectBot={selectBot}
            onSelectSession={onSelectSession}
            onOpenBotSettings={onOpenBotSettings}
          />
        }
      />

      {welcome && !nativeDock ? (
        <div className="composer-start flex min-h-0 flex-1 flex-col items-center justify-center overflow-y-auto px-2 md:px-6">
          {availableBots.length === 0 && !botsQuery.isLoading ? (
            <div className="flex max-w-[420px] flex-col items-center text-center">
              <p className="text-[18px] font-medium text-ink">{m.chat_noBot()}</p>
              {onRequestCreateBot && (
                <Button
                  className="mt-4"
                  variant="primary"
                  onClick={onRequestCreateBot}
                >
                  {m.v15_botGroups_createFirstBot()}
                </Button>
              )}
            </div>
          ) : !canConnect ? (
            <div className="w-full max-w-[540px] max-md:my-auto">{accessNotice}</div>
          ) : composer}
        </div>
      ) : (
        <ChatTranscript
          emptyDraft={welcome}
          draftContent={isMainDraft && activeBot && canConnect && !hasLiveDraftMessages && recentChats?.length ? (
            <MainChatHistory key={activeBot.id} bot={activeBot} sessions={recentChats} teamId={teamId} />
          ) : null}
          key={canConnect ? 'interactive' : 'history'}
          botId={effectiveBotId}
          botHandle={botHandle}
          sessionId={normalizedSessionId}
          sessionTitle={resolvedSessionTitle}
          teamId={teamId}
          viewId={viewId}
          host={host}
          readOnly={readOnly || !canConnect}
          blockTurns={blockTurns}
          verifyAcpTurn={externalAgentControls.verifyAcpTurn}
          onResetAgentSession={externalAgentControls.resetAcpSession}
          managedModel={isNativeModelRuntime ? modelSelection.activeModelManaged : undefined}
          canManagePlan={canManagePlan}
          wireOptions={modelSelection.wireOptions}
          scrollToBottomSignal={scrollToBottomSignal}
          scrollToMessageRequest={scrollToMessageRequest}
          onOpenFile={onOpenFile}
          onOpenBrowserPreview={onOpenBrowserPreview}
          onOpenSubSession={onOpenSubSession}
          onSelectSession={onSelectSession}
          noticeFocus={noticeFocus}
          onSessionForked={onSessionForked}
          onSendPrompt={canSendInlinePrompt ? handleSendPrompt : undefined}
          onReportIssue={onReportIssue}
          onOpenPlan={onOpenPlan}
          onOpenProviders={onOpenProviders}
          bottomOverlay={
            readOnly ? (
              <div
                data-readonly-dock
                className="flex items-center justify-between gap-3 rounded-[24px] border border-composer-border bg-surface py-3 pr-3 pl-5 text-[13.5px] text-ink-2 shadow-[var(--composer-shadow)] transition-[border-color,box-shadow] duration-150 ease-[var(--ease-out)] max-md:rounded-[22px] max-md:py-2.5 max-md:pr-2.5 max-md:pl-4"
              >
                <span className="min-w-0 truncate">{m.chat_readonlyHint()}</span>
                {onReturnFromReadOnly && (
                  <Button
                    size="sm"
                    variant="secondary"
                    className="h-auto bg-raised px-3.5 py-1.5 text-[13px] transition-colors duration-200 ease-[var(--ease-out)]"
                    onClick={onReturnFromReadOnly}
                  >
                    {readOnlyReturnLabel || m.common_back()}
                  </Button>
                )}
              </div>
            ) : !canConnect ? accessNotice : composer
          }
        />
      )}
      {showFileDropOverlay && (
        <div
          data-slot="chat-stage-drop-overlay"
          aria-hidden="true"
          className="pointer-events-none absolute inset-3 z-30 flex items-center justify-center rounded-3xl border-2 border-dashed border-accent bg-page/85 backdrop-blur-[2px]"
        >
          <div className="flex flex-col items-center gap-2.5 rounded-2xl border border-card-border bg-surface px-6 py-5 shadow-[var(--capsule-shadow)]">
            <div className="grid size-10 place-items-center rounded-full bg-accent/10 text-accent">
              <Upload size={20} strokeWidth={1.75} aria-hidden="true" />
            </div>
            <p className="text-[14.5px] font-medium text-ink">
              {m.chat_dropToAttach()}
            </p>
          </div>
        </div>
      )}
      </main>
    </SendFlightContext.Provider>
  )
}
