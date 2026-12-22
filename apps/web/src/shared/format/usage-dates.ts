// Both token endpoints parse YYYY-MM-DD at midnight UTC and exclude the end.
// The date picker includes the end day, so convert only at the query boundary.
const DAY_MS = 86_400_000

function usageDay(time: number): string {
  return new Date(time).toISOString().slice(0, 10)
}

export function recentUsageDays(days: number) {
  const now = Date.now()
  return { start: usageDay(now - (days - 1) * DAY_MS), end: usageDay(now) }
}

export function afterUsageDay(day: string): string {
  const start = Date.parse(day)
  return Number.isFinite(start) ? usageDay(start + DAY_MS) : ''
}

export function usageDays(from: string, toExclusive: string): string[] {
  const end = Date.parse(toExclusive)
  const now = Date.now()
  const days: string[] = []
  for (let time = Date.parse(from); time < end && time <= now; time += DAY_MS) {
    days.push(usageDay(time))
  }
  return days
}
