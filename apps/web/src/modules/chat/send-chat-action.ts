import {
  TRANSCRIPT_PAGE_SIZE,
  createInvocationId,
  isRuntimeRunActive,
  type RequestedSkillSelection,
  type SendMessageStage,
  type UITurn,
} from '@memohai/core/chat-engine'
import {
  ClosedQueueItemError,
  appQueryClient,
  enqueueFollowUpQueue,
  enqueueSteerQueue,
  fetchMessages,
  getCurrentTeamId,
  sessionKeys,
  type PreferencesScope,
} from '@/data'
import { getMessages } from '@/infra/i18n'
import { registerPageLeaveGuard } from '@/infra/page-leave'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import {
  resolveCommandScopeKey,
  type CommandEventScopeRef,
} from './composer/commands'
import type { PendingAttachment } from './composer/useComposerAttachments'
import { captureDraftRecovery } from './composer/useComposerDrafts'
import {
  clearComposerPairDraft,
  type ComposerPairWireOptions,
} from './composer/useComposerPair'
import {
  isBareSessionQueueCommand,
  parseSessionQueueCommand,
  queueSubmissionKey,
  resolveComposerSubmitMode,
  type QueueRetry,
  type SessionQueueSubmissionGate,
} from './queue/session-queue-submission'
import {
  applyPersistedHistory,
  DRAFT_SESSION_KEY,
  failureStage,
  StreamFailureError,
  useChatRuntimeStore,
} from './runtime/chat-runtime-store'
import type { ChatRuntimeHost } from './runtime/runtime-host'

function localizeChatError(error: unknown, fallback: string, m = getMessages()): string {
  if (error instanceof TypeError) {
    return m.common_networkError()
  }
  const view = formatLocalizedApiError(error, fallback, { m })
  if (view.canceled) return ''
  if (view.message === 'Network error') return m.common_networkError()
  if (view.message === 'INTERNAL_ERROR') return m.errors_internal()
  return view.message
}

function requireOnline(host: ChatRuntimeHost, scope: string): void {
  if (typeof navigator === 'undefined' || navigator.onLine !== false) return
  const message = getMessages().chat_offlineError()
  host.setScopeError(scope, message)
  throw new Error(message)
}

async function fileToBase64(file: File): Promise<string> {
  const buffer = await file.arrayBuffer()
  const bytes = new Uint8Array(buffer)
  let binary = ''
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i]!)
  }
  return btoa(binary)
}

export interface ComposerSendPayload {
  // Messages from an inline action never consumed a composer draft. Do not
  // restore them on failure or retry a queued draft with matching text.
  directMessage?: boolean
  queueRetry?: QueueRetry
  text: string
  attachments: PendingAttachment[]
  wireOptions: ComposerPairWireOptions
  workdirId?: string | null
  folderTargetId?: string
  workspaceTargetId?: string | null
  requestedSkills?: readonly RequestedSkillSelection[]
  tabId?: string
  draftScope?: PreferencesScope
  acpCommandNames?: readonly string[]
  createExternalSession?: (workdirId?: string) => Promise<{ id: string }>
}

export interface SendChatActionContext {
  isMainDraft?: boolean
  botId: string
  sessionId: string | null
  isStreaming: boolean
  host: ChatRuntimeHost
  queueSubmissionGate: SessionQueueSubmissionGate
  bumpQueueVersion: (sessionId: string) => void
  tabId?: string
  acpCommandNames?: readonly string[]
  onNewSession?: () => void
  onPendingDraftInvocation?: (invocationId: string | null) => void
}

