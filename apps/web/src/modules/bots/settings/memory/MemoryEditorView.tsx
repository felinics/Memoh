import { Button, ConfirmPopover, DetailSubView, FieldStack, Textarea } from '@memohai/ui'
import { Trash2 } from 'lucide-react'
import { useId, useState, type FormEvent } from 'react'
import { useMessages } from '@/infra/i18n'
import { getMemoryLayerLabel, memoryLayerOf, memoryTags, type MemoryItemLike } from './memory-helpers'

interface MemoryEditorViewProps {
  readonly editingItem: MemoryItemLike | null
  readonly saving: boolean
  readonly deleting: boolean
  readonly onClose: () => void
  readonly onSave: (text: string) => Promise<void>
  readonly onDelete: (memoryId: string) => Promise<void>
}

export function MemoryEditorView({
  editingItem,
  saving,
  deleting,
  onClose,
  onSave,
  onDelete,
}: MemoryEditorViewProps) {
  const m = useMessages()
  const textareaId = useId()
  const [content, setContent] = useState(editingItem?.memory ?? '')
  const trimmed = content.trim()

  async function handleSubmit(event: FormEvent) {
    event.preventDefault()
    if (!trimmed || saving || deleting) return
    await onSave(trimmed)
  }

  return (
    <DetailSubView
      backLabel={m.bots_tabs_memory()}
      title={editingItem ? m.bots_memory_editMemory() : m.bots_memory_newMemory()}
      dirty={content !== (editingItem?.memory ?? '')}
      onBack={() => {
        if (!saving && !deleting) onClose()
      }}
    >
      <form
        onSubmit={(event) => {
          void handleSubmit(event)
        }}
      >
        <FieldStack label={m.bots_memory_contentLabel()} htmlFor={textareaId}>
          <Textarea
            id={textareaId}
            value={content}
            onChange={(event) => setContent(event.target.value)}
            placeholder={m.bots_memory_contentPlaceholder()}
            rows={6}
            className="min-h-36 max-h-[55dvh] overflow-y-auto"
            autoFocus
            autoResize
            disabled={saving || deleting}
          />
        </FieldStack>
        {editingItem && (
          <div className="mt-2 flex flex-wrap gap-x-2 text-[12.5px] text-ink-3 [overflow-wrap:anywhere]">
            <span>{getMemoryLayerLabel(memoryLayerOf(editingItem), m)}</span>
            {memoryTags(editingItem).map((tag, i) => (
              <span key={i}>#{tag}</span>
            ))}
          </div>
        )}

        <div className="mt-5 flex flex-wrap items-center justify-between gap-2">
          {editingItem ? (
            <ConfirmPopover
              title={m.bots_memory_deleteConfirm()}
              destructive
              confirmLabel={m.common_delete()}
              cancelLabel={m.common_cancel()}
              loading={deleting}
              disabled={saving || deleting}
              onConfirm={() => onDelete(editingItem.id)}
              trigger={
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="text-danger hover:bg-danger/10 hover:text-danger"
                  leadingIcon={<Trash2 size={14} strokeWidth={1.7} aria-hidden="true" />}
                  disabled={saving || deleting}
                >
                  {m.common_delete()}
                </Button>
              }
            />
          ) : (
            <span />
          )}

          <div className="flex items-center gap-2">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={saving || deleting}
              onClick={onClose}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              disabled={!trimmed || deleting}
              loading={saving}
            >
              {editingItem ? m.common_save() : m.common_confirm()}
            </Button>
          </div>
        </div>
      </form>
    </DetailSubView>
  )
}
