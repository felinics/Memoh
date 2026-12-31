import { useEffect, useEffectEvent, type RefObject } from 'react'
import { matchesWorkspaceActor, useNotificationSettings, useWorkspaceSessionKey } from '@/data'
import { subscribeChatReply, type ChatReplyEvent } from '@/data/chat/reply-events'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages } from '@/infra/i18n'

interface ReplyNotificationProps {
  readonly viewedSession: RefObject<string | null>
  readonly onNavigateToSession: (botId: string, sessionId: string, notice: boolean) => void
}

export function AttentionNotificationBridge({ viewedSession, onNavigateToSession }: ReplyNotificationProps) {
  const workspace = useWorkspaceSessionKey()
  const { active } = useNotificationSettings()
  const navigate = useEffectEvent((reply: ChatReplyEvent) => {
    if (matchesWorkspaceActor(reply.userId, workspace, reply.teamId)) {
      onNavigateToSession('default', reply.conversationId, false)
    }
  })

  useEffect(() => {
    if (!active || !workspace) return
    const controller = new AbortController()
    const unsubscribe = subscribeChatReply(reply => {
      if (!matchesWorkspaceActor(reply.userId, workspace, reply.teamId)) return
      const sessionId = reply.conversationId
      if (viewedSession.current === sessionId && document.visibilityState === 'visible' && document.hasFocus()) return
      const m = getMessages()
      void getBrowserHost().notify({
        title: m.app_name(),
        body: reply.status === 'failed' ? m.notifications_kind_failed() : m.notifications_kind_reply(),
        tag: `memoh:attention:${sessionId}`,
        sessionId,
      }, {
        signal: controller.signal,
        onClose: () => {},
        onClick: () => { if (!controller.signal.aborted) navigate(reply) },
      }).catch(error => {
        if (!controller.signal.aborted) console.warn('Unable to display browser notification', error)
      })
    })
    return () => {
      unsubscribe()
      controller.abort()
    }
  }, [active, workspace, viewedSession])
  return null
}