async function submitQueueAction(
  ctx: SendChatActionContext,
  payload: ComposerSendPayload,
  mode: 'steer' | 'follow-up',
  currentScope: string,
  recovery: ReturnType<typeof captureDraftRecovery>,
  acpCommandNames?: readonly string[],
): Promise<void> {
  const m = getMessages()
  const { botId, sessionId, host, queueSubmissionGate, bumpQueueVersion } = ctx
  if (payload.attachments.length > 0 || (payload.requestedSkills?.length ?? 0) > 0) {
    const message = m.chat_queue_textOnly()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }
  if (!sessionId) {
    const message = m.errors_queue_request_invalid()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }
  const trimmedText = payload.text.trim()
  const queueCommand = parseSessionQueueCommand(trimmedText, { acpCommandNames })
  const bareQueueCommand = isBareSessionQueueCommand(trimmedText, { acpCommandNames })
  const queueText = bareQueueCommand ? '' : (queueCommand?.text ?? trimmedText)
  if (!queueText) {
    const message = bareQueueCommand
      ? m.errors_queue_request_invalid()
      : m.errors_chat_message_empty()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }

  const fingerprint = queueSubmissionKey(botId, sessionId, mode, queueText)
  const generation = host.getScopeGeneration()
  let submission: Awaited<ReturnType<SessionQueueSubmissionGate['submit']>>
  try {
    submission = await queueSubmissionGate.submit(fingerprint, (invocationId) => {
      recovery.setQueueRetry({ kind: mode, invocationId })
      return mode === 'steer'
        ? enqueueSteerQueue(botId, sessionId, queueText, invocationId)
        : enqueueFollowUpQueue(botId, sessionId, queueText, invocationId)
    }, payload.queueRetry?.invocationId)
  } catch (error) {
    if (error instanceof ClosedQueueItemError) {
      queueSubmissionGate.reset()
      recovery.setQueueRetry()
    }
    if (generation === host.getScopeGeneration()) {
      host.setScopeError(currentScope, localizeChatError(error, m.chat_sendFailed(), m))
    }
    throw error
  }
  if (!submission.accepted) {
    const message = m.errors_queue_admission_overloaded()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }
  if (generation === host.getScopeGeneration()) {
    bumpQueueVersion(sessionId)
  }
}

function submitQuickAction(
  ctx: SendChatActionContext,
  payload: ComposerSendPayload,
  trimmedText: string,
  currentScope: string,
  composerScope: string,
  commandScope: CommandEventScopeRef,
): void {
  const m = getMessages()
  const { botId, sessionId, host } = ctx
  if (payload.attachments.length > 0) {
    const message = m.chat_slash_attachmentsUnsupported()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }
  const invocationId = createInvocationId()
  host.beginCommand(commandScope, invocationId, trimmedText)
  const sent = host.engine.sendWebSocketMessage(botId, {
    type: 'message',
    invocation_id: invocationId,
    ...(sessionId ? { session_id: sessionId } : {}),
    composer_scope: composerScope,
    text: trimmedText,
  })
  if (!sent) {
    host.clearCommand(commandScope)
    const message = m.chat_tools_userInputConnectionLost()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }
}

export async function sendChatAction(
  ctx: SendChatActionContext,
  payload: ComposerSendPayload,
): Promise<void> {
  if (!ctx.botId) return
  const tabId = payload.tabId?.trim() || ctx.tabId?.trim() || 'primary'
  const recovery = captureDraftRecovery(ctx.botId, tabId, ctx.sessionId, {
    location: { folderId: payload.workdirId, folderTargetId: payload.folderTargetId, targetId: payload.workspaceTargetId },
    text: payload.text,
    queueRetry: payload.queueRetry,
    files: payload.attachments.map(({ id, file, source }) => ({ id, file, source })),
    requestedSkills: payload.requestedSkills ?? [],
  }, payload.draftScope, ctx.isMainDraft)
  // The composer has cleared. Until the files are read or a queue receipt
  // arrives, the only remaining copy may be in this pending submission.
  const generation = ctx.host.getScopeGeneration()
  const stopGuard = typeof window === 'undefined' || payload.directMessage ? undefined
    : registerPageLeaveGuard(() => generation === ctx.host.getScopeGeneration())
  try {
    await dispatchChatAction(ctx, payload, tabId, recovery)
  } catch (error) {
    if (!payload.directMessage) recovery.restore()
    throw error
  } finally {
    stopGuard?.()
  }
}

