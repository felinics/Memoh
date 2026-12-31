import { useSessionViewing } from '@/modules/chat/session/useSessionViewing'
import { useRouter } from '@tanstack/react-router'
import { Button, ConfirmDialog, TopOverlayHeader, type MenuAction } from '@memohai/ui'
import { GitFork, RotateCcw } from 'lucide-react'
import { toast } from 'sonner'
import { useState, type ReactNode } from 'react'
import { useCurrentUserQuery, useCurrentTeamId, workspaceSessionKey, type TeamSessionsQuery } from '@/data'
import { getDraftParts, updateDraft, workspaceDrafts } from '@/modules/chat/composer/useComposerDrafts'
import { newChatId, useChatTurn, type HistoryAction, type HistoryTarget } from '@/data/chat/chatTurn'
import { ChatForkDialog } from '@/modules/chat/transcript/ChatForkDialog'
import type { ChatSession } from '@/data/chat/chatHistory'
import { ConversationComposer } from '@/modules/chat/composer-ui/ConversationComposer'
import { useConversationTranscript } from '@/data/chat/transcript'
import { useMessages } from '@/infra/i18n'
import { ChatTranscript, SendFlightContext, useSendFlightController } from '@/modules/chat/transcript'
import { SessionCapsuleHeader } from '@/modules/chat/header/SessionCapsuleHeader'
import { buildSessionPath } from '@/shared/routing'

declare module '@tanstack/react-router' {
  interface HistoryState {
    chatSelection?: { scope: string; botId: string; sessionId: string | null }
  }
}

export interface ChatPageProps {
  readonly routeSessionId: string
  readonly sessions: TeamSessionsQuery
  readonly onSelectSession: (sessionId: string) => void
  readonly onNewSession: () => void
  readonly onSessionDeleted?: (botId: string, sessionId: string) => void
  readonly reserveLeadingNav?: boolean
  readonly reserveTrailingNav?: boolean
  readonly headerLeading?: ReactNode
  readonly headerTrailing?: ReactNode
}

export function ChatPage(props: ChatPageProps) {
  const userId = useCurrentUserQuery().data?.id
  const { teamId } = useCurrentTeamId()
  if (!userId || !teamId) return null
  return <WorkspaceChat key={JSON.stringify([teamId, userId])} {...props} userId={userId} teamId={teamId} />
}

function WorkspaceChat(props: ChatPageProps & { userId: string; teamId: string }) {
  const [drafts] = useState(() => workspaceDrafts(props.userId, props.teamId, newChatId))
  const draftId = drafts.welcomeId
  const conversationId = props.routeSessionId || draftId
  const directoryItem = props.sessions.items.find(item => item.id === props.routeSessionId)?.session
  const session = {
    userId: props.userId, tenantId: props.teamId, conversationId, directoryItem,
    resume: !!props.routeSessionId,
  }
  return <Conversation key={conversationId} session={session} drafts={drafts} draftId={draftId} page={props} />
}

