import {
  ActionSheet,
  CollapsibleSectionHeader,
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuSeparator,
  ContextMenuTrigger,
  IconButton,
  InlineInput,
  Menu,
  MenuContent,
  MenuItem,
  MenuSeparator,
  MenuTrigger,
  TextEditBottomSheet,
  cn,
  createReturnFocusOnKeyboard,
  useIsMobileViewport,
  useLongPress,
} from '@memohai/ui'
import {
  ChevronsDownUp,
  ChevronsUpDown,
  Ellipsis,
  Pencil,
  Ungroup,
} from 'lucide-react'
import { useRef, useState, type DragEvent } from 'react'
import { useMessages } from '@/infra/i18n'
import { writeBotDragTransfer } from './bot-drag'

export interface BotGroupHeaderProps {
  readonly groupId: string
  readonly name: string
  readonly botCount: number
  readonly collapsed: boolean
  readonly contentId: string
  readonly isSystem?: boolean
  readonly isRenaming?: boolean
  readonly isDropInto?: boolean
  readonly onToggle: () => void
  readonly onStartRename?: () => void
  readonly onCommitRename?: (nextName: string) => void
  readonly onCancelRename?: () => void
  readonly onUngroup?: () => void
  readonly onDragStartGroup?: (groupId: string) => void
}

