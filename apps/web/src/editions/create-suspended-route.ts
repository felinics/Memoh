import { Button, Spinner } from '@memohai/ui'
import { Suspense, createElement, type ComponentType } from 'react'
import { lazyPanel } from '@/shared/lazy-panel'
import { reloadCurrentPage } from '@/infra/chunk-recovery'
import { useMessages } from '@/infra/i18n'
import { SentryErrorBoundary } from '@/infra/sentry'

function RouteLoadingFallback() {
  return createElement(
    'div',
    { className: 'flex min-h-[240px] flex-1 items-center justify-center' },
    createElement(Spinner, { size: 'md' }),
  )
}

function SuspendedRouteErrorFallback({
  resetError,
}: {
  readonly resetError: () => void
}) {
  const m = useMessages()
  return createElement(
    'div',
    {
      role: 'alert',
      className: 'flex min-h-[240px] flex-1 flex-col items-center justify-center gap-3 p-6 text-center text-[13.5px] text-ink',
    },
    createElement(
      'p',
      { className: 'text-ink-2' },
      m.common_somethingWentWrong(),
    ),
    createElement(
      'div',
      { className: 'flex items-center gap-2' },
      createElement(
        Button,
        {
          type: 'button',
          variant: 'secondary',
          size: 'sm',
          onClick: resetError,
        },
        m.common_retry(),
      ),
      createElement(
        Button,
        {
          type: 'button',
          variant: 'ghost',
          size: 'sm',
          onClick: reloadCurrentPage,
        },
        m.common_reloadPage(),
      ),
    ),
  )
}

export function createSuspendedRoute(loader: () => Promise<{ default: ComponentType }>) {
  return createPreloadableRoute(loader).Component
}

export function createPreloadableRoute(loader: () => Promise<{ default: ComponentType }>) {
  const Page = lazyPanel(loader)

  function EditionRoute() {
    return createElement(
      SentryErrorBoundary,
      {
        fallback: ({ resetError }) => createElement(SuspendedRouteErrorFallback, { resetError }),
      },
      createElement(
        Suspense,
        { fallback: createElement(RouteLoadingFallback) },
        createElement(Page),
      ),
    )
  }

  return { Component: EditionRoute, preload: Page.preload }
}
