import { Switch as BaseSwitch } from '@base-ui/react/switch';
import type { Ref } from 'react';
import { cn } from './cn';

export interface SwitchTrackProps {
  readonly checked: boolean;
  readonly className?: string;
}

/** Pure visual switch track for rows that themselves act as the interactive control. */
export function SwitchTrack({ checked, className }: SwitchTrackProps) {
  return (
    <span
      data-slot="switch-track"
      aria-hidden="true"
      className={cn(
        'flex h-5 w-8 shrink-0 items-center rounded-full p-0.5',
        checked ? 'bg-switch-on' : 'bg-switch-off',
        className,
      )}
    >
      <span
        className={cn(
          'size-4 shrink-0 rounded-full bg-switch-thumb-on shadow-[var(--switch-thumb-shadow)] transition-[translate,transform] duration-[var(--switch-dur)] ease-[var(--switch-ease)] motion-reduce:transition-none',
          checked ? 'translate-x-3' : 'translate-x-0',
        )}
      />
    </span>
  );
}

export interface SwitchProps {
  readonly id?: string;
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
  readonly ariaLabel?: string;
  readonly 'aria-label'?: string;
  readonly className?: string;
  readonly ref?: Ref<HTMLElement>;
}

export function Switch({
  id,
  checked,
  onCheckedChange,
  disabled = false,
  ariaLabel,
  'aria-label': ariaLabelAttr,
  className,
  ref,
}: SwitchProps) {
  return (
    <BaseSwitch.Root
      ref={ref}
      id={id}
      checked={checked}
      onCheckedChange={onCheckedChange}
      disabled={disabled}
      aria-label={ariaLabelAttr ?? ariaLabel}
      className={cn(
        'group relative inline-flex h-5 w-8 shrink-0 items-center rounded-full bg-switch-off p-0.5 outline-none transition-colors focus-visible:shadow-[0_0_0_2px_var(--page),0_0_0_4px_var(--accent)] disabled:cursor-not-allowed disabled:opacity-45 data-[checked]:bg-switch-on data-[disabled]:cursor-not-allowed data-[disabled]:opacity-45 aria-[disabled=true]:cursor-not-allowed aria-[disabled=true]:opacity-45',
        disabled ? 'cursor-not-allowed opacity-45' : 'cursor-pointer',
        checked ? 'bg-switch-on' : 'bg-switch-off',
        className,
      )}
    >
      <BaseSwitch.Thumb
        className={cn(
          'block size-4 shrink-0 rounded-full bg-switch-thumb-on shadow-[var(--switch-thumb-shadow)] transition-[translate,transform] duration-[var(--switch-dur)] ease-[var(--switch-ease)] data-[checked]:translate-x-3 motion-reduce:transition-none',
          checked ? 'translate-x-3' : 'translate-x-0',
        )}
      />
    </BaseSwitch.Root>
  );
}
