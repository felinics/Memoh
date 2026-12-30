export type ScheduleMode =
  | 'minutes'
  | 'hourly'
  | 'daily'
  | 'weekly'
  | 'monthly'
  | 'yearly'
  | 'advanced'

export interface ScheduleFormState {
  mode: ScheduleMode
  intervalMinutes: number
  minute: number
  hours: number[]
  weekdays: number[]
  monthDays: number[]
  month: number
  monthDay: number
  advancedPattern: string
}

export type CronLocale = 'en' | 'zh' | 'ja'

// Localized weekday keys. 0 = Sunday per standard cron convention.
export const WEEKDAY_KEYS = [
  'sun',
  'mon',
  'tue',
  'wed',
  'thu',
  'fri',
  'sat',
] as const

export function defaultScheduleFormState(): ScheduleFormState {
  return {
    mode: 'daily',
    intervalMinutes: 30,
    minute: 0,
    hours: [9],
    weekdays: [1, 2, 3, 4, 5],
    monthDays: [1],
    month: 1,
    monthDay: 1,
    advancedPattern: '',
  }
}

function assertInt(value: number, min: number, max: number, label: string): void {
  if (!Number.isInteger(value) || value < min || value > max) {
    throw new Error(`${label} must be an integer in [${min}, ${max}], got ${value}`)
  }
}

function dedupSort(values: number[]): number[] {
  return Array.from(new Set(values)).sort((a, b) => a - b)
}

function formatList(values: number[]): string {
  const normalized = dedupSort(values)
  if (normalized.length === 0) throw new Error('list cannot be empty')
  return normalized.join(',')
}

export function toCron(state: ScheduleFormState): string {
  switch (state.mode) {
    case 'minutes': {
      assertInt(state.intervalMinutes, 1, 59, 'intervalMinutes')
      return `*/${state.intervalMinutes} * * * *`
    }
    case 'hourly': {
      assertInt(state.minute, 0, 59, 'minute')
      return `${state.minute} * * * *`
    }
    case 'daily': {
      assertInt(state.minute, 0, 59, 'minute')
      state.hours.forEach((h) => assertInt(h, 0, 23, 'hour'))
      const hourField = formatList(state.hours)
      return `${state.minute} ${hourField} * * *`
    }
    case 'weekly': {
      assertInt(state.minute, 0, 59, 'minute')
      if (state.hours.length !== 1) throw new Error('weekly mode requires a single hour')
      assertInt(state.hours[0]!, 0, 23, 'hour')
      state.weekdays.forEach((d) => assertInt(d, 0, 6, 'weekday'))
      const dowField = formatList(state.weekdays)
      return `${state.minute} ${state.hours[0]} * * ${dowField}`
    }
    case 'monthly': {
      assertInt(state.minute, 0, 59, 'minute')
      if (state.hours.length !== 1) throw new Error('monthly mode requires a single hour')
      assertInt(state.hours[0]!, 0, 23, 'hour')
      state.monthDays.forEach((d) => assertInt(d, 1, 31, 'monthDay'))
      const domField = formatList(state.monthDays)
      return `${state.minute} ${state.hours[0]} ${domField} * *`
    }
    case 'yearly': {
      assertInt(state.minute, 0, 59, 'minute')
      if (state.hours.length !== 1) throw new Error('yearly mode requires a single hour')
      assertInt(state.hours[0]!, 0, 23, 'hour')
      assertInt(state.month, 1, 12, 'month')
      assertInt(state.monthDay, 1, 31, 'monthDay')
      return `${state.minute} ${state.hours[0]} ${state.monthDay} ${state.month} *`
    }
    case 'advanced':
      return state.advancedPattern.trim()
  }
}

// --- fromCron ----------------------------------------------------------------

function isStar(field: string): boolean {
  return field === '*'
}

function parseIntField(field: string): number | undefined {
  if (!/^\d+$/.test(field)) return undefined
  return Number(field)
}

function parseIntList(field: string): number[] | undefined {
  if (field === '') return undefined
  const parts = field.split(',')
  const out: number[] = []
  for (const part of parts) {
    const n = parseIntField(part)
    if (n === undefined) return undefined
    out.push(n)
  }
  return dedupSort(out)
}

function parseStep(field: string): number | undefined {
  const match = /^\*\/(\d+)$/.exec(field)
  if (!match) return undefined
  const n = Number(match[1])
  return Number.isInteger(n) ? n : undefined
}