export function BotGroupHeader({
  groupId,
  name,
  botCount,
  collapsed,
  contentId,
  isSystem = false,
  isRenaming = false,
  isDropInto = false,
  onToggle,
  onStartRename,
  onCommitRename,
  onCancelRename,
  onUngroup,
  onDragStartGroup,
}: BotGroupHeaderProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [menuOpen, setMenuOpen] = useState(false)
  const [moreMenuOpen, setMoreMenuOpen] = useState(false)
  const [mobileSheetOpen, setMobileSheetOpen] = useState(false)
  const [mobileRenameOpen, setMobileRenameOpen] = useState(false)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const moreButtonRef = useRef<HTMLButtonElement>(null)
  const skipFocusRestoreRef = useRef(false)

  const { pressing, handlers: longPressHandlers } = useLongPress({
    enabled: isMobile && !isRenaming,
    onLongPress: () => setMobileSheetOpen(true),
  })

  const canDrag = !isMobile && !isSystem && !isRenaming

  function handleRequestRename() {
    skipFocusRestoreRef.current = true
    setMenuOpen(false)
    setMoreMenuOpen(false)
    onStartRename?.()
  }

  function handleFinalFocus(closeType: string): boolean | HTMLElement {
    return createReturnFocusOnKeyboard(triggerRef, {
      skipRef: skipFocusRestoreRef,
    })(closeType)
  }

  function handleMoreMenuFinalFocus(closeType: string): boolean | HTMLElement {
    return createReturnFocusOnKeyboard(moreButtonRef, {
      skipRef: skipFocusRestoreRef,
    })(closeType)
  }

  function handleDragStart(event: DragEvent<HTMLButtonElement>) {
    if (!canDrag) return
    event.stopPropagation()
    setMenuOpen(false)
    setMoreMenuOpen(false)
    writeBotDragTransfer(event, { kind: 'group', groupId })
    onDragStartGroup?.(groupId)
  }

  if (isMobile) {
    return (
      <>
        <div
          data-bot-group={groupId}
          onPointerDown={longPressHandlers.onPointerDown}
          onPointerMove={longPressHandlers.onPointerMove}
          onPointerUp={longPressHandlers.onPointerUp}
          onPointerCancel={longPressHandlers.onPointerCancel}
          onClickCapture={longPressHandlers.onClickCapture}
          onContextMenu={(event) => {
            longPressHandlers.onContextMenu(event)
            event.preventDefault()
          }}
          className="relative"
        >
          <CollapsibleSectionHeader
            label={name}
            collapsed={collapsed}
            contentId={contentId}
            variant="group"
            dataHeaderId={`bot-group:${groupId}`}
            buttonRef={triggerRef}
            draggable={false}
            highlighted={mobileSheetOpen || pressing}
            isDropInto={false}
            className="min-h-9"
            meta={
              collapsed ? (
                <span className="text-[12px] text-ink-3 tabular-nums">{botCount}</span>
              ) : undefined
            }
            onToggle={onToggle}
          />
        </div>

        <ActionSheet
          open={mobileSheetOpen}
          onOpenChange={setMobileSheetOpen}
          title={name}
          items={[
            {
              id: 'toggle',
              label: collapsed ? m.v15_botGroups_expandGroup() : m.v15_botGroups_collapseGroup(),
              icon: collapsed ? <ChevronsUpDown size={19} strokeWidth={1.7} /> : <ChevronsDownUp size={19} strokeWidth={1.7} />,
              onSelect: onToggle,
            },
            !isSystem && {
              id: 'rename',
              label: m.common_rename(),
              icon: <Pencil size={19} strokeWidth={1.7} />,
              onSelect: () => setMobileRenameOpen(true),
            },
            !isSystem && {
              id: 'ungroup',
              label: m.v15_botGroups_ungroup(),
              icon: <Ungroup size={19} strokeWidth={1.7} />,
              separate: true,
              onSelect: () => onUngroup?.(),
            },
          ]}
        />

        {!isSystem && (
          <TextEditBottomSheet
            open={mobileRenameOpen}
            onOpenChange={setMobileRenameOpen}
            title={m.v15_botGroups_renameGroup()}
            value={name}
            placeholder={m.v15_botGroups_groupName()}
            cancelLabel={m.common_cancel()}
            saveLabel={m.common_save()}
            onSave={(nextName) => onCommitRename?.(nextName)}
          />
        )}
      </>
    )
  }

  return (
    <ContextMenu
      open={menuOpen}
      onOpenChange={(nextOpen) => {
        if (nextOpen) setMoreMenuOpen(false)
        setMenuOpen(nextOpen)
      }}
      disabled={isRenaming && !menuOpen}
    >
      <ContextMenuTrigger
        data-bot-group={groupId}
        className="relative"
      >
        {isRenaming ? (
          <div className="flex h-7 w-full items-center justify-between gap-2 rounded-lg bg-rail-hover px-2.5 text-ink">
            <InlineInput
              defaultValue={name}
              selectOnMount
              autoFocus
              aria-label={m.v15_botGroups_renameGroup()}
              placeholder={m.v15_botGroups_groupName()}
              className="min-w-0 flex-1 p-0 text-[12.5px] font-medium text-ink"
              onCommit={(next) => onCommitRename?.(next)}
              onCancel={onCancelRename}
            />
            {collapsed && (
              <span className="shrink-0 text-[12px] text-ink-3 tabular-nums" aria-hidden="true">
                {botCount}
              </span>
            )}
          </div>
        ) : (
          <CollapsibleSectionHeader
            label={name}
            collapsed={collapsed}
            contentId={contentId}
            variant="group"
            dataHeaderId={`bot-group:${groupId}`}
            buttonRef={triggerRef}
            draggable={canDrag}
            highlighted={menuOpen || moreMenuOpen}
            isDropInto={isDropInto}
            className="group/header"
            buttonClassName={
              !isSystem
                ? cn(
                    'pr-2.5 group-hover/header:pr-1 group-has-[:focus-visible]/header:pr-1 [@media(hover:none)]:pr-1',
                    (menuOpen || moreMenuOpen) && 'pr-1',
                  )
                : undefined
            }
            meta={
              collapsed ? (
                <span className="text-[12px] text-ink-3 tabular-nums">{botCount}</span>
              ) : undefined
            }
            actions={
              !isSystem ? (
                <span
                  className={cn(
                    'items-center',
                    moreMenuOpen
                      ? 'flex'
                      : 'hidden group-hover/header:flex group-has-[:focus-visible]/header:flex [@media(hover:none)]:flex',
                  )}
                >
                  <Menu
                    open={moreMenuOpen}
                    onOpenChange={(nextOpen) => {
                      if (nextOpen) setMenuOpen(false)
                      setMoreMenuOpen(nextOpen)
                    }}
                  >
                    <MenuTrigger
                      render={
                        <IconButton
                          ref={moreButtonRef}
                          label={m.common_actions()}
                          title={m.chat_actions_more()}
                          tip={false}
                          size="xs"
                          quiet
                          active={moreMenuOpen}
                          className="rounded-md transition-none [@media(hover:none)]:size-7"
                        >
                          <Ellipsis size={14} strokeWidth={1.8} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                    <MenuContent
                      side="bottom"
                      align="end"
                      sideOffset={4}
                      width="w-[172px]"
                      finalFocus={handleMoreMenuFinalFocus}
                    >
                      <MenuItem
                        icon={<Pencil size={15} strokeWidth={1.65} />}
                        onClick={handleRequestRename}
                      >
                        {m.common_rename()}
                      </MenuItem>
                      <MenuSeparator />
                      <MenuItem
                        icon={<Ungroup size={15} strokeWidth={1.65} />}
                        onClick={() => onUngroup?.()}
                      >
                        {m.v15_botGroups_ungroup()}
                      </MenuItem>
                    </MenuContent>
                  </Menu>
                </span>
              ) : undefined
            }
            onToggle={onToggle}
            onDragStart={handleDragStart}
          />
        )}
      </ContextMenuTrigger>

      <ContextMenuContent width="w-[172px]" finalFocus={handleFinalFocus}>
        <ContextMenuItem
          icon={
            collapsed ? (
              <ChevronsUpDown size={15} strokeWidth={1.65} />
            ) : (
              <ChevronsDownUp size={15} strokeWidth={1.65} />
            )
          }
          onClick={onToggle}
        >
          {collapsed ? m.v15_botGroups_expandGroup() : m.v15_botGroups_collapseGroup()}
        </ContextMenuItem>

        {!isSystem && (
          <>
            <ContextMenuItem
              icon={<Pencil size={15} strokeWidth={1.65} />}
              onClick={handleRequestRename}
            >
              {m.common_rename()}
            </ContextMenuItem>
            <ContextMenuSeparator />
            <ContextMenuItem
              icon={<Ungroup size={15} strokeWidth={1.65} />}
              onClick={() => onUngroup?.()}
            >
              {m.v15_botGroups_ungroup()}
            </ContextMenuItem>
          </>
        )}
      </ContextMenuContent>
    </ContextMenu>
  )
}
