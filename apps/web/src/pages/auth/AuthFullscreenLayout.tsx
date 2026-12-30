import './auth-native.css'
import type { ReactNode } from 'react'
import { MobileTopBar, cn, useTargetScopePrefix, useUiPageTarget } from '@memohai/ui'

export interface AuthFullscreenLayoutProps {
  readonly title: string
  readonly subtitle?: string
  readonly badge?: ReactNode
  readonly footer?: ReactNode
  /** Optional mobile native top-bar back button (also keeps desktop clean when omitted). */
  readonly onBack?: () => void
  readonly backLabel?: string
  /** Optional trailing action rendered in the mobile native top bar (e.g. Skip). */
  readonly topTrailing?: ReactNode
  readonly maxWidthClassName?: string
  readonly children: ReactNode
}

export function AuthFullscreenLayout({
  title,
  subtitle,
  badge,
  footer,
  onBack,
  backLabel,
  topTrailing,
  maxWidthClassName = 'max-w-[420px]',
  children,
}: AuthFullscreenLayoutProps) {
  const pageTarget = useUiPageTarget(useTargetScopePrefix() || undefined)
  const hasMobileTopBar = Boolean(onBack || topTrailing)

  return (
    <div {...pageTarget} className="auth-native-surface relative flex min-h-[var(--app-viewport-height,100dvh)] w-full flex-col bg-page text-ink md:items-center md:justify-center md:px-4 md:py-10">
      <div
        aria-hidden="true"
        data-desktop-drag-strip=""
        className="pointer-events-none absolute inset-x-0 top-0 z-10 hidden h-[54px] md:block"
      />

      {hasMobileTopBar ? (
        <MobileTopBar
          surface="page"
          onBack={onBack}
          backLabel={backLabel}
          trailing={topTrailing}
          className="md:hidden"
        />
      ) : (
        <div
          aria-hidden="true"
          className="h-[calc(var(--safe-top,0px)+20px)] shrink-0 md:hidden"
        />
      )}

      <div
        className={cn(
          'flex w-full flex-1 flex-col px-5 pt-2 pb-[calc(var(--safe-bottom,0px)+20px)] md:flex-none md:rounded-2xl md:border md:border-card-border md:bg-surface md:p-6',
          maxWidthClassName,
        )}
      >
        <div className="mb-6 flex flex-col gap-1.5">
          {badge && <div className="mb-1 flex items-center gap-2">{badge}</div>}
          <h1 className="text-[24px] leading-tight font-semibold tracking-[-0.4px] text-ink md:text-[19px] md:font-medium md:tracking-[-0.2px]">
            {title}
          </h1>
          {subtitle && (
            <p className="text-[15px] leading-relaxed text-ink-2 md:text-[13.5px]">
              {subtitle}
            </p>
          )}
        </div>

        <div className="flex flex-1 flex-col md:flex-none">
          {children}
        </div>
      </div>

      {footer && (
        <div
          className={cn(
            'mt-auto w-full px-5 pt-2 pb-[calc(var(--safe-bottom,0px)+14px)] text-center text-[13px] text-ink-3 md:mt-4 md:p-0',
            maxWidthClassName,
          )}
        >
          {footer}
        </div>
      )}
    </div>
  )
}
