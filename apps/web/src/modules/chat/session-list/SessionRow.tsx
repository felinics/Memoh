import { touchFeedback, IconButton, cn, useIsMobileViewport, useLongPress } from '@memohai/ui'
import { Ellipsis, Pin, PinOff } from 'lucide-react'
import { useRef, type CSSProperties, type MouseEvent, type PointerEvent } from 'react'
import { useLocale, useMessages } from '@/infra/i18n'
import { SidebarText } from '@/shared'
import { formatRelativeTime } from '@/shared/format'
import type { SessionDropZone, SidebarSessionView } from './session-list-model'

export interface SessionRowProps {
  readonly item: SidebarSessionView
  readonly zone: SessionDropZone
  readonly sectionKey?: string
  readonly isSelected: boolean
  readonly isDragging: boolean
  readonly showDashedSlot?: boolean
  readonly isOverlay?: boolean
  readonly dragStyle?: CSSProperties
  readonly isMenuOpen?: boolean
  readonly isMoreMenuOpen?: boolean
  readonly compactList: boolean
  readonly onSelect: (botId: string, sessionId: string) => void
  readonly onTogglePin: (item: SidebarSessionView) => void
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
  isSelected,
  isDragging,
  showDashedSlot = false,
  isOverlay = false,
  dragStyle,
  isMenuOpen = false,
  isMoreMenuOpen = false,
  compactList,
  onSelect,
  onTogglePin,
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
    enabled: isMobile && !isOverlay,
    onLongPress: () => onLongPress?.(item),
  })

  const actionsVisible = isMenuOpen
  const showRunningLabel = item.isRunning
  const relativeTimeLabel =
    !compactList && item.updatedAt > 0
      ? formatRelativeTime(new Date(item.updatedAt), { locale, m })
      : ''
  const compactTitleSize = 'text-[14.5px] leading-normal max-md:text-[13.5px] max-md:leading-5'
  const pinLabel = item.isPinned ? m.common_unpin() : m.common_pin()

  function handleContextMenu(event: MouseEvent<HTMLDivElement>) {
    if (isOverlay) return
    if (isMobile) {
      longPressHandlers.onContextMenu(event)
      event.preventDefault()
      return
    }
    event.preventDefault()
    onOpenContextMenu(item, event.clientX, event.clientY, rowButtonRef.current)
  }

  function handlePointerDown(event: PointerEvent<HTMLDivElement>) {
    if (isOverlay) return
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
            : isSelected
              ? 'bg-rail-selected ring-1 ring-inset ring-rail-selected-ring'
              : actionsVisible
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
      <button
        {...touchFeedback}
        ref={rowButtonRef}
        type="button"
        tabIndex={isOverlay || isDragging ? -1 : undefined}
        onClick={() => {
          if (!isOverlay && !isDragging) {
            onSelect(item.botId, item.id)
          }
        }}
        aria-current={isSelected && !isOverlay ? 'page' : undefined}
        className={cn(
          'min-w-0 flex-1 overflow-hidden pl-2.5 text-left outline-none',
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
          {item.session.archived && <span className="shrink-0 text-xs text-ink-3">{m.chat_session_archived()}</span>}
        </div>
        {relativeTimeLabel && (
          <div className="mt-0.5 flex min-w-0 items-center gap-x-2.5 text-[12px] leading-4 text-ink-3">
            {relativeTimeLabel}
          </div>
        )}
      </button>

      {showRunningLabel && (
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
          <span className="text-[11.5px] leading-4 text-ink-3">
            {m.chat_process_phase_run_ing()}
          </span>
        </span>
      )}

      {!isMobile && !isOverlay && (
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
          {!item.session.archived && <IconButton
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
          </IconButton>}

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
    </div>
  )
}
