import { CalendarDays, ChevronLeft, ChevronRight } from 'lucide-react'
import { useState } from 'react'
import { Button } from './Button'
import { cn } from './cn'
import { Popover, PopoverContent, PopoverTrigger, type PopoverContentProps } from './Popover'
import { SelectButton, SelectClearButton, type SelectButtonProps } from './Select'
import { useUiLabels } from './ui-labels'

/** Calendar date range using timezone-free local ISO dates (`YYYY-MM-DD`). */
export interface DateRangeValue {
  readonly start?: string
  readonly end?: string
}

export interface DateRangePreset {
  readonly label: string
  readonly range: DateRangeValue
}

export interface DateRangePickerProps {
  readonly value?: DateRangeValue
  readonly onValueChange: (value: DateRangeValue | undefined) => void
  readonly presets?: readonly DateRangePreset[]
  readonly placeholder?: string
  readonly locale?: string
  /** Inclusive earliest selectable date (`YYYY-MM-DD`). */
  readonly minDate?: string
  /** Inclusive latest selectable date (`YYYY-MM-DD`). */
  readonly maxDate?: string
  readonly clearable?: boolean
  readonly clearLabel?: string
  readonly disabled?: boolean
  readonly size?: SelectButtonProps['size']
  readonly align?: PopoverContentProps['align']
  readonly side?: PopoverContentProps['side']
  readonly 'aria-label'?: string
  readonly className?: string
}

function toIsoDate(year: number, monthIndex: number, day: number): string {
  const y = String(year).padStart(4, '0')
  const m = String(monthIndex + 1).padStart(2, '0')
  const d = String(day).padStart(2, '0')
  return `${y}-${m}-${d}`
}

function parseIsoDate(iso?: string): { year: number; month: number; day: number } | null {
  if (!iso) return null
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(iso)
  if (!match) return null
  const year = Number(match[1])
  const month = Number(match[2]) - 1
  const day = Number(match[3])
  if (month < 0 || month > 11 || day < 1 || day > 31) return null
  return { year, month, day }
}

function todayIso(): string {
  const now = new Date()
  return toIsoDate(now.getFullYear(), now.getMonth(), now.getDate())
}

function formatIsoDisplay(iso: string, locale: string): string {
  const parsed = parseIsoDate(iso)
  if (!parsed) return iso
  const date = new Date(parsed.year, parsed.month, parsed.day)
  try {
    return new Intl.DateTimeFormat(locale, { dateStyle: 'medium' }).format(date)
  } catch {
    return iso
  }
}

function formatMonthHeading(year: number, month: number, locale: string): string {
  const date = new Date(year, month, 1)
  try {
    return new Intl.DateTimeFormat(locale, { month: 'long', year: 'numeric' }).format(date)
  } catch {
    return `${year}-${String(month + 1).padStart(2, '0')}`
  }
}

function getWeekdayLabels(locale: string): string[] {
  // 2024-01-07 is a Sunday
  const labels: string[] = []
  let formatter: Intl.DateTimeFormat | null = null
  try {
    formatter = new Intl.DateTimeFormat(locale, { weekday: 'short' })
  } catch {
    formatter = null
  }
  const fallback = ['Su', 'Mo', 'Tu', 'We', 'Th', 'Fr', 'Sa']
  for (let i = 0; i < 7; i += 1) {
    if (formatter) {
      labels.push(formatter.format(new Date(2024, 0, 7 + i)))
    } else {
      labels.push(fallback[i] ?? '')
    }
  }
  return labels
}

interface CalendarCell {
  readonly iso: string
  readonly day: number
  readonly inMonth: boolean
}

function buildMonthGrid(year: number, month: number): CalendarCell[] {
  const firstDayOfWeek = new Date(year, month, 1).getDay()
  const daysInMonth = new Date(year, month + 1, 0).getDate()
  const prevMonthDate = new Date(year, month, 0)
  const prevYear = prevMonthDate.getFullYear()
  const prevMonth = prevMonthDate.getMonth()
  const daysInPrevMonth = prevMonthDate.getDate()

  const nextMonthDate = new Date(year, month + 1, 1)
  const nextYear = nextMonthDate.getFullYear()
  const nextMonth = nextMonthDate.getMonth()

  const cells: CalendarCell[] = []

  for (let i = firstDayOfWeek - 1; i >= 0; i -= 1) {
    const day = daysInPrevMonth - i
    cells.push({ iso: toIsoDate(prevYear, prevMonth, day), day, inMonth: false })
  }
  for (let day = 1; day <= daysInMonth; day += 1) {
    cells.push({ iso: toIsoDate(year, month, day), day, inMonth: true })
  }
  const remaining = (7 - (cells.length % 7)) % 7
  for (let day = 1; day <= remaining; day += 1) {
    cells.push({ iso: toIsoDate(nextYear, nextMonth, day), day, inMonth: false })
  }
  return cells
}