function inRange(values: number[], min: number, max: number): boolean {
  return values.every((v) => v >= min && v <= max)
}

export function fromCron(pattern: string): ScheduleFormState {
  const base = defaultScheduleFormState()
  const raw = pattern.trim()
  const advanced: ScheduleFormState = { ...base, mode: 'advanced', advancedPattern: raw }
  if (!raw) return advanced

  const fields = raw.split(/\s+/)
  if (fields.length !== 5) return advanced

  const [minuteF, hourF, domF, monthF, dowF] = fields as [string, string, string, string, string]

  // minutes: */N * * * *
  {
    const step = parseStep(minuteF)
    if (step !== undefined && isStar(hourF) && isStar(domF) && isStar(monthF) && isStar(dowF)) {
      if (step >= 1 && step <= 59) {
        return { ...base, mode: 'minutes', intervalMinutes: step }
      }
    }
  }

  // hourly: M * * * *
  {
    const m = parseIntField(minuteF)
    if (m !== undefined && isStar(hourF) && isStar(domF) && isStar(monthF) && isStar(dowF)) {
      if (m >= 0 && m <= 59) {
        return { ...base, mode: 'hourly', minute: m }
      }
    }
  }

  // daily: M H[,H] * * *
  {
    const m = parseIntField(minuteF)
    const hours = parseIntList(hourF)
    if (
      m !== undefined
      && m >= 0
      && m <= 59
      && hours
      && hours.length > 0
      && inRange(hours, 0, 23)
      && isStar(domF)
      && isStar(monthF)
      && isStar(dowF)
    ) {
      return { ...base, mode: 'daily', minute: m, hours }
    }
  }

  // weekly: M H * * DOW[,DOW]
  {
    const m = parseIntField(minuteF)
    const h = parseIntField(hourF)
    const weekdays = parseIntList(dowF)
    if (
      m !== undefined
      && m >= 0
      && m <= 59
      && h !== undefined
      && h >= 0
      && h <= 23
      && isStar(domF)
      && isStar(monthF)
      && weekdays
      && weekdays.length > 0
      && inRange(weekdays, 0, 6)
    ) {
      return { ...base, mode: 'weekly', minute: m, hours: [h], weekdays }
    }
  }

  // monthly: M H D[,D] * *
  {
    const m = parseIntField(minuteF)
    const h = parseIntField(hourF)
    const monthDays = parseIntList(domF)
    if (
      m !== undefined
      && m >= 0
      && m <= 59
      && h !== undefined
      && h >= 0
      && h <= 23
      && monthDays
      && monthDays.length > 0
      && inRange(monthDays, 1, 31)
      && isStar(monthF)
      && isStar(dowF)
    ) {
      return { ...base, mode: 'monthly', minute: m, hours: [h], monthDays }
    }
  }

  // yearly: M H D Mo *
  {
    const m = parseIntField(minuteF)
    const h = parseIntField(hourF)
    const d = parseIntField(domF)
    const mo = parseIntField(monthF)
    if (
      m !== undefined
      && m >= 0
      && m <= 59
      && h !== undefined
      && h >= 0
      && h <= 23
      && d !== undefined
      && d >= 1
      && d <= 31
      && mo !== undefined
      && mo >= 1
      && mo <= 12
      && isStar(dowF)
    ) {
      return { ...base, mode: 'yearly', minute: m, hours: [h], month: mo, monthDay: d }
    }
  }

  return advanced
}

// --- Zero-dependency cron parser ---------------------------------------------

const DESCRIPTOR_MAP: Readonly<Record<string, string>> = {
  '@yearly': '0 0 1 1 *',
  '@annually': '0 0 1 1 *',
  '@monthly': '0 0 1 * *',
  '@weekly': '0 0 * * 0',
  '@daily': '0 0 * * *',
  '@midnight': '0 0 * * *',
  '@hourly': '0 * * * *',
}

const MONTH_ALIASES: Readonly<Record<string, number>> = {
  jan: 1,
  feb: 2,
  mar: 3,
  apr: 4,
  may: 5,
  jun: 6,
  jul: 7,
  aug: 8,
  sep: 9,
  oct: 10,
  nov: 11,
  dec: 12,
}

const DOW_ALIASES: Readonly<Record<string, number>> = {
  sun: 0,
  mon: 1,
  tue: 2,
  wed: 3,
  thu: 4,
  fri: 5,
  sat: 6,
}

