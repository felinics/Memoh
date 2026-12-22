import type { BotSummary } from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared/bot-avatar'

/** Heading of a Bot's main session before its first message, shown above the centred composer. */
export function FirstChatWelcome({ bot }: { readonly bot: BotSummary }) {
  const m = useMessages()
  return (
    <div className="flex flex-col items-center text-center">
      <BotAvatar bot={bot} size={76} gazeScope="window" clickToPoke />
      <h1 className="mt-3.5 max-w-full text-[22px] leading-snug font-semibold tracking-[-0.015em] text-balance text-ink">
        {m.chat_firstWelcome({ name: bot.name })}
      </h1>
    </div>
  )
}
