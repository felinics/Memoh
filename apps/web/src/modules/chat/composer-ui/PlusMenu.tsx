import type { ReactNode } from 'react'
import { Paperclip, Plus } from 'lucide-react'
import {
  BottomSheetActionItem,
  Menu,
  MenuContent,
  MenuItem,
  MenuTrigger,
  cn,
  useIsMobileViewport,
  touchFeedback,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { ComposerMenu, type ComposerAnchor } from './ComposerMenu'

interface PlusMenuProps {
  readonly anchor: ComposerAnchor
  readonly welcome: boolean
  readonly disabled: boolean
  readonly workspace?: ReactNode
  readonly onPickFiles: () => void
}

export function PlusMenu({ anchor, welcome, disabled, workspace, onPickFiles }: PlusMenuProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useChatPicker('attachments', isMobile)

  if (isMobile) {
    return (
      <ComposerMenu
        anchor={anchor}
        side={welcome ? 'bottom' : 'top'}
        label={m.common_add()}
        disabled={disabled && !workspace}
        trigger={<Plus size={22} strokeWidth={1.8} aria-hidden />}
        open={open}
        onOpenChange={setOpen}
      >
        <BottomSheetActionItem
          disabled={disabled}
          icon={<Paperclip size={19} strokeWidth={1.7} aria-hidden="true" />}
          onClick={() => {
            setOpen(false)
            onPickFiles()
          }}
        >
          {m.chat_attachFiles()}
        </BottomSheetActionItem>
        {workspace}
      </ComposerMenu>
    )
  }

  return (
    <Menu open={open} onOpenChange={setOpen}>
      <MenuTrigger
        render={
          <button
            {...touchFeedback}
            type="button"
            disabled={disabled}
            aria-label={m.common_add()}
            className={cn(
              'grid shrink-0 place-items-center rounded-full text-ink/75 outline-none transition-[background-color,color,scale] duration-150 ease-[var(--ease-out-expo)] hover:bg-press hover:text-ink focus-visible:bg-press focus-visible:text-ink active:scale-[0.974] data-[popup-open]:bg-press data-[popup-open]:text-ink disabled:pointer-events-none disabled:opacity-40',
              'size-[34px]',
            )}
          />
        }
      >
        <Plus size={19} strokeWidth={1.7} aria-hidden="true" />
      </MenuTrigger>

      <MenuContent width="w-[224px]" align="start" sideOffset={8}>
        <MenuItem
          className="h-9"
          icon={<Paperclip size={16} strokeWidth={1.65} aria-hidden="true" />}
          onClick={onPickFiles}
        >
          {m.chat_attachFiles()}
        </MenuItem>
      </MenuContent>
    </Menu>
  )
}
