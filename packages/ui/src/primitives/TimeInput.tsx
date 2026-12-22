import { useRef, useState, type KeyboardEvent } from 'react'
import { cn } from './cn'
import { fieldInput, useFieldSurface, type FieldSize } from './field-surface'

export interface TimeInputProps {
  /** `"HH:MM"` 24-hour string (alternative to `hour` + `minute`). */
  readonly value?: string
  readonly onValueChange?: (value: string) => void
  /** Hour (`0`..`23`) when controlling segments individually. */
  readonly hour?: number
  /** Minute (`0`..`59`) when controlling segments individually. */
  readonly minute?: number
  readonly onHourChange?: (hour: number) => void
  readonly onMinuteChange?: (minute: number) => void
  readonly size?: FieldSize
  readonly invalid?: boolean
  readonly disabled?: boolean
  readonly id?: string
  readonly 'aria-label'?: string
  readonly hourAriaLabel?: string
  readonly minuteAriaLabel?: string
  readonly className?: string
}

function clamp(n: number, min: number, max: number): number {
  if (!Number.isFinite(n)) return min
  return Math.max(min, Math.min(max, Math.round(n)))
}

function pad2(n: number, max: number): string {
  return String(clamp(n, 0, max)).padStart(2, '0')
}

function parseValue(value?: string): { hour: number; minute: number } {
  if (!value) return { hour: 0, minute: 0 }
  const match = /^(\d{1,2}):(\d{1,2})$/.exec(value.trim())
  if (!match) return { hour: 0, minute: 0 }
  return {
    hour: clamp(Number(match[1]), 0, 23),
    minute: clamp(Number(match[2]), 0, 59),
  }
}

/**
 * 24-hour `HH:MM` time input styled with 1.5 tokens. Supports direct typing with auto-advance,
 * ArrowUp/ArrowDown wrap-around, and either `"HH:MM"` or numeric `hour`/`minute` bindings.
 */
export function TimeInput({
  value,
  onValueChange,
  hour: hourProp,
  minute: minuteProp,
  onHourChange,
  onMinuteChange,
  size = 'md',
  invalid = false,
  disabled = false,
  id,
  'aria-label': ariaLabel,
  hourAriaLabel,
  minuteAriaLabel,
  className,
}: TimeInputProps) {
  const surface = useFieldSurface(true, invalid, size)
  const hourRef = useRef<HTMLInputElement>(null)
  const minuteRef = useRef<HTMLInputElement>(null)

  const parsed = value !== undefined ? parseValue(value) : undefined
  const resolvedHour = clamp(hourProp ?? parsed?.hour ?? 0, 0, 23)
  const resolvedMinute = clamp(minuteProp ?? parsed?.minute ?? 0, 0, 59)

  const [draftHour, setDraftHour] = useState<string | null>(null)
  const [draftMinute, setDraftMinute] = useState<string | null>(null)

  const hourDisplay = draftHour ?? pad2(resolvedHour, 23)
  const minuteDisplay = draftMinute ?? pad2(resolvedMinute, 59)

  function commit(nextHour: number, nextMinute: number) {
    const h = clamp(nextHour, 0, 23)
    const m = clamp(nextMinute, 0, 59)
    if (h !== resolvedHour) onHourChange?.(h)
    if (m !== resolvedMinute) onMinuteChange?.(m)
    onValueChange?.(`${pad2(h, 23)}:${pad2(m, 59)}`)
  }

  function handleHourChange(rawInput: string) {
    const digits = rawInput.replace(/\D/g, '').slice(0, 2)
    if (digits.length === 2) {
      const nextHour = clamp(Number.parseInt(digits, 10), 0, 23)
      setDraftHour(null)
      commit(nextHour, resolvedMinute)
      minuteRef.current?.focus()
      minuteRef.current?.select()
      return
    }
    setDraftHour(digits)
  }

  function handleHourBlur() {
    if (draftHour === null) return
    const parsedNum = Number.parseInt(draftHour || '0', 10)
    setDraftHour(null)
    commit(Number.isNaN(parsedNum) ? 0 : parsedNum, resolvedMinute)
  }

  function handleHourKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === ':' || event.key === 'ArrowRight') {
      event.preventDefault()
      minuteRef.current?.focus()
      minuteRef.current?.select()
    } else if (event.key === 'ArrowUp') {
      event.preventDefault()
      setDraftHour(null)
      commit((resolvedHour + 1) % 24, resolvedMinute)
    } else if (event.key === 'ArrowDown') {
      event.preventDefault()
      setDraftHour(null)
      commit((resolvedHour + 23) % 24, resolvedMinute)
    }
  }

  function handleMinuteChange(rawInput: string) {
    const digits = rawInput.replace(/\D/g, '').slice(0, 2)
    if (digits.length === 2) {
      const nextMinute = clamp(Number.parseInt(digits, 10), 0, 59)
      setDraftMinute(null)
      commit(resolvedHour, nextMinute)
      return
    }
    setDraftMinute(digits)
  }

  function handleMinuteBlur() {
    if (draftMinute === null) return
    const parsedNum = Number.parseInt(draftMinute || '0', 10)
    setDraftMinute(null)
    commit(resolvedHour, Number.isNaN(parsedNum) ? 0 : parsedNum)
  }

  function handleMinuteKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === 'ArrowUp') {
      event.preventDefault()
      setDraftMinute(null)
      commit(resolvedHour, (resolvedMinute + 1) % 60)
    } else if (event.key === 'ArrowDown') {
      event.preventDefault()
      setDraftMinute(null)
      commit(resolvedHour, (resolvedMinute + 59) % 60)
    } else if (event.key === 'ArrowLeft') {
      const input = event.currentTarget
      if (input.selectionStart === 0 && input.selectionEnd === 0) {
        event.preventDefault()
        hourRef.current?.focus()
        hourRef.current?.select()
      }
    }
  }

  return (
    <div
      role="group"
      aria-label={ariaLabel}
      data-slot="time-input"
      className={cn('inline-flex items-center', surface, className)}
    >
      <input
        ref={hourRef}
        id={id}
        type="text"
        inputMode="numeric"
        placeholder="00"
        maxLength={2}
        disabled={disabled}
        aria-label={hourAriaLabel ?? (ariaLabel ? `${ariaLabel} (HH)` : 'HH')}
        aria-invalid={invalid || undefined}
        value={hourDisplay}
        onChange={(event) => handleHourChange(event.target.value)}
        onBlur={handleHourBlur}
        onFocus={(event) => event.currentTarget.select()}
        onKeyDown={handleHourKeyDown}
        className={cn(fieldInput, 'w-6 text-center tabular-nums')}
      />
      <span aria-hidden="true" className="px-0.5 text-ink-3 select-none">
        :
      </span>
      <input
        ref={minuteRef}
        type="text"
        inputMode="numeric"
        placeholder="00"
        maxLength={2}
        disabled={disabled}
        aria-label={minuteAriaLabel ?? (ariaLabel ? `${ariaLabel} (MM)` : 'MM')}
        aria-invalid={invalid || undefined}
        value={minuteDisplay}
        onChange={(event) => handleMinuteChange(event.target.value)}
        onBlur={handleMinuteBlur}
        onFocus={(event) => event.currentTarget.select()}
        onKeyDown={handleMinuteKeyDown}
        className={cn(fieldInput, 'w-6 text-center tabular-nums')}
      />
    </div>
  )
}