interface ParsedField {
  readonly values: readonly number[]
  readonly valueSet: ReadonlySet<number>
  readonly wildcard: boolean
}

interface ParsedCron {
  readonly seconds: ParsedField
  readonly minutes: ParsedField
  readonly hours: ParsedField
  readonly doms: ParsedField
  readonly months: ParsedField
  readonly dows: ParsedField
  readonly fields: readonly [string, string, string, string, string]
}

function parseAtom(
  raw: string,
  min: number,
  max: number,
  aliases?: Readonly<Record<string, number>>,
): number | null {
  const token = raw.trim().toLowerCase()
  if (!token) return null
  if (aliases && Object.hasOwn(aliases, token)) {
    return aliases[token]!
  }
  if (!/^\d+$/.test(token)) return null
  const num = Number(token)
  if (!Number.isInteger(num)) return null
  if (num < min || num > max) return null
  return num
}

function parseCronField(
  rawField: string,
  min: number,
  max: number,
  options: {
    readonly aliases?: Readonly<Record<string, number>>
  } = {},
): ParsedField | null {
  const trimmed = rawField.trim()
  if (!trimmed) return null

  const { aliases } = options
  const parts = trimmed.split(',')
  const collected = new Set<number>()
  let wildcard = false

  for (const part of parts) {
    if (!part) return null
    const slashSplit = part.split('/')
    if (slashSplit.length > 2) return null

    const [rangePart, stepPart] = slashSplit as [string, string | undefined]
    let step = 1
    if (stepPart !== undefined) {
      if (!/^\d+$/.test(stepPart)) return null
      step = Number(stepPart)
      if (!Number.isInteger(step) || step < 1) return null
    }

    if (rangePart === '*' || rangePart === '?') {
      // robfig/cron keeps the wildcard bit for */1 and ?/1. It changes
      // whether day-of-month and day-of-week are combined with AND or OR.
      if (step === 1) wildcard = true
      for (let v = min; v <= max; v += step) {
        collected.add(v)
      }
      continue
    }

    if (rangePart.includes('-')) {
      const bounds = rangePart.split('-')
      if (bounds.length !== 2) return null
      const start = parseAtom(bounds[0]!, min, max, aliases)
      const end = parseAtom(bounds[1]!, min, max, aliases)
      if (start === null || end === null || start > end) return null
      for (let v = start; v <= end; v += step) collected.add(v)
      continue
    }

    const single = parseAtom(rangePart, min, max, aliases)
    if (single === null) return null
    const end = stepPart === undefined ? single : max
    for (let v = single; v <= end; v += step) collected.add(v)
  }

  if (collected.size === 0) return null
  const values = Array.from(collected).sort((a, b) => a - b)
  return {
    values,
    valueSet: collected,
    wildcard,
  }
}

function expandPattern(pattern: string): string | null {
  const trimmed = pattern.trim()
  if (!trimmed) return null
  if (Object.hasOwn(DESCRIPTOR_MAP, trimmed)) {
    return DESCRIPTOR_MAP[trimmed]!
  }
  return trimmed
}

function parseCron(pattern: string): ParsedCron | null {
  const expanded = expandPattern(pattern)
  if (!expanded) return null
  const parts = expanded.split(/\s+/)
  // The scheduler parses an optional leading seconds field. Omitting it means :00.
  const seconds = parseCronField(parts.length === 6 ? parts.shift()! : '0', 0, 59)
  if (!seconds || parts.length !== 5) return null

  const [minuteF, hourF, domF, monthF, dowF] = parts as [string, string, string, string, string]
  const minutes = parseCronField(minuteF, 0, 59)
  const hours = parseCronField(hourF, 0, 23)
  const doms = parseCronField(domF, 1, 31)
  const months = parseCronField(monthF, 1, 12, { aliases: MONTH_ALIASES })
  const dows = parseCronField(dowF, 0, 6, { aliases: DOW_ALIASES })

  if (!minutes || !hours || !doms || !months || !dows) return null

  return {
    seconds,
    minutes,
    hours,
    doms,
    months,
    dows,
    fields: [minuteF, hourF, domF, monthF, dowF],
  }
}

export function isValidCron(pattern: string): boolean {
  const parsed = parseCron(pattern)
  return parsed !== null && hasAnyPossibleCalendarDay(parsed)
}

// --- Timezone-aware nextRuns -------------------------------------------------

