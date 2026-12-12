export interface RunSpan {
  name: string
  filename: string
  start: number
  end: number
  active: boolean
}

export function formatDuration(milliseconds: number) {
  const seconds = Math.round(Math.max(milliseconds, 0) / 1000)
  const two = (n: number) => String(n).padStart(2, '0')
  const minutes = Math.floor(seconds / 60)
  const hours = Math.floor(minutes / 60)
  return (hours ? `${hours}:${two(minutes % 60)}` : String(minutes)) + ':' + two(seconds % 60)
}

// Only registered runs with real timestamps participate. Count each interval
// with at least two open sessions once, including time waiting for a decision.
export function timeline(spans: RunSpan[]) {
  const rows = spans.filter(row => Number.isFinite(row.start) && Number.isFinite(row.end) && row.end > row.start)
  if (!rows.length) return null
  const boundaries = [...new Set(rows.flatMap(row => [row.start, row.end]))].sort((a, b) => a - b)
  const start = boundaries[0]!
  const end = boundaries[boundaries.length - 1]!
  let peak = 0
  let overlap = 0
  for (let i = 1; i < boundaries.length; i++) {
    const left = boundaries[i - 1]!
    const active = rows.filter(row => row.start <= left && row.end > left).length
    peak = Math.max(peak, active)
    if (active >= 2) overlap += boundaries[i]! - left
  }
  const elapsed = end - start
  return {
    peak,
    elapsed,
    overlap,
    rows: rows.map(row => ({
      ...row,
      offset: (row.start - start) / elapsed * 100,
      width: (row.end - row.start) / elapsed * 100,
    })),
  }
}
