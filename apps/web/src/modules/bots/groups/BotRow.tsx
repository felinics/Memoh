import { touchFeedback, IconButton, InlineInput, Tooltip, cn, useIsMobileViewport, useLongPress } from '@memohai/ui'
import { Ellipsis } from 'lucide-react'
import { useRef, type CSSProperties, type MouseEvent, type PointerEvent } from 'react'
import type { BotSummary } from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar, SidebarText } from '@/shared'

export type BotRowData = BotSummary

export interface BotRowProps {
  readonly compact?: boolean
  readonly bot: BotRowData
  readonly preview?: string
  readonly unreadCount?: number
  readonly active?: boolean
  readonly isRenaming?: boolean
  readonly isMenuOpen?: boolean
  readonly isMoreMenuOpen?: boolean
  readonly currentGroupId: string | null
  readonly sectionId?: string
  readonly isMergeTarget?: boolean
  readonly isDragging?: boolean
  readonly showDashedSlot?: boolean
  readonly isOverlay?: boolean
  readonly dragStyle?: CSSProperties
  readonly onSelect: (botId: string) => void
  readonly onCommitRename: (botId: string, nextName: string) => void
  readonly onCancelRename: () => void
  readonly onOpenMoreMenu: (
    botId: string,
    currentGroupId: string | null,
    anchorEl: HTMLButtonElement,
  ) => void
  readonly onOpenContextMenu: (
    botId: string,
    currentGroupId: string | null,
    clientX: number,
    clientY: number,
    returnFocusEl: HTMLButtonElement | null,
  ) => void
  readonly onLongPress?: (botId: string, currentGroupId: string | null) => void
  readonly onPointerDownBot?: (
    botId: string,
    sectionId: string,
    event: PointerEvent<HTMLDivElement>,
  ) => void
}

