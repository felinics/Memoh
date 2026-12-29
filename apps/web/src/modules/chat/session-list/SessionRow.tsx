import type { SessionGroupBy } from '@memohai/core/sidebar'
import { touchFeedback, Checkbox, IconButton, InlineInput, cn, useIsMobileViewport, useLongPress } from '@memohai/ui'
import { Ellipsis, Folder, Pin, PinOff } from 'lucide-react'
import { useRef, type CSSProperties, type MouseEvent, type PointerEvent } from 'react'
import { useLocale, useMessages } from '@/infra/i18n'
import { BotAvatar, SidebarText } from '@/shared'
import { formatRelativeTime } from '@/shared/format'
import type { SessionDropZone, SidebarSessionView } from './session-list-model'

export interface SessionRowProps {
  readonly item: SidebarSessionView
  readonly zone: SessionDropZone
  readonly sectionKey?: string
  readonly groupBy: SessionGroupBy
  readonly isSelected: boolean
  readonly isMultiSelectMode?: boolean
  readonly isChecked?: boolean
  readonly onToggleChecked?: (item: SidebarSessionView) => void
  readonly isEditing: boolean
  readonly isDragging: boolean
  readonly showDashedSlot?: boolean
  readonly isOverlay?: boolean
  readonly dragStyle?: CSSProperties
  readonly isMenuOpen?: boolean
  readonly isMoreMenuOpen?: boolean
  readonly compactList: boolean
  readonly showBotAvatar: boolean
  readonly onSelect: (botId: string, sessionId: string) => void
  readonly onTogglePin: (item: SidebarSessionView) => void
  readonly onCommitRename: (item: SidebarSessionView, nextTitle: string) => void
  readonly onCancelRename: () => void
  readonly onOpenMoreMenu: (item: SidebarSessionView, anchorEl: HTMLButtonElement) => void
  readonly onOpenContextMenu: (
    item: SidebarSessionView,
    clientX: number,
    clientY: number,
    returnFocusEl: HTMLButtonElement | null,
  ) => void
  readonly onLongPress?: (item: SidebarSessionView) => void
  readonly onPointerDownSession?: (
    item: SidebarSessionView,
    zone: SessionDropZone,
    sectionKey: string,
    event: PointerEvent<HTMLDivElement>,
  ) => void
}

