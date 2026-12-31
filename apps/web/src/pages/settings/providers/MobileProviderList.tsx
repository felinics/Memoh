import { GroupedCard, Skeleton, StatusDot } from '@memohai/ui'
import { Boxes, ChevronRight } from 'lucide-react'
import type { ReactNode } from 'react'

export interface MobileProviderListItem {
  readonly key: string
  readonly name: string
  readonly subtitle?: string
  readonly enabled?: boolean
  readonly leading: ReactNode
  readonly modelCount?: number
  readonly onClick: () => void
}

export interface MobileProviderListProps {
  readonly items: readonly MobileProviderListItem[]
}

export function MobileProviderList({ items }: MobileProviderListProps) {
  return (
    <GroupedCard mobile dividerInset="64px 1rem">
      {items.map((item) => (
        <button
          key={item.key}
          type="button"
          onClick={item.onClick}
          className="relative flex min-h-[58px] w-full items-center gap-3 px-4 py-3 text-left outline-none select-none"
        >
          <span className="relative flex size-9 shrink-0 items-center justify-center">
            {item.leading}
            {item.enabled && (
              <StatusDot
                status="ok"
                size="sm"
                className="absolute -right-0.5 -bottom-0.5 ring-2 ring-surface"
              />
            )}
          </span>

          <span className="min-w-0 flex-1">
            <span className="block truncate text-[15px] leading-snug font-medium text-ink">
              {item.name}
            </span>
            {item.subtitle && (
              <span className="mt-0.5 block truncate text-[12.5px] leading-snug text-ink-3">
                {item.subtitle}
              </span>
            )}
          </span>

          {item.modelCount !== undefined && item.modelCount > 0 && (
            <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-inset px-2 py-0.5 text-[12px] text-ink-3 tabular-nums">
              <Boxes size={12.5} strokeWidth={1.65} aria-hidden="true" />
              <span>{item.modelCount}</span>
            </span>
          )}

          <ChevronRight
            size={17}
            strokeWidth={1.75}
            className="shrink-0 text-ink-3"
            aria-hidden="true"
          />
        </button>
      ))}
    </GroupedCard>
  )
}

export function MobileProviderListSkeleton({ count = 4 }: { readonly count?: number }) {
  return (
    <GroupedCard
      data-slot="mobile-provider-list-skeleton"
      mobile
      dividerInset="64px 1rem"
    >
      {Array.from({ length: count }, (_, index) => (
        <div key={index} className="relative flex min-h-[58px] items-center gap-3 px-4 py-3">
          <Skeleton className="size-9 shrink-0 rounded-full" />
          <div className="min-w-0 flex-1 space-y-1.5">
            <Skeleton className="h-4 w-2/5 rounded-md" />
            <Skeleton className="h-3 w-3/5 rounded-md" />
          </div>
        </div>
      ))}
    </GroupedCard>
  )
}
