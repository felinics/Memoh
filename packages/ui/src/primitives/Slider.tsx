import { Slider as BaseSlider } from '@base-ui/react/slider';
import type { Ref } from 'react';
import { cn } from './cn';

export interface SliderProps {
  readonly value: number;
  readonly onValueChange: (value: number) => void;
  readonly min: number;
  readonly max: number;
  readonly step?: number;
  readonly disabled?: boolean;
  readonly 'aria-label'?: string;
  readonly 'aria-valuetext'?: string;
  readonly className?: string;
  readonly ref?: Ref<HTMLDivElement>;
}

export function Slider({
  value,
  onValueChange,
  min,
  max,
  step = 1,
  disabled = false,
  'aria-label': ariaLabel,
  'aria-valuetext': ariaValueText,
  className,
  ref,
}: SliderProps) {
  return (
    <BaseSlider.Root
      ref={ref}
      value={value}
      min={min}
      max={max}
      step={step}
      disabled={disabled}
      onValueChange={(nextValue) => {
        if (typeof nextValue === 'number') {
          onValueChange(nextValue);
        }
      }}
      data-slot="slider"
      className={cn('relative flex w-full items-center', className)}
    >
      <BaseSlider.Control
        className={cn(
          'flex h-6 w-full touch-none items-center select-none',
          disabled ? 'cursor-not-allowed opacity-45' : 'cursor-pointer',
        )}
      >
        <BaseSlider.Track className="relative h-1.5 w-full overflow-hidden rounded-full bg-line-strong">
          <BaseSlider.Indicator className="h-full rounded-full bg-accent" />
        </BaseSlider.Track>
        <BaseSlider.Thumb
          aria-label={ariaLabel}
          aria-valuetext={ariaValueText}
          className="size-4 rounded-full border border-line-strong bg-raised shadow-xs outline-none transition-transform duration-100 motion-reduce:transition-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page data-[dragging]:scale-110"
        />
      </BaseSlider.Control>
    </BaseSlider.Root>
  );
}