export function SessionRow({
  item,
  zone,
  sectionKey = zone,
  groupBy,
  isSelected,
  isMultiSelectMode = false,
  isChecked = false,
  onToggleChecked,
  isEditing,
  isDragging,
  showDashedSlot = false,
  isOverlay = false,
  dragStyle,
  isMenuOpen = false,
  isMoreMenuOpen = false,
  compactList,
  showBotAvatar,
  onSelect,
  onTogglePin,
  onCommitRename,
  onCancelRename,
  onOpenMoreMenu,
  onOpenContextMenu,
  onLongPress,
  onPointerDownSession,
}: SessionRowProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const isMobile = useIsMobileViewport()
  const rowButtonRef = useRef<HTMLButtonElement>(null)
  const { pressing, handlers: longPressHandlers } = useLongPress({
    enabled: isMobile && !isEditing && !isOverlay && !isMultiSelectMode,
    onLongPress: () => onLongPress?.(item),
  })

  const actionsVisible = isMenuOpen
  const showUnreadDot = Boolean(item.unread && !isSelected)
  const showRunningLabel = item.isRunning
  const showProjectMeta = Boolean(!compactList && item.projectLabel && groupBy !== 'project')
  const showBotMeta = Boolean(!compactList && item.botName && groupBy !== 'bot')
  const relativeTimeLabel =
    !compactList && item.updatedAt > 0
      ? formatRelativeTime(new Date(item.updatedAt), { locale, m })
      : ''
  const showMetaLine = showProjectMeta || showBotMeta || Boolean(relativeTimeLabel)
  const compactTitleSize = 'text-[14.5px] leading-normal max-md:text-[13.5px] max-md:leading-5'
  const pinLabel = item.isPinned ? m.common_unpin() : m.common_pin()

  function handleContextMenu(event: MouseEvent<HTMLDivElement>) {
    if (isOverlay) return
    if (isMultiSelectMode) {
      event.preventDefault()
      return
    }
    if (isMobile) {
      longPressHandlers.onContextMenu(event)
      event.preventDefault()
      return
    }
    if (isEditing) return
    event.preventDefault()
    onOpenContextMenu(item, event.clientX, event.clientY, rowButtonRef.current)
  }

  function handlePointerDown(event: PointerEvent<HTMLDivElement>) {
    if (isOverlay || isMultiSelectMode) return
    if (isMobile) {
      longPressHandlers.onPointerDown(event)
      return
    }
    onPointerDownSession?.(item, zone, sectionKey, event)
  }

  return (
    <div
      data-row={isOverlay ? undefined : item.id}
      data-zone={isOverlay ? undefined : zone}
      data-section-key={isOverlay ? undefined : sectionKey}
      style={dragStyle}
      onContextMenu={handleContextMenu}
      onPointerDown={handlePointerDown}
      onPointerMove={isMobile && !isOverlay ? longPressHandlers.onPointerMove : undefined}
      onPointerUp={isMobile && !isOverlay ? longPressHandlers.onPointerUp : undefined}
      onPointerCancel={isMobile && !isOverlay ? longPressHandlers.onPointerCancel : undefined}
      onClickCapture={isMobile && !isOverlay ? longPressHandlers.onClickCapture : undefined}
      className={cn(
        'group/row relative flex w-full min-w-0 items-center gap-1.5 overflow-hidden rounded-xl pr-2.5 select-none',
        isOverlay
          ? 'pointer-events-none'
          : isDragging
            ? 'pointer-events-none'
            : (isMultiSelectMode ? isChecked : isSelected)
              ? 'bg-rail-selected ring-1 ring-inset ring-rail-selected-ring'
              : actionsVisible || isEditing
                ? 'bg-rail-hover'
                : 'hover:bg-rail-hover has-[:focus-visible]:bg-rail-hover',
        pressing && 'scale-[0.985] transition-transform duration-100',
      )}
    >
      {isDragging && showDashedSlot && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-0 rounded-xl border border-dashed border-line-strong/60"
        />
      )}
      {isEditing ? (
        <div className={cn('min-w-0 flex-1 pl-2.5', compactList ? 'py-[7px] max-md:py-[5px]' : 'py-2')}>
          <InlineInput
            defaultValue={item.rawTitle || item.title}
            aria-label={m.chat_renameSession()}
            selectOnMount
            trim
            onCommit={(nextTitle) => onCommitRename(item, nextTitle)}
            onCancel={onCancelRename}
            className={cn(
              'p-0 font-normal text-sidebar-ink',
              compactList ? ['md:block', compactTitleSize] : 'text-[14px] leading-5',
            )}
          />
        </div>
      ) : (
        <>
          {isMultiSelectMode && (
            <span
              aria-hidden="true"
              onClick={() => {
                if (!isOverlay && !isDragging) onToggleChecked?.(item)
              }}
              className="flex shrink-0 cursor-pointer items-center self-stretch pl-2.5"
            >
              <Checkbox
                checked={isChecked}
                tabIndex={-1}
                className={isChecked ? 'pointer-events-none' : 'pointer-events-none group-hover/row:border-ink-3'}
              />
            </span>
          )}
          <button
            {...touchFeedback}
            ref={rowButtonRef}
            type="button"
            role={isMultiSelectMode ? 'checkbox' : undefined}
            tabIndex={isOverlay || isDragging ? -1 : undefined}
            onClick={() => {
              if (isOverlay || isDragging) return
              if (isMultiSelectMode) onToggleChecked?.(item)
              else onSelect(item.botId, item.id)
            }}
            aria-current={isSelected && !isMultiSelectMode && !isOverlay ? 'page' : undefined}
            aria-checked={isMultiSelectMode ? isChecked : undefined}
            className={cn(
              isMultiSelectMode ? 'min-w-0 flex-1 overflow-hidden pl-1.5 text-left outline-none' : 'min-w-0 flex-1 overflow-hidden pl-2.5 text-left outline-none',
              compactList ? 'py-[7px] max-md:py-2' : 'py-2 max-md:py-2.5',
              isDragging && 'opacity-0',
            )}
          >
            <div className="flex min-w-0 items-center gap-1.5">
              <span
                className={cn(
                  'min-w-0 truncate font-normal text-sidebar-ink',
                  compactList ? compactTitleSize : 'text-[14px] leading-5',
                )}
              >
                <SidebarText variant="session">{item.title}</SidebarText>
              </span>
              {showBotAvatar && item.bot && (
                <BotAvatar bot={item.bot} size={16} />
              )}
            </div>
            {showMetaLine && (
              <div className="mt-0.5 flex min-w-0 items-center gap-x-2.5 text-[12px] leading-4 text-ink-3">
                {showProjectMeta && (
                  <span className="inline-flex min-w-0 items-center gap-1 truncate">
                    <Folder size={11.5} strokeWidth={1.65} className="shrink-0" aria-hidden="true" />
                    <span className="truncate">{item.projectLabel}</span>
                  </span>
                )}
                {showBotMeta && <span className="min-w-0 truncate">{item.botName}</span>}
                {relativeTimeLabel && <span className="shrink-0">{relativeTimeLabel}</span>}
              </div>
            )}
          </button>

          {!isMultiSelectMode && (showRunningLabel || showUnreadDot) && (
            <span
              className={cn(
                'shrink-0 items-center gap-1.5',
                isDragging && 'opacity-0',
                isMobile || isOverlay
                  ? 'inline-flex'
                  : actionsVisible
                    ? 'hidden'
                    : 'inline-flex [@media(hover:hover)]:group-hover/row:hidden group-has-[:focus-visible]/row:hidden',
              )}
            >
              {showRunningLabel && (
                <span className="text-[11.5px] leading-4 text-ink-3">
                  {m.chat_process_phase_run_ing()}
                </span>
              )}
              {showUnreadDot && (
                <span className="grid w-4 shrink-0 place-items-center">
                  <span className="size-1.5 rounded-full bg-accent" aria-hidden="true" />
                </span>
              )}
            </span>
          )}

          {!isMobile && !isOverlay && !isMultiSelectMode && (
            <div
              data-session-row-actions=""
              className={cn(
                '-my-1 -mr-1 shrink-0 items-center gap-0.5',
                isDragging
                  ? 'hidden'
                  : actionsVisible
                    ? 'flex'
                    : 'hidden group-hover/row:flex group-has-[:focus-visible]/row:flex [@media(hover:none)]:flex',
              )}
            >
              <IconButton
                label={pinLabel}
                title={pinLabel}
                tip={false}
                size="xs"
                quiet={!item.isPinned}
                onClick={() => onTogglePin(item)}
                className={cn(
                  'rounded-md transition-none [@media(hover:none)]:hidden',
                  item.isPinned && 'text-ink',
                )}
              >
                {item.isPinned ? (
                  <PinOff size={13.5} strokeWidth={1.7} />
                ) : (
                  <Pin size={13.5} strokeWidth={1.7} />
                )}
              </IconButton>

              <IconButton
                label={m.chat_sessionActions()}
                title={m.chat_actions_more()}
                tip={false}
                size="xs"
                quiet
                active={isMoreMenuOpen}
                aria-haspopup="menu"
                aria-expanded={isMoreMenuOpen}
                onClick={(event) => onOpenMoreMenu(item, event.currentTarget)}
                className="rounded-md transition-none [@media(hover:none)]:size-7"
              >
                <Ellipsis size={14} strokeWidth={1.8} />
              </IconButton>
            </div>
          )}
        </>
      )}
    </div>
  )
}