function sameRange(a?: DateRangeValue, b?: DateRangeValue): boolean {
  return (a?.start ?? '') === (b?.start ?? '') && (a?.end ?? '') === (b?.end ?? '')
}

export function DateRangePicker({
  value,
  onValueChange,
  presets,
  placeholder,
  locale,
  minDate,
  maxDate,
  clearable = true,
  clearLabel,
  disabled = false,
  size = 'md',
  align = 'start',
  side = 'bottom',
  'aria-label': ariaLabel,
  className,
}: DateRangePickerProps) {
  const labels = useUiLabels()
  const effectivePlaceholder = placeholder ?? labels.selectDateRange
  const effectiveLocale = locale ?? labels.locale
  const [open, setOpen] = useState(false)
  const [today] = useState(() => todayIso())

  const initialAnchor = parseIsoDate(value?.start) ?? parseIsoDate(today) ?? { year: 2026, month: 0, day: 1 }
  const [viewYear, setViewYear] = useState(initialAnchor.year)
  const [viewMonth, setViewMonth] = useState(initialAnchor.month)
  const [pendingStart, setPendingStart] = useState<string | null>(null)
  const [hoveredDate, setHoveredDate] = useState<string | null>(null)

  const activePreset = presets?.find((preset) => sameRange(preset.range, value))
  const hasValue = Boolean(value?.start)

  const triggerLabel = activePreset
    ? activePreset.label
    : value?.start
      ? value.end && value.end !== value.start
        ? `${formatIsoDisplay(value.start, effectiveLocale)} – ${formatIsoDisplay(value.end, effectiveLocale)}`
        : formatIsoDisplay(value.start, effectiveLocale)
      : undefined

  function handleOpenChange(nextOpen: boolean) {
    setOpen(nextOpen)
    if (nextOpen) {
      const anchor = parseIsoDate(value?.start) ?? parseIsoDate(today)
      if (anchor) {
        setViewYear(anchor.year)
        setViewMonth(anchor.month)
      }
      setPendingStart(null)
      setHoveredDate(null)
    }
  }

  function stepMonth(delta: number) {
    const next = new Date(viewYear, viewMonth + delta, 1)
    setViewYear(next.getFullYear())
    setViewMonth(next.getMonth())
  }

  function isDisabledDate(iso: string): boolean {
    if (minDate && iso < minDate) return true
    if (maxDate && iso > maxDate) return true
    return false
  }

  function handleDayClick(iso: string) {
    if (isDisabledDate(iso)) return
    if (pendingStart === null) {
      setPendingStart(iso)
      return
    }
    const start = pendingStart <= iso ? pendingStart : iso
    const end = pendingStart <= iso ? iso : pendingStart
    setPendingStart(null)
    setHoveredDate(null)
    onValueChange({ start, end })
    setOpen(false)
  }

  function handlePresetClick(preset: DateRangePreset) {
    setPendingStart(null)
    setHoveredDate(null)
    onValueChange(preset.range)
    const anchor = parseIsoDate(preset.range.start)
    if (anchor) {
      setViewYear(anchor.year)
      setViewMonth(anchor.month)
    }
    setOpen(false)
  }

  function handleClear() {
    setPendingStart(null)
    setHoveredDate(null)
    onValueChange(undefined)
    setOpen(false)
  }

  // Compute effective preview range while user is mid-selection
  let rangeStart = value?.start ?? ''
  let rangeEnd = value?.end ?? value?.start ?? ''
  if (pendingStart !== null) {
    const previewOther = hoveredDate ?? pendingStart
    rangeStart = pendingStart <= previewOther ? pendingStart : previewOther
    rangeEnd = pendingStart <= previewOther ? previewOther : pendingStart
  }

  const cells = buildMonthGrid(viewYear, viewMonth)
  const weekdays = getWeekdayLabels(effectiveLocale)
  const canInlineClear = Boolean(clearable && hasValue && !disabled)

  return (
    <div className={cn('relative inline-flex w-full min-w-0 max-w-full items-center', className)}>
      <Popover open={open} onOpenChange={handleOpenChange}>
        <PopoverTrigger
          disabled={disabled}
          aria-label={ariaLabel ?? effectivePlaceholder}
          render={
            <SelectButton
              size={size}
              placeholder={effectivePlaceholder}
              leading={<CalendarDays size={15} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />}
              clearable={canInlineClear}
              className="tabular-nums"
            >
              {triggerLabel}
            </SelectButton>
          }
        />

        <PopoverContent side={side} align={align} className="w-auto max-w-[calc(100vw-24px)] p-0">
          <div className="flex flex-col sm:flex-row">
            {presets && presets.length > 0 && (
              <div className="flex flex-row flex-wrap gap-1 border-b border-line p-2 sm:w-36 sm:flex-col sm:flex-nowrap sm:border-r sm:border-b-0">
                {presets.map((preset) => {
                  const isActive = activePreset?.label === preset.label
                  return (
                    <button
                      key={preset.label}
                      type="button"
                      data-active={isActive ? 'true' : undefined}
                      onClick={() => handlePresetClick(preset)}
                      className={cn(
                        'menu-item px-2.5 py-1.5 text-left text-[13px] text-ink-2 outline-none hover:bg-hover-soft hover:text-ink focus-visible:bg-hover-soft',
                        isActive && 'bg-selected font-medium text-ink',
                      )}
                    >
                      {preset.label}
                    </button>
                  )
                })}
              </div>
            )}

            <div className="p-3">
              <div className="mb-2 flex items-center justify-between gap-2">
                <button
                  type="button"
                  aria-label={labels.previousMonth}
                  onClick={() => stepMonth(-1)}
                  className="grid size-7 place-items-center rounded-lg text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:ring-2 focus-visible:ring-accent"
                >
                  <ChevronLeft size={15} strokeWidth={1.75} aria-hidden="true" />
                </button>
                <span className="text-[13.5px] font-medium text-ink select-none">
                  {formatMonthHeading(viewYear, viewMonth, effectiveLocale)}
                </span>
                <button
                  type="button"
                  aria-label={labels.nextMonth}
                  onClick={() => stepMonth(1)}
                  className="grid size-7 place-items-center rounded-lg text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:ring-2 focus-visible:ring-accent"
                >
                  <ChevronRight size={15} strokeWidth={1.75} aria-hidden="true" />
                </button>
              </div>

              <div className="grid grid-cols-7 text-center">
                {weekdays.map((dayLabel, idx) => (
                  <span
                    key={idx}
                    className="flex h-7 w-8 items-center justify-center text-[11.5px] font-medium text-ink-3 select-none"
                  >
                    {dayLabel}
                  </span>
                ))}

                {cells.map((cell) => {
                  const dayDisabled = isDisabledDate(cell.iso)
                  const isStart = Boolean(rangeStart) && cell.iso === rangeStart
                  const isEnd = Boolean(rangeEnd) && cell.iso === rangeEnd
                  const isEndpoint = isStart || isEnd
                  const inRange =
                    Boolean(rangeStart && rangeEnd) &&
                    cell.iso >= rangeStart &&
                    cell.iso <= rangeEnd
                  const isToday = cell.iso === today

                  return (
                    <div
                      key={cell.iso}
                      className={cn(
                        'my-0.5 flex items-center justify-center',
                        inRange && 'bg-selected',
                        isStart && 'rounded-l-lg',
                        isEnd && 'rounded-r-lg',
                      )}
                    >
                      <button
                        type="button"
                        disabled={dayDisabled}
                        onClick={() => handleDayClick(cell.iso)}
                        onPointerEnter={() => {
                          if (pendingStart !== null && !dayDisabled) {
                            setHoveredDate(cell.iso)
                          }
                        }}
                        className={cn(
                          'grid size-8 place-items-center rounded-lg text-[13px] tabular-nums outline-none focus-visible:ring-2 focus-visible:ring-accent disabled:pointer-events-none disabled:opacity-30',
                          !cell.inMonth && !isEndpoint && 'text-ink-3/60',
                          cell.inMonth && !isEndpoint && 'text-ink',
                          !isEndpoint && 'hover:bg-hover',
                          isEndpoint && 'bg-send-neutral font-medium text-send-neutral-ink',
                          isToday && !isEndpoint && 'font-semibold text-accent',
                        )}
                      >
                        {cell.day}
                      </button>
                    </div>
                  )
                })}
              </div>

              {clearable && hasValue && (
                <div className="mt-2 flex justify-end border-t border-line pt-2">
                  <Button type="button" variant="ghost" size="xs" onClick={handleClear}>
                    {clearLabel ?? labels.clear}
                  </Button>
                </div>
              )}
            </div>
          </div>
        </PopoverContent>
      </Popover>

      {canInlineClear && <SelectClearButton label={clearLabel ?? labels.clear} onClear={handleClear} />}
    </div>
  )
}