function Conversation({ session, drafts, draftId, page }: {
  session: ChatSession
  drafts: ReturnType<typeof workspaceDrafts>
  draftId: string
  page: ChatPageProps
}) {
  const router = useRouter()
  function replaceSession(sessionId: string | null) {
    const { search, hash, state } = router.history.location
    const scope = workspaceSessionKey(session.userId, session.tenantId)
    const path = sessionId ? buildSessionPath('default', sessionId) : '/'
    router.history.replace(path + search + hash, {
      ...state,
      chatSelection: { scope, botId: 'default', sessionId },
    })
  }
  const turn = useChatTurn(session, drafts, () => {
    drafts.adopt(session.conversationId)
    replaceSession(session.conversationId)
  })
  // Only a draft route can show the welcome composer. History may be empty,
  // loading or temporarily revoked after a revert without becoming a draft.
  const welcome = !session.resume && !turn.live
  const sessionId = welcome ? null : session.conversationId
  useSessionViewing(sessionId)
  const sendFlight = useSendFlightController()
  const conversation = useConversationTranscript(session, turn)
  const first = conversation.messages.find(message => message.role === 'user')
  const title = turn.history.data?.title.trim() || session.directoryItem?.title?.trim()
    || first?.text.split('\n')[0] || first?.attachments[0]?.name
  const [action, setAction] = useState<HistoryAction | null>(null)
  const running = !!turn.live && !turn.live.configuring
  const m = useMessages()
  const header = (
    <TopOverlayHeader
      leading={page.headerLeading}
      trailing={page.headerTrailing}
      reserveLeadingNav={page.reserveLeadingNav}
      reserveTrailingNav={page.reserveTrailingNav}
      center={
        <SessionCapsuleHeader
          sessions={page.sessions}
          sessionId={sessionId}
          sessionTitle={title}
          teamId={session.tenantId}
          isRunning={running}
          runStartedAt={turn.live?.startedAt}
          onSessionDeleted={page.onSessionDeleted}
        />
      }
    />
  )
  function historyActions(target: HistoryTarget): MenuAction[] {
    return [
      { id: 'fork', icon: <GitFork size={14} />, label: m.chat_actions_createFork(),
        onSelect: () => setAction({ ...target, kind: 'fork' }) },
      { id: 'revert', icon: <RotateCcw size={14} />, label: m.chat_history_revert(), destructive: true,
        onSelect: () => setAction({ ...target, kind: 'revert' }) },
    ]
  }
  function confirmHistory(title?: string) {
    if (!action || turn.historyAction.isPending) return
    turn.historyAction.mutate(action.kind === 'fork' ? { ...action, title } : action, {
      onSuccess(result) {
        setAction(null)
        if (result?.renameFailed) toast.error(m.chat_renameSessionFailed())
        if (result) page.onSelectSession(result.id)
      },
      onError() {
        setAction(null)
        toast.error(action.kind === 'fork' ? m.chat_forkFailed() : m.chat_history_revertFailed())
      },
    })
  }
  function closeHistory(open: boolean) {
    if (!open && !turn.historyAction.isPending) setAction(null)
  }
  if (turn.missing) {
    const failed = turn.recoverable
    const from = JSON.stringify([session.tenantId, session.userId, session.conversationId])
    const to = JSON.stringify([session.tenantId, session.userId, draftId])
    const edited = getDraftParts(from)
    const hasEdit = !!turn.draft || edited.files.length > 0
    const canRestore = (!!failed || hasEdit) && !drafts.has(draftId) && !getDraftParts(to).files.length
    const problem = turn.turnError ? m.chat_sendFailed()
      : failed ? m.chat_sendOutcomeUnknown() : m.errors_session_not_found()
    return (
      <main className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page">
        {header}
        <div className="flex flex-1 flex-col items-center justify-center px-6 pb-16 text-center">
          <h1 role="alert" className="max-w-[420px] text-[17px] font-medium text-ink">{problem}</h1>
          <div className="mt-2 flex flex-wrap items-center justify-center gap-2">
            <Button variant="secondary" size="sm" onClick={() => void turn.refresh()}>{m.common_retry()}</Button>
            <Button variant="primary" size="sm" onClick={() => {
              if (canRestore) {
                // The failed send and any edit made while waiting are separate messages.
                // In particular an empty failed text can still own attachments.
                const saved = [...edited.saved, ...getDraftParts(to).saved]
                if (failed && hasEdit) saved.unshift({ text: turn.draft, files: edited.files, requestedSkills: [] })
                const files = failed ? (failed.files ?? []).map(file => ({ file, id: newChatId(), source: 'upload' as const })) : edited.files
                drafts.set(draftId, { draft: failed?.draft ?? turn.draft, unconfirmed: [] })
                updateDraft(to, { files, saved })
                drafts.delete(session.conversationId)
                updateDraft(from, { files: [], saved: [] })
              }
              replaceSession(null)
            }}>
              {canRestore ? m.chat_restoreDraft() : m.common_back()}
            </Button>
          </div>
        </div>
      </main>
    )
  }
  const composer = (
    <ConversationComposer
      session={session}
      turn={turn}
      welcome={welcome}
      messages={conversation.messages}
      onNewSession={page.onNewSession}
    />
  )
  return (
    <SendFlightContext.Provider value={sendFlight}>
      <main data-chat-stage data-ime-layout={welcome ? 'center' : 'bottom'} data-bot-accent="purple" className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page">
        {header}
        {welcome ? (
          <div className="composer-start flex min-h-0 flex-1 flex-col items-center justify-center-safe overflow-y-auto px-2 md:px-6">
            {composer}
          </div>
        ) : (
          <ChatTranscript
            conversation={conversation}
            botId="default"
            teamId={session.tenantId}
            sessionId={session.conversationId}
            historyActions={turn.canChangeHistory ? historyActions : undefined}
            bottomOverlay={
              <>
                {conversation.workError && (
                  <button type="button" onClick={() => void conversation.workError?.refetch()}>
                    {m.common_loadFailed()} · {m.common_retry()}
                  </button>
                )}
                {composer}
              </>
            }
          />
        )}
        <ChatForkDialog open={action?.kind === 'fork'} sessionTitle={title ?? ''} pending={turn.historyAction.isPending}
          onOpenChange={closeHistory} onConfirm={confirmHistory} />
        <ConfirmDialog open={action?.kind === 'revert'} title={m.chat_history_revert()} description={m.chat_history_revertBody()}
          confirmLabel={m.chat_history_revert()} cancelLabel={m.common_cancel()} loading={turn.historyAction.isPending}
          cancelDisabled={turn.historyAction.isPending} onOpenChange={closeHistory} onConfirm={() => confirmHistory()} />
      </main>
    </SendFlightContext.Provider>
  )
}
