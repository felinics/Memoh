import { useRouter } from '@tanstack/react-router'
import { SquareArrowOutUpRight } from 'lucide-react'
import { useEffect } from 'react'
import { IconButton, cn } from '@memohai/ui'
import { canUseBotList, useBotsQuery } from '@/data'
import { ChatTranscript, getChatRuntimeHost } from '@/modules/chat'
import { useMessages } from '@/infra/i18n'
import { buildSessionPath, formatBotHandle } from '@/shared/routing'
import { canConnectWebChat } from '../shared/permissions'

export interface SubSessionViewProps {
  readonly botId: string
  readonly sessionId: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string, source?: 'markdown') => void
  readonly onOpenBrowserPreview?: (address: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onOpenInMainWindow?: () => void
  readonly onOpenSessionInMain?: (botId: string, sessionId: string) => void
  readonly className?: string
}

export function SubSessionView({
  botId,
  sessionId,
  teamId,
  onOpenFile,
  onOpenBrowserPreview,
  onOpenSubSession,
  onOpenInMainWindow,
  onOpenSessionInMain,
  className,
}: SubSessionViewProps) {
  const m = useMessages()
  const router = useRouter({ warn: false })
  const host = getChatRuntimeHost()
  const normalizedBotId = botId.trim()
  const normalizedSessionId = sessionId.trim()
  const bots = useBotsQuery({ teamId })
  const bot = bots.data?.items?.find((item) => item.id === normalizedBotId)
  const canConnect = canUseBotList(bots) && Boolean(bot && canConnectWebChat(bot.current_user_permissions))

  useEffect(() => {
    if (!normalizedBotId || !canConnect) return
    return host.retainBot(normalizedBotId)
  }, [host, normalizedBotId, canConnect])

  useEffect(() => {
    if (!normalizedBotId || !normalizedSessionId || !canConnect) return
    return host.retainSession(normalizedBotId, normalizedSessionId)
  }, [host, normalizedBotId, normalizedSessionId, canConnect])

  function handleOpenInMainWindow() {
    if (onOpenInMainWindow) {
      onOpenInMainWindow()
      return
    }
    if (onOpenSessionInMain) {
      onOpenSessionInMain(normalizedBotId, normalizedSessionId)
      return
    }
    const handle = formatBotHandle(bot?.name?.trim() || normalizedBotId)
    router?.history.push(buildSessionPath(handle, normalizedSessionId))
  }

  return (
    <div
      className={cn(
        'group/panel-session relative flex h-full min-h-0 flex-1 flex-col bg-page text-ink',
        className,
      )}
    >
      <div className="pointer-events-none absolute top-1.5 right-2.5 z-10 opacity-0 transition-opacity duration-150 group-hover/panel-session:pointer-events-auto group-hover/panel-session:opacity-100 focus-within:pointer-events-auto focus-within:opacity-100 [@media(hover:none)]:pointer-events-auto [@media(hover:none)]:opacity-100">
        <IconButton
          label={m.common_open()}
          size="sm"
          onClick={handleOpenInMainWindow}
          className="bg-page/90"
        >
          <SquareArrowOutUpRight size={13} aria-hidden="true" />
        </IconButton>
      </div>

      <ChatTranscript
        key={canConnect ? 'live' : 'history'}
        botId={normalizedBotId}
        sessionId={normalizedSessionId}
        teamId={teamId}
        viewId={`panel-subsession:${normalizedSessionId}`}
        dense
        readOnly
        onOpenFile={onOpenFile}
        onOpenBrowserPreview={onOpenBrowserPreview}
        onOpenSubSession={onOpenSubSession}
        className="min-h-0 flex-1"
      />
    </div>
  )
}
