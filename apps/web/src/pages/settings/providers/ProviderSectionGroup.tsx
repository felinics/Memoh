import { SurfaceCard, cn, useUiTarget } from '@memohai/ui'
import type { ReactNode } from 'react'

export interface ProviderSectionGroupProps {
  readonly target?: string
  readonly title?: string
  readonly description?: string
  readonly actions?: ReactNode
  readonly className?: string
  readonly children: ReactNode
}

/**
 * Bare titled section heading a card grid (no card-in-card wrapper), matching 1.0 SectionGroup.
 */
export function ProviderSectionGroup({
  target,
  title,
  description,
  actions,
  className,
  children,
}: ProviderSectionGroupProps) {
  const { ref, targetProps } = useUiTarget(target)
  return (
    <section ref={ref} {...targetProps} className={cn('space-y-2.5', className)}>
      {(title || description || actions) && (
        <div className="flex items-center justify-between gap-4">
          <div className="min-w-0 px-3.5">
            {title && (
              <h2 className="text-[13.5px] leading-snug font-medium text-ink max-md:text-[12.5px] max-md:text-ink-3">
                {title}
              </h2>
            )}
            {description && (
              <p className="mt-0.5 text-[12.5px] leading-relaxed text-ink-3">{description}</p>
            )}
          </div>
          {actions && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
        </div>
      )}
      {children}
    </section>
  )
}

export interface ProviderIdentityCardProps {
  readonly name?: string
  readonly subtitle?: string
  readonly media?: 'avatar' | 'bare'
  readonly leading: ReactNode
  readonly actions?: ReactNode
  readonly className?: string
}

/**
 * Shared provider detail identity header matching 1.0 ProviderIdentityCard.
 */
export function ProviderIdentityCard({
  name = '',
  subtitle,
  media = 'avatar',
  leading,
  actions,
  className,
}: ProviderIdentityCardProps) {
  return (
    <SurfaceCard padding="sm" className={cn('flex items-center gap-3 p-3.5', className)}>
      <span
        className={cn(
          'flex size-9 shrink-0 items-center justify-center',
          media === 'avatar' && 'rounded-full bg-avatar-bg',
        )}
      >
        {leading}
      </span>
      <div className="min-w-0 flex-1">
        <h2 className="truncate text-[14.5px] leading-snug font-semibold text-ink">{name}</h2>
        {subtitle && <p className="mt-0.5 truncate text-[12.5px] text-ink-3">{subtitle}</p>}
      </div>
      {actions && <div className="ml-auto flex shrink-0 items-center gap-2">{actions}</div>}
    </SurfaceCard>
  )
}
