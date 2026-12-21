import { createContext, useContext } from 'react';
import { cn } from './cn';

/** Scoped to the owning form, including fields in portalled dialogs. */
export const BorderlessFields = createContext(false);

export const fieldSize = {
  sm: 'h-8 px-2.5 text-[13px] leading-4 max-md:h-10 max-md:leading-5',
  md: 'h-9 px-3 text-[13.5px] leading-5 max-md:h-[var(--mobile-field-height,2.75rem)] max-md:leading-6',
  lg: 'h-10 px-3.5 text-[14px] leading-5 max-md:h-12 max-md:leading-6',
  xl: 'h-11 px-4 text-[14px] leading-5 max-md:h-12 max-md:leading-6',
} as const;

export type FieldShape = 'auto' | 'control' | 'pill';
export type FieldSize = keyof typeof fieldSize;
export type FieldSurface = 'control' | 'composer';

// Composer inputs keep a stable edge while typing. The theme supplies the
// light hairline and the transparent dark edge, including their spacing.
export function composerSurfaceClass(compact = false) {
  return cn(
    'rounded-(--composer-radius) border border-composer-border bg-composer shadow-[var(--composer-shadow)] transition-[border-color,box-shadow] duration-150 ease-[var(--ease-out)]',
    compact ? '[--composer-radius:20px]' : '[--composer-radius:24px] max-md:[--composer-radius:22px]',
  );
}

// The shell owns typography and state. A disabled accessory (e.g. clear or
// increment) must not dim an otherwise editable field.
export const fieldInput =
  'min-w-0 bg-transparent text-inherit outline-none placeholder:text-ink-3 disabled:cursor-not-allowed';

export function useControlSurface(invalid = false) {
  const borderless = useContext(BorderlessFields);
  return (
    borderless &&
    cn(
      'border-0 placeholder:text-ink-2 [&_input]:placeholder:text-ink-2 [&_[data-placeholder]]:text-ink-2 bg-hover-soft dark:bg-control hover:bg-hover dark:hover:bg-control-hover data-[popup-open]:bg-hover dark:data-[popup-open]:bg-control-hover focus-within:bg-press dark:focus-within:bg-press',
      invalid && 'ring-1 ring-danger',
    )
  );
}

export function useFieldSurface(
  invalid = false,
  size: FieldSize = 'md',
  shape: FieldShape = 'control',
  appearance: FieldSurface = 'control',
) {
  const controlSurface = useControlSurface(invalid);
  return cn(
    'rounded-control text-ink outline-none placeholder:text-ink-3 max-md:text-[16px]',
    appearance === 'composer'
      ? composerSurfaceClass()
      : 'border border-control-border bg-control hover:border-control-border-hover focus-within:border-control-border-focus',
    'disabled:cursor-not-allowed disabled:opacity-50 has-[input:disabled]:cursor-not-allowed has-[input:disabled]:opacity-50',
    fieldSize[size],
    shape === 'auto' &&
      appearance === 'control' && ['max-md:rounded-full', size === 'sm' ? 'max-md:px-3.5' : 'max-md:px-4'],
    shape === 'pill' && ['rounded-full', size === 'sm' ? 'px-3.5' : 'px-4'],
    invalid && 'border-danger hover:border-danger focus-within:border-danger',
    appearance === 'control' && controlSurface,
  );
}
