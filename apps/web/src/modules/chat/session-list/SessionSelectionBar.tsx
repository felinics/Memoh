import { Button, ConfirmDialog } from '@memohai/ui'
import { useLocale, useMessages } from '@/infra/i18n'
import type { BatchDeleteSessionItem } from './session-selection-model'

export interface BatchDeleteDialogSnapshot {
  readonly targets: readonly BatchDeleteSessionItem[]
  readonly titles: readonly string[]
  readonly dirty: boolean
}

export interface SessionSelectionBarProps {
  readonly count: number
  readonly isPending: boolean
  readonly onCancel: () => void
  readonly onRequestDelete: () => void
}

export interface SessionBatchDeleteDialogProps {
  readonly open: boolean
  readonly snapshot: BatchDeleteDialogSnapshot | null
  readonly isPending: boolean
  readonly progress: { readonly completed: number; readonly total: number } | null
  readonly onOpenChange: (open: boolean) => void
  readonly onConfirm: () => void
}

function previewTitle(title: string) {
  const chars = Array.from(title)
  return chars.length > 32 ? `${chars.slice(0, 20).join('')}…${chars.slice(-8).join('')}` : title
}

function formatTitlePreview(titles: readonly string[], locale: string): string {
  const separator = locale.startsWith('zh') || locale.startsWith('ja') ? '、' : ', '
  return titles.map(previewTitle).join(separator)
}

export function SessionSelectionBar({
  count,
  isPending,
  onCancel,
  onRequestDelete,
}: SessionSelectionBarProps) {
  const m = useMessages()

  return (
    <div
      data-session-selection-bar=""
      className="sticky top-0 z-10 mb-2 flex items-center justify-between rounded-xl bg-rail px-2.5 py-2 ring-1 ring-inset ring-line"
    >
      <span className="min-w-0 truncate text-[13px] font-medium text-sidebar-ink">
        {m.chat_selectedSessions({ count })}
      </span>
      <div className="flex shrink-0 items-center gap-1">
        <Button size="xs" variant="ghost" disabled={isPending} onClick={onCancel}>
          {m.common_cancel()}
        </Button>
        <Button
          size="xs"
          variant="danger"
          disabled={isPending || count === 0}
          onClick={onRequestDelete}
        >
          {m.common_delete()}
        </Button>
      </div>
    </div>
  )
}

export function SessionBatchDeleteDialog({
  open,
  snapshot,
  isPending,
  progress,
  onOpenChange,
  onConfirm,
}: SessionBatchDeleteDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const count = snapshot?.targets.length ?? 0
  const titlePreview = snapshot ? formatTitlePreview(snapshot.titles, locale) : ''

  return (
    <ConfirmDialog
      open={open}
      onOpenChange={(nextOpen) => {
        if (isPending && !nextOpen) return
        onOpenChange(nextOpen)
      }}
      title={count > 1 ? m.chat_deleteSessions() : m.chat_deleteSession()}
      description={[
        m.chat_deleteSessionsConfirm({ count }),
        snapshot?.dirty && m.chat_unsaved_files(),
      ].filter(Boolean).join(' ')}
      detail={
        isPending && progress
          ? `${m.chat_deleteSessions()} · ${progress.completed} / ${progress.total}`
          : titlePreview
      }
      cancelLabel={m.common_cancel()}
      confirmLabel={m.common_delete()}
      loading={isPending}
      disabled={isPending || count === 0}
      cancelDisabled={isPending}
      onConfirm={onConfirm}
    />
  )
}
