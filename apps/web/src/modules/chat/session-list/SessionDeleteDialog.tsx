import { buildLayoutSessionKey } from '@memohai/core/sidebar'
import { ConfirmDialog } from '@memohai/ui'
import { useContext } from 'react'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import type { SidebarSessionView } from './session-list-model'

export interface SessionDeleteDialogProps {
  readonly session: SidebarSessionView | null
  readonly isPending: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onConfirm: () => void
}

// Keep the warning visible even when the session name is unusually long.
function previewTitle(title: string) {
  const chars = Array.from(title)
  return chars.length > 48 ? `${chars.slice(0, 32).join('')}…${chars.slice(-12).join('')}` : title
}

export function SessionDeleteDialog({
  session,
  isPending,
  onOpenChange,
  onConfirm,
}: SessionDeleteDialogProps) {
  const m = useMessages()
  const displaySession = useRetainedValue(session)
  const { hasChanges } = useContext(FileEditGuard)
  const dirty = displaySession && hasChanges(buildLayoutSessionKey(displaySession.botId, displaySession.id))
  return (
    <ConfirmDialog
      open={session !== null}
      onOpenChange={(nextOpen) => {
        if (isPending && !nextOpen) return
        onOpenChange(nextOpen)
      }}
      title={m.chat_deleteSession()}
      description={[
        displaySession && m.v15_sessions_deleteConfirm({ title: previewTitle(displaySession.title) }),
        dirty && m.chat_unsaved_files(),
      ].filter(Boolean).join(' ')}
      cancelLabel={m.common_cancel()}
      confirmLabel={m.common_delete()}
      cancelDisabled={isPending}
      disabled={isPending}
      onConfirm={onConfirm}
    />
  )
}