export function BotRow({
  compact = false,
  bot,
  preview,
  unreadCount = 0,
  active = false,
  isRenaming = false,
  isMenuOpen = false,
  isMoreMenuOpen = false,
  currentGroupId,
  sectionId = '__flat__',
  isMergeTarget = false,
  isDragging = false,
  showDashedSlot = false,
  isOverlay = false,
  dragStyle,
  onSelect,
  onCommitRename,
  onCancelRename,
  onOpenMoreMenu,
  onOpenContextMenu,
  onLongPress,
  onPointerDownBot,
}: BotRowProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const triggerRef = useRef<HTMLButtonElement>(null)
  const { pressing, handlers: longPressHandlers } = useLongPress({
    enabled: isMobile && !isRenaming && !isOverlay,
    onLongPress: () => onLongPress?.(bot.id, currentGroupId),
  })

  const previewText = preview?.trim() ?? ''
  const previewLine = previewText && (
    <div className="truncate text-[13px] text-ink-3">
      <SidebarText variant="preview">{previewText}</SidebarText>
    </div>
  )
  const showUnread = unreadCount > 0 && !active && !isMergeTarget
  const compactLabel = showUnread ? `${bot.name} (${unreadCount})` : bot.name

  function handleContextMenu(event: MouseEvent<HTMLDivElement>) {
    if (isOverlay) return
    if (isMobile) {
      longPressHandlers.onContextMenu(event)
      event.preventDefault()
      return
    }
    if (isRenaming) return
    event.preventDefault()
    onOpenContextMenu(bot.id, currentGroupId, event.clientX, event.clientY, triggerRef.current)
  }

  function handlePointerDown(event: PointerEvent<HTMLDivElement>) {
    if (isOverlay) return
    if (isMobile) {
      longPressHandlers.onPointerDown(event)
      return
    }
    if (!compact) onPointerDownBot?.(bot.id, sectionId, event)
  }

  const rowSurfaceClass = cn(
    'bot-row-surface group/row flex min-h-[58px] w-full min-w-0 items-center gap-2 overflow-hidden rounded-xl pr-2.5 select-none transition-none',
    isOverlay || isDragging
      ? ''
      : isMergeTarget
        ? 'bg-rail-hover ring-1 ring-inset ring-accent/70'
        : active
          ? 'bg-rail-selected ring-1 ring-inset ring-rail-selected-ring'
          : isMenuOpen || isRenaming
            ? 'bg-rail-hover'
            : 'hover:bg-rail-hover has-[:focus-visible]:bg-rail-hover',
    pressing && 'scale-[0.985] transition-transform duration-100',
  )

  return (
    <div
      data-bot-row={isOverlay ? undefined : bot.id}
      data-bot-section={isOverlay ? undefined : sectionId}
      data-gaze-zone={isOverlay ? undefined : ''}
      style={dragStyle}
      onContextMenu={handleContextMenu}
      onPointerDown={handlePointerDown}
      onPointerMove={isMobile && !isOverlay ? longPressHandlers.onPointerMove : undefined}
      onPointerUp={isMobile && !isOverlay ? longPressHandlers.onPointerUp : undefined}
      onPointerCancel={isMobile && !isOverlay ? longPressHandlers.onPointerCancel : undefined}
      onClickCapture={isMobile && !isOverlay ? longPressHandlers.onClickCapture : undefined}
      className={cn(
        'relative block w-full min-w-0 rounded-xl',
        (isOverlay || isDragging) && 'pointer-events-none',
      )}
    >
      {isDragging && showDashedSlot && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-0 rounded-xl border border-dashed border-line-strong/60"
        />
      )}

      {isRenaming ? (
        <div className={cn(rowSurfaceClass, 'gap-2.5 py-2 pl-2.5')}>
          <BotAvatar bot={bot} size={36} />
          <div className="min-w-0 flex-1 overflow-hidden">
            <InlineInput
              defaultValue={bot.name}
              selectOnMount
              autoFocus
              aria-label={m.common_rename()}
              className="p-0 text-[15px] font-medium text-ink"
              onCommit={(next) => onCommitRename(bot.id, next)}
              onCancel={onCancelRename}
            />
            {previewLine}
          </div>
        </div>
      ) : (
        <div className={cn(rowSurfaceClass, isDragging && 'opacity-0')}>
          <Tooltip label={compactLabel} side="right" disabled={!compact} render={
            <button
              {...touchFeedback}
              ref={triggerRef}
              aria-label={compact ? compactLabel : undefined}
              type="button"
              tabIndex={isOverlay || isDragging ? -1 : undefined}
              aria-current={active && !isOverlay ? 'page' : undefined}
              onClick={() => {
                if (!isOverlay && !isDragging) {
                  onSelect(bot.id)
                }
              }}
              className="flex min-h-[58px] min-w-0 flex-1 items-center gap-2.5 overflow-hidden py-2 pl-2.5 text-left outline-none"
            >
              <BotAvatar bot={bot} size={36} />
              <div className="bot-row-label min-w-0 flex-1 overflow-hidden">
                <div className="truncate text-[15px] font-medium text-ink">
                  <SidebarText variant="bot">{bot.name}</SidebarText>
                </div>
                {previewLine}
              </div>
            </button>
          } />

          {showUnread && (
            <span
              className={cn(
                'bot-row-unread grid w-4 shrink-0 place-items-center',
                !compact && !isMobile && !isOverlay && (isMenuOpen
                  ? 'hidden'
                  : 'group-hover/row:hidden group-has-[:focus-visible]/row:hidden'),
              )}
            >
              <span
                className="size-1.5 rounded-full bg-accent"
                aria-label={`${unreadCount}`}
              />
            </span>
          )}

          {!compact && !isMobile && !isOverlay && !isMergeTarget && (
            <div
              data-bot-row-actions=""
              className={cn(
                'mr-[7px] shrink-0 items-center [@media(hover:none)]:mr-[5px]',
                isMenuOpen
                  ? 'flex'
                  : 'hidden group-hover/row:flex group-has-[:focus-visible]/row:flex [@media(hover:none)]:flex',
              )}
            >
              <IconButton
                label={m.common_actions()}
                title={m.chat_actions_more()}
                tip={false}
                size="xs"
                quiet
                active={isMoreMenuOpen}
                aria-haspopup="menu"
                aria-expanded={isMoreMenuOpen}
                onClick={(event) => onOpenMoreMenu(bot.id, currentGroupId, event.currentTarget)}
                className="rounded-md transition-none [@media(hover:none)]:size-7"
              >
                <Ellipsis size={14} strokeWidth={1.8} aria-hidden="true" />
              </IconButton>
            </div>
          )}
        </div>
      )}

      {isMergeTarget && !isOverlay && (
        <span
          aria-hidden="true"
          className="pointer-events-none absolute top-2 right-2.5 z-10 rounded-md bg-surface px-1.5 py-0.5 text-[11px] font-medium text-accent"
        >
          {m.v15_botGroups_newGroup()}
        </span>
      )}
    </div>
  )
}
