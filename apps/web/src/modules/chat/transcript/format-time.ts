import { parseTimestampMs } from '@memohai/core/sidebar'

export function formatTurnTimestamp(raw: string | number | null | undefined): string {
  const ms = parseTimestampMs(raw)
  if (ms === null) return ''

  const date = new Date(ms)
  const now = new Date()
  const sameDay =
    date.getFullYear() === now.getFullYear()
    && date.getMonth() === now.getMonth()
    && date.getDate() === now.getDate()

  try {
    if (sameDay) {
      return new Intl.DateTimeFormat(undefined, {
        hour: '2-digit',
        minute: '2-digit',
      }).format(date)
    }
    return new Intl.DateTimeFormat(undefined, {
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
    }).format(date)
  } catch {
    const hh = String(date.getHours()).padStart(2, '0')
    const mm = String(date.getMinutes()).padStart(2, '0')
    if (sameDay) return `${hh}:${mm}`
    return `${date.getMonth() + 1}-${date.getDate()} ${hh}:${mm}`
  }
}