interface WallClock {
  year: number
  month: number // 1..12
  day: number // 1..31
  hour: number // 0..23
  minute: number // 0..59
}

const formatterCache = new Map<string, Intl.DateTimeFormat>()

function getWallFormatter(timeZone?: string): Intl.DateTimeFormat {
  const key = timeZone || '__local__'
  let formatter = formatterCache.get(key)
  if (!formatter) {
    try {
      formatter = new Intl.DateTimeFormat('en-US', {
        ...(timeZone ? { timeZone } : {}),
        year: 'numeric',
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        hourCycle: 'h23',
      })
    } catch {
      formatter = new Intl.DateTimeFormat('en-US', {
        year: 'numeric',
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        hourCycle: 'h23',
      })
    }
    formatterCache.set(key, formatter)
  }
  return formatter
}

function toWallClock(ms: number, formatter: Intl.DateTimeFormat): WallClock {
  const parts = formatter.formatToParts(new Date(ms))
  let year = 1970
  let month = 1
  let day = 1
  let hour = 0
  let minute = 0
  for (const part of parts) {
    if (part.type === 'year') year = Number(part.value)
    else if (part.type === 'month') month = Number(part.value)
    else if (part.type === 'day') day = Number(part.value)
    else if (part.type === 'hour') hour = Number(part.value) % 24
    else if (part.type === 'minute') minute = Number(part.value)
  }
  return { year, month, day, hour, minute }
}

function wallClockAsUtcMs(clock: WallClock): number {
  return Date.UTC(clock.year, clock.month - 1, clock.day, clock.hour, clock.minute)
}

function sameWallClock(a: WallClock, b: WallClock): boolean {
  return (
    a.year === b.year
    && a.month === b.month
    && a.day === b.day
    && a.hour === b.hour
    && a.minute === b.minute
  )
}

function offsetAtUtcMs(utcMs: number, formatter: Intl.DateTimeFormat): number {
  return wallClockAsUtcMs(toWallClock(utcMs, formatter)) - utcMs
}

const DST_PROBE_DELTAS_MS = [-10_800_000, -3_600_000, 0, 3_600_000, 10_800_000] as const

/**
 * Resolve every UTC timestamp (0, 1, or 2 during fall-back DST) that formats to `clock`
 * in the formatter's timezone, sorted chronologically ascending.
 */
function wallClockCandidatesUtcMs(clock: WallClock, formatter: Intl.DateTimeFormat): number[] {
  const targetAsUtc = wallClockAsUtcMs(clock)
  let approxUtc = targetAsUtc
  for (let i = 0; i < 2; i += 1) {
    approxUtc += targetAsUtc - wallClockAsUtcMs(toWallClock(approxUtc, formatter))
  }

  const seenOffsets = new Set<number>()
  const candidates: number[] = []
  for (const delta of DST_PROBE_DELTAS_MS) {
    const offset = offsetAtUtcMs(approxUtc + delta, formatter)
    if (seenOffsets.has(offset)) continue
    seenOffsets.add(offset)
    const candidate = targetAsUtc - offset
    if (sameWallClock(toWallClock(candidate, formatter), clock)) {
      candidates.push(candidate)
    }
  }

  if (candidates.length > 1) {
    candidates.sort((a, b) => a - b)
  }
  return candidates
}

function daysInMonth(year: number, month: number): number {
  return new Date(Date.UTC(year, month, 0)).getUTCDate()
}

function dayOfWeek(year: number, month: number, day: number): number {
  return new Date(Date.UTC(year, month - 1, day)).getUTCDay()
}

function dayMatches(parsed: ParsedCron, year: number, month: number, day: number): boolean {
  const domMatch = parsed.doms.valueSet.has(day)
  const dowMatch = parsed.dows.valueSet.has(dayOfWeek(year, month, day))
  if (!parsed.doms.wildcard && !parsed.dows.wildcard) {
    return domMatch || dowMatch
  }
  return domMatch && dowMatch
}

function firstAtOrAfter(sorted: readonly number[], value: number): number | null {
  for (const item of sorted) {
    if (item >= value) return item
  }
  return null
}

