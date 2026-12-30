import { useRef, useState } from 'react'
import { SessionQueueSubmissionGate } from '../queue/session-queue-submission'
import { useChatRuntimeStore } from '../runtime/chat-runtime-store'
import { getChatRuntimeHost, type ChatRuntimeHost } from '../runtime/runtime-host'
import { sendChatAction, type ComposerSendPayload } from '../send-chat-action'

export interface UseSendChatActionOptions {
  readonly botId: string
  readonly sessionId: string | null
  readonly isMainDraft?: boolean
  readonly isStreaming: boolean
  readonly host?: ChatRuntimeHost
  readonly onNewSession?: () => void
  readonly onPendingDraftInvocation?: (invocationId: string | null) => void
}

export interface SendChatAction {
  readonly send: (payload: ComposerSendPayload) => Promise<void>
  readonly sending: boolean
  readonly queueSubmissionGate: SessionQueueSubmissionGate
}

async function executeSendChatAction(
  deps: Parameters<typeof sendChatAction>[0],
  payload: ComposerSendPayload,
  setSending: (sending: boolean) => void,
): Promise<void> {
  setSending(true)
  try {
    await sendChatAction(deps, payload)
  } finally {
    setSending(false)
  }
}

export function useSendChatAction({
  botId,
  sessionId,
  isMainDraft,
  isStreaming,
  host: hostProp,
  onNewSession,
  onPendingDraftInvocation,
}: UseSendChatActionOptions): SendChatAction {
  const host = hostProp ?? getChatRuntimeHost()
  const [queueSubmissionGate] = useState(() => new SessionQueueSubmissionGate())
  const [sending, setSending] = useState(false)
  const sendingRef = useRef(false)

  async function send(payload: ComposerSendPayload): Promise<void> {
    const normalizedBotId = botId.trim()
    if (!normalizedBotId || sendingRef.current) return
    sendingRef.current = true
    try {
      await executeSendChatAction(
        {
          botId: normalizedBotId,
          sessionId,
          isMainDraft,
          isStreaming,
          host,
          queueSubmissionGate,
          bumpQueueVersion: (sid) => useChatRuntimeStore.getState().bumpQueueVersion(sid),
          onNewSession,
          onPendingDraftInvocation,
        },
        payload,
        setSending,
      )
    } finally {
      sendingRef.current = false
    }
  }

  return {
    send,
    sending,
    queueSubmissionGate,
  }
}
