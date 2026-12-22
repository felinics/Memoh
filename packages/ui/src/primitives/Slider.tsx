import { Slider as BaseSlider } from '@base-ui/react/slider'
import type { Ref } from 'react'
import { cn } from './cn'

export interface SliderProps<Value extends number | readonly number[] = number>
  extends Omit<
    BaseSlider.Root.Props<Value>,
    'className' | 'children' | 'onValueChange' | 'onValueCommitted'
  > {
  readonly onValueChange?: (value: Value) => void
  readonly onValueCommitted?: (value: Value) => void
  readonly 'aria-label'?: string
  readonly className?: string
  readonly ref?: Ref<HTMLDivElement>
}

export function Slider<Value extends number | readonly number[] = number>({
  value,
  defaultValue,
  min = 0,
  max = 100,
  step = 1,
  disabled = false,
  orientation = 'horizontal',
  onValueChange,
  onValueCommitted,
  'aria-label': ariaLabel,
  className,
  ref,
  ...rest
}: SliderProps<Value>) {
  const thumbCount = Array.isArray(value)
    ? value.length
    : Array.isArray(defaultValue)
      ? defaultValue.length
      : 1

  const isVertical = orientation === 'vertical'

  return (
    <BaseSlider.Root<Value>
      ref={ref}
      value={value}
      defaultValue={defaultValue}
      min={min}
      max={max}
      step={step}
      disabled={disabled}
      orientation={orientation}
      onValueChange={(next) => onValueChange?.(next as Value)}
      onValueCommitted={(next) => onValueCommitted?.(next as Value)}
      data-slot="slider"
      className={cn(
        'relative flex w-full touch-none items-center select-none data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
        isVertical && 'h-full min-h-40 w-auto flex-col',
        className,
      )}
      {...rest}
    >
      <BaseSlider.Control
        className={cn(
          'flex w-full cursor-pointer items-center py-2',
          isVertical && 'h-full w-auto flex-col px-2 py-0',
        )}
      >
        <BaseSlider.Track
          data-slot="slider-track"
          className={cn(
            'relative grow rounded-full bg-switch-off',
            isVertical ? 'h-full w-1.5' : 'h-1.5 w-full',
          )}
        >
          <BaseSlider.Indicator
            data-slot="slider-indicator"
            className="rounded-full bg-accent"
          />
          {Array.from({ length: thumbCount }, (_, idx) => (
            <BaseSlider.Thumb
              key={idx}
              index={idx}
              aria-label={ariaLabel}
              data-slot="slider-thumb"
              className="block size-4 shrink-0 cursor-pointer rounded-full border border-line-strong bg-switch-thumb-on shadow-[var(--switch-thumb-shadow)] outline-none hover:border-accent focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page disabled:pointer-events-none"
            />
          ))}
        </BaseSlider.Track>
      </BaseSlider.Control>
    </BaseSlider.Root>
  )
}