function hasAnyPossibleCalendarDay(parsed: ParsedCron): boolean {
  if (!parsed.dows.wildcard) return true
  const maxDaysByMonth = [0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
  for (const month of parsed.months.values) {
    const maxDay = maxDaysByMonth[month] ?? 31
    if (parsed.doms.values.some((d) => d <= maxDay)) {
      return true
    }
  }
  return false
}

export function nextRuns(
  pattern: string,
  timezone: string | undefined,
  count: number,
  fromDate: Date = new Date(),
): Date[] {
  if (count <= 0) return []
  const parsed = parseCron(pattern)
  if (!parsed || !hasAnyPossibleCalendarDay(parsed)) return []

  const tz = timezone?.trim() || undefined
  const formatter = getWallFormatter(tz)
  const fromMs = fromDate.getTime()

  // A second in this minute can still be in the future.
  // If a fall-back DST transition occurs within the next 2 hours, roll the starting
  // wall clock back by the offset drop so ambiguous repeated local times are never skipped.
  const startBaseMs = Math.floor(fromMs / 60_000) * 60_000
  const baseClock = toWallClock(startBaseMs, formatter)
  const baseOffset = wallClockAsUtcMs(baseClock) - startBaseMs
  const aheadOffset = offsetAtUtcMs(startBaseMs + 7_200_000, formatter)
  const fallbackDropMs = Math.max(0, baseOffset - aheadOffset)
  let startClock = baseClock
  if (fallbackDropMs > 0) {
    const rolled = new Date(wallClockAsUtcMs(baseClock) - fallbackDropMs)
    startClock = {
      year: rolled.getUTCFullYear(),
      month: rolled.getUTCMonth() + 1,
      day: rolled.getUTCDate(),
      hour: rolled.getUTCHours(),
      minute: rolled.getUTCMinutes(),
    }
  }

  let year = startClock.year
  let month = startClock.month
  let day = startClock.day
  let hour = startClock.hour
  let minute = startClock.minute

  const maxYear = startClock.year + 8
  const resultSet = new Set<number>()
  let sortedResults: number[] = []
  let hasDstOverlap = fallbackDropMs > 0
  let iterations = 0
  const maxIterations = 50_000

  while (year <= maxYear && iterations < maxIterations) {
    iterations += 1

    const nextMonth = firstAtOrAfter(parsed.months.values, month)
    if (nextMonth === null) {
      year += 1
      month = parsed.months.values[0]!
      day = 1
      hour = 0
      minute = 0
      continue
    }
    if (nextMonth !== month) {
      month = nextMonth
      day = 1
      hour = 0
      minute = 0
    }

    const monthMaxDay = daysInMonth(year, month)
    if (day > monthMaxDay) {
      month += 1
      if (month > 12) {
        year += 1
        month = 1
      }
      day = 1
      hour = 0
      minute = 0
      continue
    }

    if (!dayMatches(parsed, year, month, day)) {
      day += 1
      hour = 0
      minute = 0
      continue
    }

    const nextHour = firstAtOrAfter(parsed.hours.values, hour)
    if (nextHour === null) {
      day += 1
      hour = 0
      minute = 0
      continue
    }
    if (nextHour !== hour) {
      hour = nextHour
      minute = 0
    }

    const nextMinute = firstAtOrAfter(parsed.minutes.values, minute)
    if (nextMinute === null) {
      hour += 1
      if (hour > 23) {
        day += 1
        hour = 0
      }
      minute = 0
      continue
    }
    minute = nextMinute

    const candidates = wallClockCandidatesUtcMs({ year, month, day, hour, minute }, formatter)
    if (candidates.length > 1) {
      hasDstOverlap = true
    }

    const earliestCandidate = candidates[0]
    if (
      sortedResults.length >= count
      && earliestCandidate !== undefined
      && earliestCandidate > sortedResults[count - 1]!
    ) {
      break
    }

    let added = false
    for (const minuteMs of candidates) {
      for (const second of parsed.seconds.values) {
        const utcMs = minuteMs + second * 1000
        if (utcMs <= fromMs || resultSet.has(utcMs)) continue
        resultSet.add(utcMs)
        sortedResults.push(utcMs)
        added = true
      }
    }
    if (added && hasDstOverlap) {
      sortedResults.sort((a, b) => a - b)
    }
    if (!hasDstOverlap && sortedResults.length >= count) {
      break
    }

    minute += 1
    if (minute > 59) {
      minute = 0
      hour += 1
      if (hour > 23) {
        hour = 0
        day += 1
      }
    }
  }

  if (hasDstOverlap) {
    sortedResults = sortedResults.sort((a, b) => a - b)
  }
  return sortedResults.slice(0, count).map((ms) => new Date(ms))
}

// --- Localized human-readable description ------------------------------------

const WEEKDAY_LABELS: Readonly<Record<CronLocale, readonly string[]>> = {
  en: ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'],
  zh: ['周日', '周一', '周二', '周三', '周四', '周五', '周六'],
  ja: ['日', '月', '火', '水', '木', '金', '土'],
}

const MONTH_LABELS: Readonly<Record<CronLocale, readonly string[]>> = {
  en: ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'],
  zh: ['1月', '2月', '3月', '4月', '5月', '6月', '7月', '8月', '9月', '10月', '11月', '12月'],
  ja: ['1月', '2月', '3月', '4月', '5月', '6月', '7月', '8月', '9月', '10月', '11月', '12月'],
}

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}

