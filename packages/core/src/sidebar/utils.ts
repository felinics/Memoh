/**
 * Clamps an index into `[0, length - 1]` (or `0` when the collection is empty).
 */
export function clampIndex(index: number, length: number): number {
  if (length <= 0) return 0
  if (index < 0) return 0
  if (index >= length) return length - 1
  return index
}

/**
 * Returns a shallow copy of `items` with the element at `fromIndex` moved to `toIndex`.
 */
export function arrayMove<T>(items: readonly T[], fromIndex: number, toIndex: number): T[] {
  if (items.length <= 1) return [...items]
  const from = clampIndex(fromIndex, items.length)
  const to = clampIndex(toIndex, items.length)
  if (from === to) return [...items]
  const next = [...items]
  const [moved] = next.splice(from, 1)
  if (moved !== undefined) {
    next.splice(to, 0, moved)
  }
  return next
}

/**
 * Extracts the final path segment (basename) from a POSIX or Windows path.
 * Preserves root `'/'` and returns `''` for empty inputs.
 */
export function basenameOfPath(path: string): string {
  const normalized = path.replace(/\\/g, '/').replace(/\/+$/, '')
  if (!normalized) {
    return path.includes('/') || path.includes('\\') ? '/' : path
  }
  const slashIndex = normalized.lastIndexOf('/')
  return slashIndex >= 0 ? normalized.slice(slashIndex + 1) || normalized : normalized
}

/**
 * Formats a byte count (or pre-formatted size string) into a compact human-readable label.
 * Returns `''` for nullish, negative, or non-finite values.
 */
export function formatFileSize(bytes: number | string | null | undefined): string {
  if (typeof bytes === 'string') {
    return bytes.trim()
  }
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes < 0) {
    return ''
  }
  if (bytes < 1024) {
    return `${Math.round(bytes)} B`
  }
  if (bytes < 1024 * 1024) {
    return `${(bytes / 1024).toFixed(bytes >= 10 * 1024 ? 0 : 1)} KB`
  }
  if (bytes < 1024 * 1024 * 1024) {
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
  }
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`
}

/**
 * Parses an ISO date string, epoch millisecond number, or Date into epoch milliseconds.
 * Returns `null` when the input is empty or invalid.
 */
export function parseTimestampMs(
  value: string | number | Date | null | undefined,
): number | null {
  if (value instanceof Date) {
    const ms = value.getTime()
    return Number.isFinite(ms) ? ms : null
  }
  if (typeof value === 'number') {
    return Number.isFinite(value) ? value : null
  }
  if (typeof value === 'string') {
    const trimmed = value.trim()
    if (!trimmed) return null
    const parsed = Date.parse(trimmed)
    return Number.isFinite(parsed) ? parsed : null
  }
  return null
}
