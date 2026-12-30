import { ComposeIcon } from '@memohai/icon/ui'
import { IconButton, MobileTopBarButton, useUiTarget } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'

export function NewSessionButton({ mobile, onClick }: { mobile?: boolean; onClick: () => void }) {
  const m = useMessages()
  const { ref, targetProps } = useUiTarget<HTMLButtonElement>('chat.sessions.new', { absolute: true })
  const trigger = {
    ...targetProps,
    ref,
    onClick,
    className: 'data-[ui-target-highlighted=true]:text-accent data-[ui-target-highlighted=true]:[outline:2px_solid_currentColor] data-[ui-target-highlighted=true]:-outline-offset-2',
  }
  return mobile ? (
    <MobileTopBarButton {...trigger} data-mobile-layer-trigger label={m.chat_newChat()}>
      <ComposeIcon size={20} strokeWidth={1.75} aria-hidden="true" />
    </MobileTopBarButton>
  ) : (
    <IconButton {...trigger} label={m.settings_keyboard_commands_newChatSession_label()} size="sm">
      <ComposeIcon size={15} strokeWidth={1.7} aria-hidden="true" />
    </IconButton>
  )
}
