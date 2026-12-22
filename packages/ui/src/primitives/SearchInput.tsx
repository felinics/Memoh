import { Search, X } from 'lucide-react'
import { useRef, type RefObject } from 'react'
import { cn } from './cn'
import { BorderlessFields } from './field-surface'
import { IconButton } from './IconButton'
import { Input, type InputProps } from './Input'
import { useUiLabels } from './ui-labels'

export interface SearchInputProps extends Omit<InputProps,
  'type' | 'value' | 'defaultValue' | 'onValueChange' | 'onChange' | 'leading' | 'ref' | 'size' | 'inputClassName'
> {
  readonly ref?: RefObject<HTMLInputElement | null>
  readonly value: string
  readonly onValueChange: (value: string) => void
  readonly onClear?: () => void
  readonly variant?: 'field' | 'menu'
}

/** Menus supply their own surface. Borderless fields default to a pill in toolbars. */
export function SearchInput({
  ref, value, onValueChange, onClear, variant = 'field', shape = 'pill', className, trailing, ...props
}: SearchInputProps) {
  const labels = useUiLabels()
  const localRef = useRef<HTMLInputElement>(null)
  const input = ref ?? localRef
  const menu = variant === 'menu'
  const field = (
    <Input
      ref={input}
      type="search"
      shape={menu ? 'control' : shape}
      enterKeyHint="search"
      autoCapitalize="off"
      autoComplete="off"
      placeholder={labels.searchPlaceholder}
      aria-label={props.placeholder ?? labels.searchPlaceholder}
      {...props}
      value={value}
      onChange={(event) => onValueChange(event.target.value)}
      className={cn('shrink-0', menu && 'rounded-none border-0 bg-transparent px-2.5', className)}
      inputClassName="select-text [&::-webkit-search-cancel-button]:hidden"
      leading={<Search size={15} strokeWidth={1.75} aria-hidden />}
      trailing={trailing || value ? (
        <>
          {trailing}
          {value && !props.disabled && !props.readOnly && (
            <IconButton
              label={labels.clear}
              size="xs"
              quiet
              tip={false}
              onClick={() => {
                if (onClear) onClear()
                else onValueChange('')
                input.current?.focus()
              }}
            >
              <X size={14} strokeWidth={1.75} aria-hidden />
            </IconButton>
          )}
        </>
      ) : undefined}
    />
  )
  return <BorderlessFields value={!menu}>{field}</BorderlessFields>
}
