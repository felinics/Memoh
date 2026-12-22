import { Input, SearchableSelect, SecretInput, Select } from '@memohai/ui'
import type { ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import type { FormInput } from './form'

export type FieldPresentation = Partial<Record<`data-${string}`, string>> & {
  id?: string
  inputClassName?: string
  invalid?: boolean
  autoComplete?: 'current-password' | 'new-password'
}

export function SettingsInput({ item, id, disabled = item.disabled, field, optionIcon }: {
  item: FormInput
  id: string
  disabled?: boolean
  field?: FieldPresentation
  optionIcon?: (id: string, value: string) => ReactNode
}) {
  const m = useMessages()
  const props = {
    id, disabled, value: item.value, placeholder: item.hint,
    invalid: Boolean(item.error || field?.invalid),
  }
  if (item.type === 'choice') {
    return item.search ? (
      <SearchableSelect
        {...props}
        aria-label={item.label}
        onValueChange={item.onChange}
        options={item.options.map(option => ({ ...option, icon: optionIcon?.(item.id, option.value) }))}
        searchPlaceholder={item.search.placeholder}
        emptyText={item.search.empty}
      />
    ) : (
      <Select {...props} label={item.label} variant="field" options={item.options} onValueChange={item.onChange} />
    )
  }
  if (item.format === 'password') {
    return (
      <SecretInput
        {...props}
        aria-label={item.label}
        autoComplete={field?.autoComplete}
        showLabel={field?.autoComplete && m.common_showPassword()}
        hideLabel={field?.autoComplete && m.common_hidePassword()}
        onChange={item.onChange}
      />
    )
  }
  return (
    <Input
      {...field}
      {...props}
      aria-label={item.label}
      type={item.format === 'email' ? 'email' : 'text'}
      inputMode={item.format}
      maxLength={item.maxLength}
      onChange={event => item.onChange(event.target.value)}
    />
  )
}
