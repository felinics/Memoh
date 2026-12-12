import { Switch as BaseSwitch } from '@base-ui/react/switch';
import { cn } from '#shared/lib/cn';

export interface SwitchProps {
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
  readonly ariaLabel?: string;
}

export function Switch({ checked, onCheckedChange, disabled = false, ariaLabel }: SwitchProps) {
  return (
    <BaseSwitch.Root
      checked={checked}
      onCheckedChange={onCheckedChange}
      disabled={disabled}
      aria-label={ariaLabel}
      className={cn(
        'relative inline-flex h-[22px] w-[38px] shrink-0 items-center rounded-full p-0.5 transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer',
        checked ? 'bg-switch-on' : 'bg-switch-off',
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
