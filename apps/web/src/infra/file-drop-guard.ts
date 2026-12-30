/**
 * Global backstop for OS file drops that no drop zone claimed.
 *
 * A file dropped on a page without a drop zone causes the browser to navigate
 * away from the SPA and open the file. Claimed drops call `preventDefault()` in
 * their own handlers; this bubble-phase listener swallows only unclaimed OS
 * file drags while exempting native `<input type="file">` targets.
 */

function isNativeFileInput(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false
  return target.closest('input[type="file"]') !== null
}

export function carriesFiles(transfer: DataTransfer | null): boolean {
  return !!transfer && Array.from(transfer.types).includes('Files')
}

// Snapshot every item before leaving the drop event. A folder may appear
// as a zero-byte File, while some loose files have no FileSystemEntry.
export function collectDroppedFiles(transfer: DataTransfer) {
  const items = Array.from(transfer.items ?? []).filter((item) => item.kind === 'file')
  const directories: FileSystemEntry[] = []
  const files: File[] = []
  let unreadable = false
  if (!items.length) return { directories, files: Array.from(transfer.files ?? []), unreadable }

  for (const [index, item] of items.entries()) {
    const entry = item.webkitGetAsEntry?.()
    if (entry?.isDirectory) {
      directories.push(entry)
      continue
    }
    const file = item.getAsFile() ?? (transfer.files.length === items.length ? transfer.files[index] : null)
    if (file) files.push(file)
    else unreadable = true
  }
  return { directories, files, unreadable }
}

function shouldSwallow(event: DragEvent): boolean {
  if (event.defaultPrevented) return false
  if (!carriesFiles(event.dataTransfer)) return false
  return !isNativeFileInput(event.target)
}

export function installFileDropGuard(targetDocument: Document = document): () => void {
  const handleDragOver = (event: DragEvent) => {
    if (!shouldSwallow(event)) return
    event.preventDefault()
    if (event.dataTransfer) {
      event.dataTransfer.dropEffect = 'none'
    }
  }

  const handleDrop = (event: DragEvent) => {
    if (!shouldSwallow(event)) return
    event.preventDefault()
  }

  targetDocument.addEventListener('dragover', handleDragOver)
  targetDocument.addEventListener('drop', handleDrop)

  return () => {
    targetDocument.removeEventListener('dragover', handleDragOver)
    targetDocument.removeEventListener('drop', handleDrop)
  }
}