function formatTime(hour: number, minute: number): string {
  return `${pad2(hour)}:${pad2(minute)}`
}

function joinList(items: readonly string[], locale: CronLocale): string {
  if (locale === 'zh') return items.join('、')
  if (locale === 'ja') return items.join('・')
  return items.join(', ')
}

function formatWeekdays(days: readonly number[], locale: CronLocale): string {
  const isWeekdays =
    days.length === 5
    && days[0] === 1
    && days[1] === 2
    && days[2] === 3
    && days[3] === 4
    && days[4] === 5
  if (isWeekdays) {
    if (locale === 'zh') return '工作日'
    if (locale === 'ja') return '平日'
    return 'Mon–Fri'
  }
  const isWeekends = days.length === 2 && days[0] === 0 && days[1] === 6
  if (isWeekends) {
    if (locale === 'zh') return '周末'
    if (locale === 'ja') return '週末'
    return 'Sat, Sun'
  }
  const names = WEEKDAY_LABELS[locale]
  const labels = days.map((d) => names[d] ?? String(d))
  if (locale === 'zh') return `每${joinList(labels, locale)}`
  if (locale === 'ja') return `毎週${joinList(labels, locale)}`
  return `Every ${joinList(labels, locale)}`
}

function formatMonthDays(days: readonly number[], locale: CronLocale): string {
  const list = joinList(days.map(String), locale)
  if (locale === 'zh') return `每月 ${list} 日`
  if (locale === 'ja') return `毎月 ${list} 日`
  return days.length === 1 ? `Monthly on day ${list}` : `Monthly on days ${list}`
}