async function dispatchChatAction(
  ctx: SendChatActionContext,
  payload: ComposerSendPayload,
  effectiveTabId: string,
  recovery: ReturnType<typeof captureDraftRecovery>,
) {
  const m = getMessages()
  const { botId, sessionId, isStreaming, host, onNewSession, onPendingDraftInvocation } = ctx
  const engine = host.engine
  const acpCommandNames = payload.acpCommandNames ?? ctx.acpCommandNames
  const currentScope = `${botId}:${sessionId ?? DRAFT_SESSION_KEY}`
  const composerScope = `${botId}:${effectiveTabId}`
  const commandScope: CommandEventScopeRef = {
    botId,
    sessionId,
    composerScope,
  }

  host.setScopeError(currentScope, null)
  const trimmedText = payload.text.trim()
  const acpCommandSet = new Set(
    (acpCommandNames ?? []).map((name) => name.trim().replace(/^\/+/, '').toLowerCase()),
  )
  const submitMode = payload.directMessage ? 'message' : resolveComposerSubmitMode(trimmedText, {
    isStreaming,
    acpCommandNames,
    restored: payload.queueRetry,
    retry: payload.attachments.length || payload.requestedSkills?.length
      ? undefined : { gate: ctx.queueSubmissionGate, botId, sessionId },
  })
  const isClearCommand = trimmedText.toLowerCase() === '/clear' && !acpCommandSet.has('clear')

  if ((submitMode === 'new' || isClearCommand || submitMode === 'quick-action') && payload.requestedSkills?.length) {
    const message = m.errors_slash_skill_syntax_invalid()
    host.setScopeError(currentScope, message)
    throw new Error(message)
  }

  if (submitMode === 'new' || isClearCommand) {
    if (payload.attachments.length > 0) {
      const message = m.chat_slash_attachmentsUnsupported()
      host.setScopeError(currentScope, message)
      throw new Error(message)
    }
    if (engine.firstSend.entryFor({ botId, viewId: effectiveTabId })) {
      const message = m.chat_waitForFirstMessage()
      host.setScopeError(currentScope, message)
      throw new Error(message)
    }
    host.clearCommand(commandScope)
    onNewSession?.()
    return
  }

  requireOnline(host, currentScope)
  if (submitMode === 'steer' || submitMode === 'follow-up') {
    await submitQueueAction(ctx, payload, submitMode, currentScope, recovery, acpCommandNames)
    return
  }

  if (submitMode === 'quick-action') {
    submitQuickAction(ctx, payload, trimmedText, currentScope, composerScope, commandScope)
    return
  }

  const generation = host.getScopeGeneration()
  function checkSendTarget() {
    // File reads and remote session creation may outlive the active connection.
    if (generation !== host.getScopeGeneration() || !host.isBotActive(botId)) {
      throw new DOMException('Chat target changed', 'AbortError')
    }
  }

  const encodedAttachments = payload.attachments.length === 0
    ? []
    : await Promise.all(
        payload.attachments.map(async (att) => ({
          type: att.isImage ? 'image' : 'file',
          name: att.name,
          mime: att.mimeType,
          base64: await fileToBase64(att.file),
        })),
      ).catch((error: unknown) => {
        checkSendTarget()
        host.setScopeError(currentScope, m.bots_files_readFailed())
        throw error
      })

  checkSendTarget()
  const invocationId = createInvocationId()
  let targetSessionId = sessionId
  if (!targetSessionId && payload.createExternalSession) {
    try {
      targetSessionId = (await payload.createExternalSession(payload.workdirId?.trim() || undefined)).id?.trim()
      if (!targetSessionId) throw new Error(m.chat_openExternalAgentFailed())
    } catch (error) {
      checkSendTarget()
      host.setScopeError(currentScope, localizeChatError(error, m.chat_openExternalAgentFailed(), m))
      throw error
    }

    checkSendTarget()
    recovery.moveTo(targetSessionId)
    host.notifySessionPromoted({
      botId,
      sessionId: targetSessionId,
      viewId: effectiveTabId,
      invocationId,
      workdirId: payload.workdirId?.trim() ?? '',
    })
  }

  const activeErrorScope = `${botId}:${targetSessionId ?? DRAFT_SESSION_KEY}`
  requireOnline(host, activeErrorScope)
  if (!engine.ensureWebSocket(botId)) {
    const message = m.chat_tools_userInputConnectionLost()
    host.setScopeError(activeErrorScope, message)
    throw new Error(message)
  }

  const transcriptKeySession = targetSessionId ?? DRAFT_SESSION_KEY
  const targetTranscript = engine.getOrCreateTranscript(botId, transcriptKeySession)

  const userTurn = targetTranscript.createOptimisticUserTurn(
    payload.text,
    encodedAttachments,
    invocationId,
  )
  const assistantTurn = targetTranscript.createOptimisticAssistantTurn(invocationId)
  targetTranscript.batch(() => {
    targetTranscript.appendToView(userTurn)
    targetTranscript.appendToView(assistantTurn)
  })

  const viewTarget = {
    botId,
    sessionId: targetSessionId,
    viewId: effectiveTabId,
  }

  const normalizedWorkdirId = payload.workdirId?.trim() || ''
  const normalizedWorkspaceTargetId = normalizedWorkdirId ? '' : payload.workspaceTargetId?.trim() || ''
  const normalizedRequestedSkills = (payload.requestedSkills ?? []).filter((item) =>
    Boolean(item.name?.trim()),
  )
  const requestedSkillWire = normalizedRequestedSkills.map((item) => ({ name: item.name.trim() }))

  let cancelFirstSend: (() => void) | null = null
  if (!targetSessionId) {
    onPendingDraftInvocation?.(invocationId)
    cancelFirstSend = engine.beginFirstSend({
      target: viewTarget,
      invocationId,
      requestedWorkdirId: normalizedWorkdirId || undefined,
      reveal: (createdId) => {
        // Consume the per-bot welcome draft only once the server has created
        // the session, and keep the server seed fresh for the next new chat.
        clearComposerPairDraft(botId)
        const activeTeamId = getCurrentTeamId()
        const seedKey = sessionKeys.modelPreferenceSeed(activeTeamId, botId)
        const sentModelId = payload.wireOptions?.model_id?.trim() ?? ''
        if (sentModelId) {
          appQueryClient.setQueryData(seedKey, {
            model_id: sentModelId,
            reasoning_effort: payload.wireOptions?.reasoning_effort?.trim() ?? '',
          })
        }
        void appQueryClient.invalidateQueries({ queryKey: seedKey })
        recovery.moveTo(createdId)
        // The first session read can precede persistence of this turn's computer.
        if (normalizedWorkspaceTargetId) {
          useChatRuntimeStore.getState().rememberPromotedComputer({
            botId,
            sessionId: createdId,
            viewId: effectiveTabId,
            targetId: normalizedWorkspaceTargetId,
          })
        }
      },
    })
  }

  const streamPromise = engine.assistantStreams.trackAssistantStream({
    invocationId,
    assistantTurn,
    botId,
    sessionId: targetSessionId ?? '',
    composerScope,
    viewId: effectiveTabId,
  })

  const sent = engine.sendWebSocketMessage(botId, {
    type: 'message',
    invocation_id: invocationId,
    ...(targetSessionId ? { session_id: targetSessionId } : {}),
    ...(!targetSessionId && ctx.isMainDraft ? { is_main: true } : {}),
    composer_scope: composerScope,
    text: payload.text,
    ...(encodedAttachments.length > 0 ? { attachments: encodedAttachments } : {}),
    ...(!targetSessionId && normalizedWorkdirId ? { workdir_id: normalizedWorkdirId } : {}),
    ...(normalizedWorkspaceTargetId ? { workspace_target_id: normalizedWorkspaceTargetId } : {}),
    ...(requestedSkillWire.length > 0 ? { requested_skills: requestedSkillWire } : {}),
    ...payload.wireOptions,
  })

  if (!sent) {
    if (!targetSessionId) {
      onPendingDraftInvocation?.(null)
    }
    cancelFirstSend?.()
    engine.assistantStreams.discardAssistantStream(invocationId)
    engine.removeTurnFromSession(botId, transcriptKeySession, assistantTurn)
    engine.removeTurnFromSession(botId, transcriptKeySession, userTurn)
    const message = m.chat_tools_userInputConnectionLost()
    host.setScopeError(activeErrorScope, message)
    throw new Error(message)
  }

  void streamPromise
    .then(() => {
      if (!targetSessionId) {
        onPendingDraftInvocation?.(null)
      }
    })
    .catch(async (err: unknown) => {
      if (generation !== host.getScopeGeneration()) {
        // A scope reset can close the socket before the send is confirmed.
        // The recovery handle is bound to the original account and invalidated on logout.
        if (err instanceof StreamFailureError && err.stage === 'startup' && !payload.directMessage) {
          recovery.restore()
        }
        return
      }
      if (!targetSessionId) {
        onPendingDraftInvocation?.(null)
      }
      const createdSessionId = engine.assistantStreams.createdSessionIdForInvocation(invocationId)
      const settledSessionId = targetSessionId || createdSessionId || ''

      if (err instanceof Error && err.name === 'AbortError') {
        const settled = await engine.settleStoppedSend(
          {
            currentBotId: () => useChatRuntimeStore.getState().activeBotId,
            currentSessionId: () => useChatRuntimeStore.getState().activeSessionId,
            transcriptForTarget: (target) =>
              engine.getOrCreateTranscript(target.botId, target.sessionId ?? DRAFT_SESSION_KEY),
            refreshCurrentSession: async (bid, sid) => {
              const res = await fetchMessages(bid, { session_id: sid, limit: TRANSCRIPT_PAGE_SIZE })
              if (generation !== host.getScopeGeneration()) throw new DOMException('Session changed', 'AbortError')
              const t = engine.getOrCreateTranscript(bid, sid)
              applyPersistedHistory(t, (res.items ?? []) as unknown as UITurn[], sid)
            },
            removeTurnFromSession: (bid, sid, turn) => engine.removeTurnFromSession(bid, sid, turn),
            isSessionStreaming: (_bid, sid) => {
              const run = engine.currentRun(sid)
              return Boolean(run && isRuntimeRunActive(run.status))
            },
            cleanupFailedDeferredSession: () => {},
          },
          {
            botId,
            targetSessionId: settledSessionId,
            firstSend: !targetSessionId,
            viewTarget,
            assistantTurn,
            userTurn,
            composerScope,
            text: payload.text,
            attachments: encodedAttachments,
            requestedSkills: [...normalizedRequestedSkills],
            options: {},
          },
        )
        if (settled && !settled.ok && !payload.directMessage) recovery.restore()
        return
      }

      const isStreamFailure = err instanceof StreamFailureError
      const stage: SendMessageStage = isStreamFailure
        ? err.stage
        : failureStage(assistantTurn, false, false)
      const isOutcomeUnknown = isStreamFailure && err.outcomeUnknown

      if (stage === 'startup') {
        // Until acceptance, the local bubbles are not durable history. Return
        // the original input even when the connection lost only the receipt.
        if (assistantTurn.__optimistic && !assistantTurn.turnId) {
          engine.removeTurnFromSession(botId, transcriptKeySession, assistantTurn)
        }
        if (userTurn.__optimistic && !userTurn.turnId) {
          engine.removeTurnFromSession(botId, transcriptKeySession, userTurn)
        }
        if (!payload.directMessage) recovery.restore()
        if (isOutcomeUnknown) {
          host.setScopeError(activeErrorScope, { unconfirmedInvocationId: invocationId })
          return
        }

        const commandErrorKey = resolveCommandScopeKey({
          botId,
          sessionId: settledSessionId || null,
          composerScope,
        })
        const isRecordedCommandError = isStreamFailure
          && typeof err.source === 'object'
          && err.source !== null
          && (err.source as { type?: unknown }).type === 'command_error'
          && Boolean(
            commandErrorKey
            && useChatRuntimeStore.getState().commandEventsByScope[commandErrorKey]?.invocationId === invocationId,
          )

        const message = localizeChatError(err, '', m)
        if (message && !isRecordedCommandError) {
          host.setScopeError(`${botId}:${transcriptKeySession}`, message)
        }
        return
      }

      // Accepted run failed: the user turn and error callout live in the transcript,
      // so keep the composer clear and avoid duplicating the error in the composer banner.
      const streamError = err instanceof Error ? err : new Error(localizeChatError(err, '', m))
      engine.finalizeStreamFailure(botId, settledSessionId || transcriptKeySession, assistantTurn, streamError)
    })
}
