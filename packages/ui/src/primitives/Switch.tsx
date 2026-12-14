import { Switch as BaseSwitch } from '@base-ui/react/switch';
import { cn } from './cn';

export interface SwitchProps {
  readonly id?: string;
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
  readonly ariaLabel?: string;
  readonly className?: string;
}

export function Switch({ id, checked, onCheckedChange, disabled = false, ariaLabel, className }: SwitchProps) {
  return (
    <BaseSwitch.Root
      id={id}
      checked={checked}
      onCheckedChange={onCheckedChange}
      disabled={disabled}
      aria-label={ariaLabel}
      className={cn(
        'relative inline-flex h-[22px] w-[38px] shrink-0 items-center rounded-full p-0.5 outline-none transition-colors focus-visible:ring-2 focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-45 data-[disabled]:cursor-not-allowed data-[disabled]:opacity-45 aria-[disabled=true]:cursor-not-allowed aria-[disabled=true]:opacity-45',
        disabled ? 'cursor-not-allowed opacity-45' : 'cursor-pointer',
        checked ? 'bg-switch-on' : 'bg-switch-off',
        className,
      )}
    >
      <BaseSwitch.Thumb
        className={cn(
          'block size-[18px] rounded-full bg-switch-thumb-on transition-transform duration-150',
          checked ? 'translate-x-4' : 'translate-x-0',
        )}
      />
    </BaseSwitch.Root>
  );
}
