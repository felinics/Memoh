import { TRANSCRIPT_PAGE_SIZE } from '@memohai/core/chat-engine'
import { useQueryClient } from '@tanstack/react-query'
import { createContext, useContext, useEffect, useLayoutEffect, useRef, type RefObject } from 'react'
import {
  currentWorkspaceSessionKey,
  sessionKeys,
  useMessagesQuery,
  useUnreadAttentionQuery,
  useUpdateReadStateMutation,
  type SessionRecord,
} from '@/data'

// The notification listener lives outside the route. Only a mounted reader
// with a visible transcript can suppress a system notification.
export const SessionViewer = createContext<RefObject<string | null> | null>(null)

export function useSessionViewing(
  scope: string,
  teamId: string,
  botId: string,
  sessionId: string,
  listItem: SessionRecord | undefined,
) {
  const viewerRef = useContext(SessionViewer)
  const client = useQueryClient()
  const unread = useUnreadAttentionQuery({ teamId, enabled: Boolean(botId && sessionId) })
  // Observe the request owned by ChatTranscript without starting another one.
  const history = useMessagesQuery(botId, { session_id: sessionId, limit: TRANSCRIPT_PAGE_SIZE }, {
    teamId,
    enabled: false,
  })
  const displayed = Boolean(scope && botId && sessionId && history.isSuccess && !history.isFetching
    && Array.isArray(history.data?.items))
  const { mutateAsync: markRead } = useUpdateReadStateMutation()
  const opened = useRef({ target: '', mark: '' })
  const submitted = useRef('')
  const entry = unread.data?.items?.find((item) => item.session_id === sessionId && item.bot_id === botId)
  // The server caps the cross-bot inbox at 200 rows. A session outside it
  // may still carry a read cursor in the bot's list. Never invent one.
  const fallback = listItem?.unread && listItem.bot_id === botId ? listItem.attention_at : undefined
  const through = entry?.read_through || entry?.attention_at || fallback
  const marked = entry?.marked || (entry?.attention_kind ?? listItem?.attention_kind) === 'marked'
  const ready = unread.isSuccess && !unread.isFetching
  const target = JSON.stringify([scope, botId, sessionId])

  useLayoutEffect(() => {
    if (!viewerRef || !displayed) return
    viewerRef.current = sessionId
    return () => {
      if (viewerRef.current === sessionId) viewerRef.current = null
    }
  }, [displayed, viewerRef, sessionId])

  useEffect(() => {
    if (!sessionId) opened.current = { target: '', mark: '' }
    if (!viewerRef || !displayed || !ready) return

    let pending: AbortController | undefined
    const interrupt = () => pending?.abort()
    const syncRead = () => {
      if (document.visibilityState !== 'visible' || !document.hasFocus()) {
        interrupt()
        return
      }
      // A mark present when opening is readable (including retries).
      // A later manual mark must survive refocus and background refreshes.
      if (opened.current.target !== target) {
        opened.current = { target, mark: marked ? through ?? '' : '' }
      }
      if (!through || !Number.isFinite(Date.parse(through)) || (marked && opened.current.mark !== through)) return
      const key = target + through
      if (submitted.current === key) return
      const request = new AbortController()
      pending = request
      submitted.current = key
      void markRead({
        body: { items: [{ session_id: sessionId, unread: false, through }] },
        teamId, scope, signal: request.signal,
      }).then(() => {
        // A newer event can arrive during this write. Reconcile with the
        // server instead of clearing the unread flag on an arbitrary revision.
        if (currentWorkspaceSessionKey() === scope) {
          void client.invalidateQueries({ queryKey: sessionKeys.botLists(teamId, botId) })
        }
      }).catch(() => {
        if (submitted.current === key) submitted.current = ''
      })
    }
    syncRead()
    window.addEventListener('focus', syncRead)
    window.addEventListener('blur', interrupt)
    document.addEventListener('visibilitychange', syncRead)
    return () => {
      interrupt()
      window.removeEventListener('focus', syncRead)
      window.removeEventListener('blur', interrupt)
      document.removeEventListener('visibilitychange', syncRead)
    }
  }, [viewerRef, displayed, ready, target, through, marked, botId, sessionId, teamId, scope, markRead, client])
}
