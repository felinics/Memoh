import type { ComponentPropsWithRef } from 'react'
import { cn } from './cn'

export type KbdProps = ComponentPropsWithRef<'kbd'>

export function Kbd({ className, ref, ...rest }: KbdProps) {
  return (
    <kbd
      ref={ref}
      data-slot="kbd"
      className={cn(
        'pointer-events-none inline-flex h-5 w-fit min-w-5 items-center justify-center gap-1 rounded-sm border border-control-border bg-control px-1.5 font-sans text-[11.5px] leading-none font-medium text-ink-2 select-none [&_svg:not([class*=size-])]:size-3',
        className,
      )}
      {...rest}
    />
  )
}

export type KbdGroupProps = ComponentPropsWithRef<'kbd'>

export function KbdGroup({ className, ref, ...rest }: KbdGroupProps) {
  return (
    <kbd
      ref={ref}
      data-slot="kbd-group"
      className={cn('inline-flex items-center gap-1 font-sans', className)}
      {...rest}
    />
  )
}
