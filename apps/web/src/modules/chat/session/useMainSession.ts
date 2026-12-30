import { useCurrentUserQuery, useSelectMainSessionMutation, type BotSummary, type SessionRecord } from '@/data'
import { hasBotPermission } from '@/data/bots/permissions'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function canSelectMain(session: SessionRecord, bot: BotSummary | undefined, userId?: string) {
  if (!bot || !userId || !session.id || session.created_by_user_id !== userId || session.bot_id !== bot.id
    || session.route_id || session.parent_session_id || !['', 'local', 'web'].includes(session.channel_type ?? '')) return false
  const mode = session.session_mode || session.type
  if (mode !== 'chat' && mode !== 'discuss') return false
  const external = session.runtime_type && session.runtime_type !== 'model'
  return hasBotPermission(bot.current_user_permissions, external ? 'workspace_exec' : mode === 'chat' ? 'chat' : 'manage')
}

export function useMainSession(teamId?: string) {
  const m = useMessages()
  const user = useCurrentUserQuery()
  const mutation = useSelectMainSessionMutation()

  function select(botId: string, sessionId: string, previousId?: string) {
    if (mutation.isPending) return
    mutation.mutate({ botId, sessionId, previousId, teamId }, {
      onError: (error, _, context) => {
        if (context?.isCurrentTeam()) toastApiError(error, m.common_saveFailed())
      },
    })
  }
  return {
    select,
    pending: mutation.isPending,
    pendingSessionId: mutation.isPending ? mutation.variables.sessionId : null,
    userId: user.data?.id,
  }
}
