import {
  ActionMenu,
  Menu,
  MenuContent,
  MenuItem,
  MenuTrigger,
  SelectChevron,
  cn,
  toolbarSelectClass,
  touchFeedback,
  type ActionMenuProps,
} from '@memohai/ui'
import type { BotSummary } from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared'

export interface SingleBotPickerProps {
  readonly bots: readonly BotSummary[]
  readonly selectedBotId: string | null
  readonly onSelectBot: (botId: string) => void
  readonly disabled?: boolean
  readonly trigger?: ActionMenuProps['trigger']
  readonly renderWeb?: ActionMenuProps['renderWeb']
}

export function SingleBotPicker({
  bots,
  selectedBotId,
  onSelectBot,
  disabled = false,
  trigger,
  renderWeb,
}: SingleBotPickerProps) {
  const m = useMessages()
  if (bots.length === 0) return null

  const currentBot =
    bots.find((item) => item.id === selectedBotId)
    ?? bots[0]
    ?? null

  if (!currentBot) return null

  return (
    <ActionMenu
      disabled={disabled}
      trigger={trigger ?? (
        <button
          {...touchFeedback}
          type="button"
          data-gaze-zone
          disabled={disabled}
          aria-label={m.chat_selectBot()}
          className={cn(toolbarSelectClass(), 'shrink-0 pl-1.5')}
        >
          <BotAvatar bot={currentBot} size={24} />
          <SelectChevron />
        </button>
      )}
      items={bots.map(bot => ({
        id: bot.id,
        label: bot.name.trim() || bot.id,
        checked: bot.id === currentBot.id,
        icon: <BotAvatar bot={bot} alt="" size={28} />,
        onSelect: () => onSelectBot(bot.id),
      }))}
      renderWeb={renderWeb ?? ((button, items) => (
        <Menu>
          <MenuTrigger render={button} />
          <MenuContent width="w-[240px]" align="start" sideOffset={8}>
            {items.map(item => (
              <MenuItem
                key={item.id}
                data-gaze-zone
                checked={item.checked}
                icon={item.icon}
                className="h-auto py-1.5"
                onClick={item.onSelect}
              >
                {item.label}
              </MenuItem>
            ))}
          </MenuContent>
        </Menu>
      ))}
    />
  )
}
