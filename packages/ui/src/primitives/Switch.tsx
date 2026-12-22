import { Switch as BaseSwitch } from '@base-ui/react/switch'
import type { Ref } from 'react'
import { cn } from './cn'

export interface SwitchTrackProps {
  readonly checked: boolean
  readonly className?: string
}

/** Pure visual switch track for rows that themselves act as the interactive control. */
export function SwitchTrack({ checked, className }: SwitchTrackProps) {
  return (
    <span
      aria-hidden="true"
      className={cn(
        'flex h-5 w-8 shrink-0 items-center rounded-full p-0.5',
        checked ? 'bg-switch-on' : 'bg-switch-off',
        className,
      )}
    >
      <span
        className={cn(
          'size-4 shrink-0 rounded-full shadow-[var(--switch-thumb-shadow)] transition-[translate] duration-[var(--switch-dur)] ease-[var(--switch-ease)] motion-reduce:transition-none',
          checked ? 'translate-x-3 bg-switch-thumb-on' : 'translate-x-0 bg-switch-thumb-on',
        )}
      />
    </span>
  )
}

export interface SwitchProps
  extends Omit<BaseSwitch.Root.Props, 'className' | 'children' | 'onCheckedChange'> {
  readonly label?: string
  readonly onCheckedChange?: (checked: boolean) => void
  readonly className?: string
  readonly ref?: Ref<HTMLElement>
}

export function Switch({
  label,
  checked,
  defaultChecked,
  onCheckedChange,
  disabled,
  className,
  ref,
  'aria-label': ariaLabel,
  ...rest
}: SwitchProps) {
  return (
    <BaseSwitch.Root
      ref={ref}
      checked={checked}
      defaultChecked={defaultChecked}
      disabled={disabled}
      aria-label={ariaLabel ?? label}
      onCheckedChange={(nextChecked) => onCheckedChange?.(nextChecked)}
      className={cn(
        'group flex h-5 w-8 shrink-0 items-center rounded-full bg-switch-off p-0.5 outline-none data-[checked]:bg-switch-on focus-visible:shadow-[0_0_0_2px_var(--page),0_0_0_4px_var(--accent)] disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        className,
      )}
      {...rest}
    >
      <BaseSwitch.Thumb className="size-4 shrink-0 translate-x-0 rounded-full bg-switch-thumb-on shadow-[var(--switch-thumb-shadow)] transition-[translate] duration-[var(--switch-dur)] ease-[var(--switch-ease)] data-[checked]:translate-x-3 motion-reduce:transition-none" />
    </BaseSwitch.Root>
  )
}
