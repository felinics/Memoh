interface Selection {
  uri: string
  chunked?: boolean
  name: string
  type: string
  size?: number
}

interface DocumentBridge {
  pick: (options: { limit: number; type?: string; source?: string }) => Promise<{ files: Selection[]; count: number }>
  read: (options: { id: string }) => Promise<{ chunk: string }>
  release: (options: { ids: string[] }) => Promise<void>
  create: (options: { name: string; type: string }) => Promise<{ id?: string }>
  write: (options: { id: string; chunk?: string; last: boolean; abort?: boolean }) => Promise<void>
}

function documents() {
  const host = window as Window & {
    Capacitor?: {
      convertFileSrc: (uri: string) => string
      Plugins?: { MemohDocuments?: DocumentBridge }
    }
  }
  const bridge = host.Capacitor?.Plugins?.MemohDocuments
  if (!bridge || !host.Capacitor) throw new Error('Native documents unavailable')
  return { bridge, convertFileSrc: host.Capacitor.convertFileSrc }
}

async function readFile(file: Selection, { bridge, convertFileSrc }: ReturnType<typeof documents>, maxBytes?: number) {
  // Cloud document providers may not know the size until the stream finishes.
  if (maxBytes !== undefined && file.size != null && file.size > maxBytes) return null
  const type = file.type || 'application/octet-stream'
  // WKWebView cannot serve a file: URL over the development HTTP origin.
  // The picker issues opaque handles scoped to this selection.
  if (file.chunked) {
    const parts: BlobPart[] = []
    let total = 0
    for (;;) {
      const { chunk } = await bridge.read({ id: file.uri })
      if (!chunk) return new File(parts, file.name, { type })
      const bytes = atob(chunk)
      total += bytes.length
      if (maxBytes !== undefined && total > maxBytes) return null
      parts.push(Uint8Array.from(bytes, c => c.charCodeAt(0)))
    }
  }
  const response = await fetch(convertFileSrc(file.uri))
  if (!response.ok || !response.body) throw new Error('Cannot open selected document')
  // For unrestricted uploads let the browser back the Blob, without retaining
  // a second full copy of the document as JavaScript byte arrays.
  if (maxBytes === undefined) return new File([await response.blob()], file.name, { type })
  const stream = response.body.getReader()
  const parts: BlobPart[] = []
  let total = 0
  while (true) {
    const { value, done } = await stream.read()
    if (done) break
    total += value.byteLength
    if (total > maxBytes) {
      await stream.cancel()
      return null
    }
    parts.push(value)
  }
  return new File(parts, file.name, { type })
}

export const pickSettingsFiles = pickNativeFiles

export async function pickNativeFiles({ limit, maxBytes, type, source }: {
  source?: 'photos' | 'camera' | 'files'
  limit: number
  maxBytes?: number
  type?: string
}) {
  const host = documents()
  const selection = await host.bridge.pick({ limit, type, source })
  const files: File[] = []
  const tooLarge: string[] = []
  try {
    for (const item of selection.files) {
      const file = await readFile(item, host, maxBytes)
      if (file) files.push(file)
      else tooLarge.push(item.name)
    }
  } finally {
    const ids = selection.files.filter(item => item.chunked).map(item => item.uri)
    if (ids.length) await host.bridge.release({ ids })
  }
  return { files, tooLarge, overflow: selection.count > limit }
}

export async function saveSettingsFile(name: string, blob: Blob) {
  const { bridge } = documents()
  const { id } = await bridge.create({ name, type: blob.type })
  if (!id) return
  // Keep large file contents out of the activity result and saved state.
  const block = 192 * 1024
  try {
    for (let offset = 0; offset < blob.size; offset += block) {
      const chunk = await new Promise<string>((resolve, reject) => {
        const reader = new FileReader()
        reader.onerror = () => reject(reader.error)
        reader.onload = () => resolve(String(reader.result).split(',')[1] ?? '')
        reader.readAsDataURL(blob.slice(offset, offset + block))
      })
      await bridge.write({ id, chunk, last: false })
    }
  } catch (error) {
    // A read failure still owns the writer. A failed write already closed it.
    await bridge.write({ id, last: true, abort: true }).catch(() => undefined)
    throw error
  }
  await bridge.write({ id, last: true })
}
