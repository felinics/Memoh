import { useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import { createInvocationId } from '@memohai/core/chat-engine'
import { toast } from 'sonner'
import { collectDroppedFiles } from '@/infra/file-drop-guard'
import { getMessages } from '@/infra/i18n'
import { getDraftParts, updateDraft, useDraftParts, type DraftFile } from './useComposerDrafts'

export const LINE_COUNT_LOADING = -1
export const LINE_COUNT_FAILED = -2

export function droppedChatFiles(transfer: DataTransfer): File[] {
  const { directories, files, unreadable } = collectDroppedFiles(transfer)
  if (directories.length) toast.warning(getMessages().chat_dropFolderUnsupported())
  if (unreadable) toast.error(getMessages().bots_files_readFailed())
  return files
}

export interface PendingAttachment extends DraftFile {
  name: string
  mimeType: string
  size: number
  isImage: boolean
  isText: boolean
  objectUrl: string | null
  lineCount: number | null
}

export function countTextLines(content: string): number {
  if (!content) return 0
  let count = 1
  for (let i = 0; i < content.length; i += 1) {
    if (content.charCodeAt(i) === 10) count += 1
  }
  return count
}

function isTextLikeFile(file: File): boolean {
  if (file.type.startsWith('text/')) return true
  if (file.type === 'application/json' || file.type === 'application/xml') return true
  return /\.(txt|md|json|ts|tsx|js|jsx|css|html|xml|yaml|yml|toml|py|go|rs|sh|csv|log)$/i.test(file.name)
}

function describeAttachment(entry: DraftFile): PendingAttachment {
  const { file } = entry
  const isImage = file.type.startsWith('image/')
  const isText = !isImage && isTextLikeFile(file)
  return {
    ...entry,
    name: file.name,
    mimeType: file.type || 'application/octet-stream',
    size: file.size,
    isImage,
    isText,
    objectUrl: null,
    lineCount: isText ? LINE_COUNT_LOADING : null,
  }
}

export function useComposerAttachments(key: string) {
  // A → B → A reuses the same draft files, but the first visit's callbacks have expired.
  const [visit, setVisit] = useState({ key })
  if (visit.key !== key) setVisit({ key })
  const mountedVisit = useRef<typeof visit | null>(null)
  const { files } = useDraftParts(key)
  const [previewId, setPreviewId] = useState<string | null>(null)
  const [previews, setPreviews] = useState<ReadonlyMap<string, PendingAttachment>>(new Map())
  const resources = useRef(new Map<string, PendingAttachment>())

  const release = useEffectEvent((entry: PendingAttachment) => {
    if (entry.objectUrl) URL.revokeObjectURL(entry.objectUrl)
    resources.current.delete(entry.id)
  })

  const syncPreviews = useEffectEvent((current: readonly DraftFile[]) => {
    const active = resources.current
    const ids = new Set(current.map((item) => item.id))
    for (const entry of active.values()) {
      if (!ids.has(entry.id)) release(entry)
    }
    for (const file of current) {
      if (active.has(file.id)) continue
      const entry = describeAttachment(file)
      active.set(file.id, entry)
      if (entry.isImage) {
        entry.objectUrl = URL.createObjectURL(entry.file)
      } else if (entry.isText) {
        const finish = (lineCount: number) => {
          if (active.get(entry.id) !== entry) return
          active.set(entry.id, { ...entry, lineCount })
          setPreviews(new Map(active))
        }
        void entry.file.text().then((text) => finish(countTextLines(text)), () => finish(LINE_COUNT_FAILED))
      }
    }
    setPreviews(new Map(active))
  })

  useLayoutEffect(() => {
    mountedVisit.current = visit
    const active = resources.current
    return () => {
      mountedVisit.current = null
      for (const entry of active.values()) release(entry)
    }
  }, [key, visit])

  useLayoutEffect(() => {
    syncPreviews(files)
  }, [files, key])

  const attachments = files.map((entry) => previews.get(entry.id) ?? describeAttachment(entry))
  const imageAttachments = attachments.filter((item) => item.isImage)
  const previewIndex = imageAttachments.findIndex((item) => item.id === previewId)

  function addFiles(incoming: readonly File[]) {
    if (mountedVisit.current !== visit) return
    const added = incoming.map((file) => ({ id: createInvocationId(), file }))
    if (added.length) updateDraft(key, { files: [...getDraftParts(key).files, ...added] })
  }

  function removeAttachment(id: string): void {
    if (mountedVisit.current !== visit) return
    updateDraft(key, { files: getDraftParts(key).files.filter((entry) => entry.id !== id) })
    setPreviewId(null)
  }

  function clearSubmittedDraft(): void {
    if (mountedVisit.current !== visit) return
    // Clear only the files included in this send, preserving any newer addition.
    const remaining = getDraftParts(key).files.filter((entry) => !files.includes(entry))
    updateDraft(key, { text: '', files: remaining })
    setPreviewId(null)
  }

  return {
    attachments,
    imageAttachments,
    previewIndex: previewIndex < 0 ? null : previewIndex,
    setPreviewIndex: (next: number | null) => setPreviewId(next === null ? null : imageAttachments[next]?.id ?? null),
    addFiles,
    removeAttachment,
    clearSubmittedDraft,
  }
}
