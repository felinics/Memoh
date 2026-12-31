import { Button, ConfirmDialog, Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle, Input } from '@memohai/ui'
import { Archive, ArchiveRestore, PencilLine, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { useArchiveSessionMutation, useDeleteSessionMutation, useRenameSessionMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import type { SidebarSessionView } from './session-list-model'

/**
 * Shared rename/archive/delete actions and their dialogs, used by both the sidebar
 * session menu and the current-session header capsule so behavior stays identical.
 */
export function useSessionActions({
  teamId,
  onSessionDeleted,
}: {
  teamId?: string
  onSessionDeleted?: (botId: string, sessionId: string) => void
}) {
  const m = useMessages()
  const rename = useRenameSessionMutation()
  const archive = useArchiveSessionMutation()
  const remove = useDeleteSessionMutation()
  const [renaming, setRenaming] = useState<{ sessionId: string; botId: string; title: string } | null>(null)
  const [deleting, setDeleting] = useState<SidebarSessionView | null>(null)

  function getActions(item: SidebarSessionView) {
    const target = { sessionId: item.id, botId: item.botId, teamId }
    const archived = item.session.archived
    return [
      { id: 'rename', label: m.common_rename(), icon: <PencilLine size={16} />,
        onSelect: () => { rename.reset(); setRenaming({ ...target, title: item.rawTitle }) } },
      { id: 'archive', label: archived ? m.chat_session_unarchive() : m.chat_session_archive(),
        disabled: archive.isPending, icon: archived ? <ArchiveRestore size={16} /> : <Archive size={16} />,
        onSelect: () => archive.mutate({ ...target, archived: !archived }, { onError: () => toast.error(m.common_saveFailed()) }) },
      { id: 'delete', label: m.common_delete(), icon: <Trash2 size={16} />, destructive: true,
        disabled: item.isRunning || item.session.deletionBlocked, onSelect: () => setDeleting(item) },
    ]
  }

  function submitRename() {
    if (!renaming || rename.isPending) return
    rename.mutate({ ...renaming, teamId }, { onSuccess: () => setRenaming(null) })
  }

  function confirmDelete() {
    if (!deleting || remove.isPending) return
    const { botId, id } = deleting
    remove.mutate({ botId, sessionId: id, teamId }, {
      onSuccess: (_data, _variables, ctx) => {
        setDeleting(null)
        if (ctx?.isCurrentTeam()) onSessionDeleted?.(botId, id)
      },
      onError: () => toast.error(m.common_deleteFailed()),
    })
  }

  const dialogs = (
    <>
      <Dialog open={!!renaming} onOpenChange={open => { if (!open && !rename.isPending) setRenaming(null) }}>
        <DialogContent size="md" aria-describedby={undefined}>
          <DialogHeader><DialogTitle>{m.chat_renameSession()}</DialogTitle></DialogHeader>
          <form className="mt-4" onSubmit={event => { event.preventDefault(); submitRename() }}>
            <Input value={renaming?.title ?? ''} placeholder={m.chat_renameSessionPlaceholder()} maxLength={200}
              aria-label={m.chat_renameSessionPlaceholder()} disabled={rename.isPending}
              onChange={event => renaming && setRenaming({ ...renaming, title: event.target.value })} />
            {rename.isError && <p role="alert">{m.chat_renameSessionFailed()}</p>}
            <DialogFooter>
              <Button variant="ghost" type="button" disabled={rename.isPending} onClick={() => setRenaming(null)}>{m.common_cancel()}</Button>
              <Button variant="primary" type="submit" loading={rename.isPending}>{m.common_save()}</Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
      <ConfirmDialog open={!!deleting} title={m.chat_deleteSession()} description={m.chat_deleteSessionConfirm()}
        detail={deleting?.title} cancelLabel={m.common_cancel()} confirmLabel={m.common_delete()} loading={remove.isPending}
        cancelDisabled={remove.isPending} onOpenChange={open => { if (!open && !remove.isPending) setDeleting(null) }}
        onConfirm={confirmDelete} />
    </>
  )

  return { getActions, dialogs }
}
