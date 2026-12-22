import { ChevronLeft, ChevronRight, Paperclip, Plug, Plus } from 'lucide-react'
import { useState } from 'react'
import {
  BottomSheetActionItem,
  Menu,
  MenuContent,
  MenuItem,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  cn,
  useIsMobileViewport,
  touchFeedback,
} from '@memohai/ui'
import { useServerCapabilitiesQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { ComposerMenu, type ComposerAnchor } from './ComposerMenu'
import { ConnectorMenu } from './ConnectorMenu'

export interface PlusMenuProps {
  readonly anchor: ComposerAnchor
  readonly botId: string
  readonly teamId?: string
  readonly disabled?: boolean
  readonly onPickFiles: () => void
  readonly onOpenAppsSettings?: () => void
}

export function PlusMenu({
  anchor,
  botId,
  teamId,
  disabled = false,
  onPickFiles,
  onOpenAppsSettings,
}: PlusMenuProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useChatPicker('attachments', isMobile)
  const normalizedBotId = botId.trim()

  const [showApps, setShowApps] = useState(false)
  const capabilities = useServerCapabilitiesQuery({ teamId, enabled: open && Boolean(onOpenAppsSettings) })
  const canBrowse = onOpenAppsSettings && normalizedBotId
    && !capabilities.isPlaceholderData && capabilities.data?.connectors
  const apps = canBrowse && (
    <ConnectorMenu
      key={normalizedBotId}
      botId={normalizedBotId}
      teamId={teamId}
      mobile={isMobile}
      onClose={() => setOpen(false)}
      onManage={onOpenAppsSettings}
    />
  )

  if (isMobile) {
    return (
      <ComposerMenu
        anchor={anchor}
        label={m.common_add()}
        disabled={disabled}
        trigger={<Plus size={22} strokeWidth={1.8} aria-hidden />}
        open={open}
        onOpenChange={next => {
          if (next) setShowApps(false)
          setOpen(next)
        }}
      >
        <div className="flex min-h-0 flex-col">
          {showApps && apps ? (
            <>
              <BottomSheetActionItem
                icon={<ChevronLeft size={18} aria-hidden="true" />}
                onClick={() => setShowApps(false)}
              >
                {m.chat_apps()}
              </BottomSheetActionItem>
              {apps}
            </>
          ) : (
            <>
              <BottomSheetActionItem
                icon={<Paperclip size={19} strokeWidth={1.7} aria-hidden="true" />}
                onClick={() => {
                  setOpen(false)
                  onPickFiles()
                }}
              >
                {m.chat_attachFiles()}
              </BottomSheetActionItem>

              {apps && (
                <BottomSheetActionItem
                  icon={<Plug size={19} strokeWidth={1.7} aria-hidden="true" />}
                  trailing={<ChevronRight size={16} aria-hidden="true" />}
                  onClick={() => setShowApps(true)}
                >
                  {m.chat_apps()}
                </BottomSheetActionItem>
              )}
            </>
          )}
        </div>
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

        {apps && (
          <MenuSubmenu>
            <MenuSubmenuTrigger
              className="h-9"
              icon={<Plug size={16} strokeWidth={1.65} aria-hidden="true" />}
            >
              {m.chat_apps()}
            </MenuSubmenuTrigger>
            <MenuSubmenuContent width="w-[280px]" className="flex max-h-[min(420px,var(--available-height))] flex-col">
              {apps}
            </MenuSubmenuContent>
          </MenuSubmenu>
        )}
      </MenuContent>
    </Menu>
  )
}
