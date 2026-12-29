import { buildLayoutSessionKey } from '@memohai/core/sidebar'
import { Button, ConfirmDialog } from '@memohai/ui'
import { useContext } from 'react'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { useMessages } from '@/infra/i18n'
import type { SidebarSessionView } from './session-list-model'

export interface SessionSelectionBarProps {
  readonly items: readonly SidebarSessionView[]
  readonly isPending: boolean
  readonly progress: { readonly completed: number; readonly total: number } | null
  readonly openConfirm: boolean
  readonly onOpenConfirmChange: (open: boolean) => void
  readonly onCancel: () => void
  readonly onConfirm: () => void
}

function previewTitle(title: string) {
  const chars = Array.from(title)
  return chars.length > 32 ? `${chars.slice(0, 20).join('')}…${chars.slice(-8).join('')}` : title
}

export function SessionSelectionBar({
  items,
  isPending,
  progress,
  openConfirm,
  onOpenConfirmChange,
  onCancel,
  onConfirm,
}: SessionSelectionBarProps) {
  const m = useMessages()
  const { hasChanges } = useContext(FileEditGuard)
  const dirty = items.some(item => hasChanges(buildLayoutSessionKey(item.botId, item.id)))
  const titlePreview = items.map(item => previewTitle(item.title)).join('、')

  return (
    <div
      data-session-selection-bar=""
      className="sticky top-0 z-10 mb-2 flex items-center justify-between rounded-xl bg-rail px-2.5 py-2 ring-1 ring-inset ring-line"
    >
      <span className="min-w-0 truncate text-[13px] font-medium text-sidebar-ink">
        {m.chat_selectedSessions({ count: items.length })}
      </span>
      <div className="flex shrink-0 items-center gap-1">
        <Button size="xs" variant="ghost" disabled={isPending} onClick={onCancel}>
          {m.common_cancel()}
        </Button>
        <Button
          size="xs"
          variant="danger"
          disabled={isPending || items.length === 0}
          onClick={() => onOpenConfirmChange(true)}
        >
          {m.common_delete()}
        </Button>
      </div>
      <ConfirmDialog
        open={openConfirm}
        onOpenChange={(nextOpen) => {
          if (isPending && !nextOpen) return
          onOpenConfirmChange(nextOpen)
        }}
        title={m.chat_deleteSession()}
        description={[
          m.chat_deleteSessionsConfirm({ count: items.length }),
          dirty && m.chat_unsaved_files(),
        ].filter(Boolean).join(' ')}
        detail={isPending && progress ? `${m.chat_deleteSessions()} · ${progress.completed} / ${progress.total}` : titlePreview}
        cancelLabel={m.common_cancel()}
        confirmLabel={m.common_delete()}
        loading={isPending}
        disabled={isPending}
        cancelDisabled={isPending}
        onConfirm={onConfirm}
      />
    </div>
  )
}