export function describeCron(pattern: string, locale: CronLocale): string | undefined {
  const parsed = parseCron(pattern)
  if (!parsed || !hasAnyPossibleCalendarDay(parsed)) return undefined
  // A minute-only description would hide an offset or multiple firings.
  if (parsed.seconds.values.length !== 1 || parsed.seconds.values[0] !== 0) return pattern

  const [minuteF, hourF, domF, monthF, dowF] = parsed.fields

  // 1. Every minute: * * * * *
  if (
    parsed.minutes.wildcard
    && parsed.hours.wildcard
    && parsed.doms.wildcard
    && parsed.months.wildcard
    && parsed.dows.wildcard
  ) {
    if (locale === 'zh') return '每分钟'
    if (locale === 'ja') return '毎分'
    return 'Every minute'
  }

  // 2. Every N minutes: */N * * * *
  const minuteStep = parseStep(minuteF)
  if (
    minuteStep !== undefined
    && parsed.hours.wildcard
    && parsed.doms.wildcard
    && parsed.months.wildcard
    && parsed.dows.wildcard
  ) {
    if (minuteStep === 1) {
      if (locale === 'zh') return '每分钟'
      if (locale === 'ja') return '毎分'
      return 'Every minute'
    }
    if (locale === 'zh') return `每 ${minuteStep} 分钟`
    if (locale === 'ja') return `${minuteStep} 分ごと`
    return `Every ${minuteStep} minutes`
  }

  // 3. Hourly: M * * * *
  if (
    parsed.minutes.values.length === 1
    && parsed.hours.wildcard
    && parsed.doms.wildcard
    && parsed.months.wildcard
    && parsed.dows.wildcard
  ) {
    const m = parsed.minutes.values[0]!
    if (m === 0) {
      if (locale === 'zh') return '每小时整点'
      if (locale === 'ja') return '毎時 00 分'
      return 'Every hour'
    }
    if (locale === 'zh') return `每小时第 ${pad2(m)} 分`
    if (locale === 'ja') return `毎時 ${pad2(m)} 分`
    return `Every hour at :${pad2(m)}`
  }

  // 4. Every N hours: M */N * * *
  const hourStep = parseStep(hourF)
  if (
    parsed.minutes.values.length === 1
    && hourStep !== undefined
    && parsed.doms.wildcard
    && parsed.months.wildcard
    && parsed.dows.wildcard
  ) {
    const m = parsed.minutes.values[0]!
    if (locale === 'zh') {
      return m === 0 ? `每 ${hourStep} 小时` : `每 ${hourStep} 小时（:${pad2(m)}）`
    }
    if (locale === 'ja') {
      return m === 0 ? `${hourStep} 時間ごと` : `${hourStep} 時間ごと（:${pad2(m)}）`
    }
    return m === 0 ? `Every ${hourStep} hours` : `Every ${hourStep} hours at :${pad2(m)}`
  }

  // Build reusable time segment when minutes & hours are discrete.
  const canFormatExactTimes =
    !parsed.minutes.wildcard
    && !parsed.hours.wildcard
    && parsed.minutes.values.length === 1
    && parsed.hours.values.length <= 6

  const exactTimes = canFormatExactTimes
    ? joinList(
        parsed.hours.values.map((h) => formatTime(h, parsed.minutes.values[0]!)),
        locale,
      )
    : null

  // 5. Daily: M H[,H] * * *
  if (exactTimes && parsed.doms.wildcard && parsed.months.wildcard && parsed.dows.wildcard) {
    if (locale === 'zh') return `每天 ${exactTimes}`
    if (locale === 'ja') return `毎日 ${exactTimes}`
    return `Daily at ${exactTimes}`
  }

  // 6. Weekly: M H[,H] * * DOW
  if (exactTimes && parsed.doms.wildcard && parsed.months.wildcard && !parsed.dows.wildcard) {
    const dayText = formatWeekdays(parsed.dows.values, locale)
    if (locale === 'zh') return `${dayText} ${exactTimes}`
    if (locale === 'ja') return `${dayText} ${exactTimes}`
    return `${dayText} at ${exactTimes}`
  }

  // 7. Monthly: M H[,H] DOM * *
  if (exactTimes && !parsed.doms.wildcard && parsed.months.wildcard && parsed.dows.wildcard) {
    const domText = formatMonthDays(parsed.doms.values, locale)
    if (locale === 'zh') return `${domText} ${exactTimes}`
    if (locale === 'ja') return `${domText} ${exactTimes}`
    return `${domText} at ${exactTimes}`
  }

  // 8. Yearly: M H[,H] DOM MON *
  if (
    exactTimes
    && !parsed.doms.wildcard
    && !parsed.months.wildcard
    && parsed.dows.wildcard
    && parsed.months.values.length === 1
    && parsed.doms.values.length === 1
  ) {
    const mo = parsed.months.values[0]!
    const d = parsed.doms.values[0]!
    const monthLabel = MONTH_LABELS[locale][mo - 1] ?? String(mo)
    if (locale === 'zh') return `每年 ${monthLabel}${d}日 ${exactTimes}`
    if (locale === 'ja') return `毎年 ${monthLabel}${d}日 ${exactTimes}`
    return `Yearly on ${monthLabel} ${d} at ${exactTimes}`
  }

  // 9. General fallback for valid complex expressions
  const segments: string[] = []
  if (exactTimes) {
    segments.push(locale === 'en' ? `At ${exactTimes}` : exactTimes)
  } else {
    segments.push(`${minuteF} ${hourF}`)
  }

  if (!parsed.months.wildcard) {
    const monthNames = MONTH_LABELS[locale]
    const list = joinList(
      parsed.months.values.map((mo) => monthNames[mo - 1] ?? String(mo)),
      locale,
    )
    segments.push(locale === 'en' ? `in ${list}` : list)
  }
  if (!parsed.doms.wildcard) {
    const list = joinList(parsed.doms.values.map(String), locale)
    if (locale === 'zh') segments.push(`${list} 日`)
    else if (locale === 'ja') segments.push(`${list} 日`)
    else segments.push(`on day ${list}`)
  }
  if (!parsed.dows.wildcard) {
    segments.push(formatWeekdays(parsed.dows.values, locale))
  }

  return segments.join(locale === 'en' ? ', ' : locale === 'ja' ? '、' : '，') || `${minuteF} ${hourF} ${domF} ${monthF} ${dowF}`
}
