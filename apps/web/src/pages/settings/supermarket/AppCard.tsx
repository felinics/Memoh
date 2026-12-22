import { GroupedCard, RowLabel, SettingsRow, Skeleton, SurfaceCard, cn, useIsMobileViewport } from '@memohai/ui'
import { ChevronRight, ExternalLink } from 'lucide-react'
import type { MouseEvent } from 'react'
import { appDisplayDescription, appDisplayName, type AppTranslations } from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useLocale, useMessages } from '@/infra/i18n'
import { SkillIcon, type SkillIconSpec } from '@/shared/icons'

export interface SupermarketAppCardItem {
  readonly app_id: string
  readonly registry_id: string
  readonly name?: string
  readonly description?: string
  readonly homepage?: string
  readonly icon?: SkillIconSpec | null
  readonly translations?: AppTranslations
}

export interface AppCardProps {
  readonly pkg: SupermarketAppCardItem
  readonly onOpen: (registryId: string, appId: string) => void
  readonly className?: string
}

export function resolveSafeHttpHref(raw: string | undefined): string {
  const url = raw?.trim() ?? ''
  return url.startsWith('https://') || url.startsWith('http://') ? url : ''
}

function AppCardGridSkeleton({ count = 4 }: { readonly count?: number }) {
  return (
    <div
      data-slot="supermarket-app-grid-skeleton"
      aria-busy="true"
      className="grid grid-cols-1 gap-3 sm:grid-cols-2"
    >
      {Array.from({ length: count }, (_, index) => (
        <SurfaceCard
          key={index}
          className="flex h-full items-center gap-3 p-3.5"
        >
          <Skeleton className="size-8 shrink-0 rounded-lg" />
          <div className="min-w-0 flex-1">
            <Skeleton className="h-[18px] w-28 max-w-[70%] rounded-md" />
            <div className="mt-1.5 space-y-1">
              <Skeleton className="h-3.5 w-full rounded-md" />
              <Skeleton className="h-3.5 w-3/4 rounded-md" />
            </div>
          </div>
        </SurfaceCard>
      ))}
    </div>
  )
}

function AppCardContent({ pkg, onOpen }: AppCardProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const name = appDisplayName(pkg, locale)
  const description = appDisplayDescription(pkg, locale)
  const homepage = resolveSafeHttpHref(pkg.homepage)

  function handleHomepageClick(event: MouseEvent<HTMLAnchorElement>) {
    if (homepage && getBrowserHost().kind === 'desktop') {
      event.preventDefault()
      void getBrowserHost().openExternal(homepage).catch(() => {})
    }
  }

  return (
    <>
      <button
        type="button"
        className="settings-row-action absolute inset-0 cursor-pointer outline-none"
        aria-label={name}
        onClick={() => onOpen(pkg.registry_id, pkg.app_id)}
        disabled={!pkg.registry_id || !pkg.app_id}
      />
      <span className="pointer-events-none relative grid size-8 shrink-0 place-items-center overflow-hidden rounded-lg bg-hover-soft">
        <SkillIcon icon={pkg.icon} variant="card" />
      </span>
      <RowLabel
        className="pointer-events-none relative text-[14px] text-ink"
        text={<span className="block truncate" title={name}>{name}</span>}
        sub={description && <span className="line-clamp-2 wrap-anywhere">{description}</span>}
      />
      {homepage && (
        <a
          href={homepage}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={m.supermarket_homepage()}
          title={homepage}
          onClick={handleHomepageClick}
          className="relative grid size-6 shrink-0 place-items-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink max-md:size-9"
        >
          <ExternalLink size={14} strokeWidth={1.75} aria-hidden />
        </a>
      )}
      <ChevronRight size={16} strokeWidth={1.75} className="pointer-events-none relative shrink-0 text-ink-3 md:hidden" aria-hidden />
    </>
  )
}

export function AppCard({ pkg, onOpen, className }: AppCardProps) {
  return (
    <SurfaceCard
      data-slot="supermarket-app-card"
      className={cn('relative flex h-full items-center gap-3 overflow-hidden p-3.5', className)}
    >
      <AppCardContent pkg={pkg} onOpen={onOpen} />
    </SurfaceCard>
  )
}

function MobileAppListSkeleton({ count = 4 }: { readonly count?: number }) {
  return (
    <GroupedCard
      data-slot="supermarket-mobile-list-skeleton"
      aria-busy="true"
      mobile
      dividerInset="1rem"
    >
      {Array.from({ length: count }, (_, index) => (
        <div key={index} className="relative flex min-h-[64px] items-center gap-3 px-4 py-3.5">
          <Skeleton className="size-8 shrink-0 rounded-lg" />
          <div className="min-w-0 flex-1 space-y-1.5">
            <Skeleton className="h-[18px] w-28 max-w-[70%] rounded-md" />
            <Skeleton className="h-3.5 w-full rounded-md" />
          </div>
        </div>
      ))}
    </GroupedCard>
  )
}

function MobileAppList({
  apps,
  onOpen,
  className,
}: {
  readonly apps: readonly SupermarketAppCardItem[]
  readonly onOpen: (registryId: string, appId: string) => void
  readonly className?: string
}) {
  return (
    <GroupedCard mobile dividerInset="1rem" className={className}>
      {apps.map((pkg) => (
        <div
          key={`${pkg.registry_id}/${pkg.app_id}`}
          data-slot="supermarket-app-card"
          className="relative flex min-h-[64px] items-center gap-3 px-4 py-3.5"
        >
          <AppCardContent pkg={pkg} onOpen={onOpen} />
        </div>
      ))}
    </GroupedCard>
  )
}

export function CatalogAppsSkeleton({ count, embedded }: {
  readonly count: number
  readonly embedded: boolean
}) {
  const isMobile = useIsMobileViewport()
  return embedded || isMobile
    ? <MobileAppListSkeleton count={count} />
    : <AppCardGridSkeleton count={count} />
}

export function CatalogApps({ apps, embedded, onOpen }: {
  readonly apps: readonly SupermarketAppCardItem[]
  readonly embedded: boolean
  readonly onOpen: AppCardProps['onOpen']
}) {
  const isMobile = useIsMobileViewport()
  const { locale } = useLocale()

  if (embedded) {
    return (
      <GroupedCard>
        {apps.map((pkg) => {
          const description = appDisplayDescription(pkg, locale)
          return (
            <SettingsRow
              key={`${pkg.registry_id}/${pkg.app_id}`}
              summary={Boolean(description)}
              label={<span className="block truncate">{appDisplayName(pkg, locale)}</span>}
              leading={<SkillIcon icon={pkg.icon} className="size-5" />}
              description={description && <span className="line-clamp-1 wrap-anywhere">{description}</span>}
              onClick={() => onOpen(pkg.registry_id, pkg.app_id)}
              disabled={!pkg.registry_id || !pkg.app_id}
            >
              <ChevronRight size={14} strokeWidth={1.75} className="text-ink-3" aria-hidden />
            </SettingsRow>
          )
        })}
      </GroupedCard>
    )
  }
  if (isMobile) return <MobileAppList apps={apps} onOpen={onOpen} />
  return (
    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
      {apps.map((pkg) => (
        <AppCard key={`${pkg.registry_id}/${pkg.app_id}`} pkg={pkg} onOpen={onOpen} />
      ))}
    </div>
  )
}
