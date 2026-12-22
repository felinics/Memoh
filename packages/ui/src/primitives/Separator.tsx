import { Separator as BaseSeparator } from '@base-ui/react/separator'
import type { Ref } from 'react'
import { cn } from './cn'

export interface SeparatorProps extends Omit<BaseSeparator.Props, 'className'> {
  readonly tone?: 'subtle' | 'strong'
  readonly className?: string
  readonly ref?: Ref<HTMLDivElement>
}

export function Separator({
  orientation = 'horizontal',
  tone = 'subtle',
  className,
  ref,
  ...rest
}: SeparatorProps) {
  return (
    <BaseSeparator
      ref={ref}
      orientation={orientation}
      className={cn(
        'shrink-0',
        tone === 'strong' ? 'bg-line-strong' : 'bg-line',
        orientation === 'vertical' ? 'h-full w-px' : 'h-px w-full',
        className,
      )}
      {...rest}
    />
  )
}
