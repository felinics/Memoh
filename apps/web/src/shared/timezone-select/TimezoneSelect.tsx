import {
  SearchableSelect,
  type SearchableSelectOption,
  type SearchableSelectProps,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import {
  EMPTY_TIMEZONE_VALUE,
  getTimezoneOptions,
  getUtcOffsetLabel,
} from './timezones'

export interface TimezoneSelectProps {
  /** IANA timezone string (e.g. `'Asia/Shanghai'`), or `''` when `allowEmpty` is enabled. */
  readonly value: string
  readonly onValueChange: (timezone: string) => void
  /** Include a leading empty option (e.g. "Follow owner or system") that maps to `''`. */
  readonly allowEmpty?: boolean
  readonly emptyLabel?: string
  readonly placeholder?: string
  readonly disabled?: boolean
  readonly invalid?: boolean
  readonly size?: SearchableSelectProps['size']
  readonly variant?: SearchableSelectProps['variant']
  readonly align?: SearchableSelectProps['align']
  readonly popoverWidth?: string
  readonly id?: string
  readonly 'aria-label'?: string
  readonly className?: string
}

export function TimezoneSelect({
  value,
  onValueChange,
  allowEmpty = false,
  emptyLabel,
  placeholder,
  disabled = false,
  invalid = false,
  size = 'md',
  variant = 'field',
  align,
  popoverWidth,
  id,
  'aria-label': ariaLabel,
  className,
}: TimezoneSelectProps) {
  const m = useMessages()
  const tzOptions = getTimezoneOptions()
  const resolvedEmptyLabel = emptyLabel || m.bots_timezoneInherited()

  const options: SearchableSelectOption<string>[] = []
  if (allowEmpty) {
    options.push({
      value: EMPTY_TIMEZONE_VALUE,
      label: resolvedEmptyLabel,
      keywords: ['inherit', 'default', 'system', 'server', resolvedEmptyLabel],
    })
  }
  for (const item of tzOptions) {
    const offset = item.offset
    options.push({
      value: item.value,
      label: item.label,
      trailing: offset || undefined,
      keywords: offset ? [offset, offset.replace('GMT', 'UTC')] : undefined,
    })
  }

  const normalizedValue = allowEmpty && !value ? EMPTY_TIMEZONE_VALUE : value

  function handleChange(next: string) {
    if (allowEmpty && next === EMPTY_TIMEZONE_VALUE) {
      onValueChange('')
      return
    }
    onValueChange(next)
  }

  return (
    <SearchableSelect
      id={id}
      value={normalizedValue}
      onValueChange={handleChange}
      options={options}
      placeholder={placeholder || (allowEmpty ? resolvedEmptyLabel : m.common_searchTimezone())}
      searchPlaceholder={m.common_searchTimezone()}
      emptyText={m.common_noTimezoneFound()}
      disabled={disabled}
      invalid={invalid}
      size={size}
      variant={variant}
      align={align}
      popoverWidth={popoverWidth ?? 'min-w-[var(--anchor-width)] w-80'}
      showGroupHeaders={false}
      virtualizeThreshold={40}
      aria-label={ariaLabel ?? placeholder ?? m.common_searchTimezone()}
      renderValue={(selected) => {
        if (!selected && !value) return null
        const label = selected?.label ?? value
        if (variant === 'quiet') return label
        const offset = selected ? selected.trailing : getUtcOffsetLabel(value)
        return (
          <span className="flex min-w-0 items-center justify-between gap-2">
            <span className="truncate">{label}</span>
            {offset && <span className="shrink-0 text-[12px] text-ink-3 tabular-nums">{offset}</span>}
          </span>
        )
      }}
      className={className}
    />
  )
}
