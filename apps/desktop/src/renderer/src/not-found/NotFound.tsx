import { Button, cn, prefersReducedMotion } from '@memohai/ui'
import { DotMatrixBg, markAppEntryAnimation, useMessages } from '@memohai/web/desktop-entry'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { useState } from 'react'

const EXIT_DURATION_MS = 175

async function navigateHomeFromNotFound(params: {
  readonly getPathname: () => string
  readonly navigateHome: () => Promise<void>
  readonly onRestore: () => void
}): Promise<void> {
  markAppEntryAnimation()
  const delay = prefersReducedMotion() ? 0 : EXIT_DURATION_MS
  if (delay > 0) {
    await new Promise<void>((resolve) => {
      window.setTimeout(resolve, delay)
    })
  }
  // If a menu or IPC navigation already moved away during the exit transition, do not pull back home.
  if (params.getPathname() !== '/not-found') return
  try {
    await params.navigateHome()
    return
  } catch (error) {
    console.error('[NotFound] navigate home failed', error)
  }
  params.onRestore()
}

export function NotFound() {
  const m = useMessages()
  const router = useRouter()
  const searchStr = useRouterState({ select: (state) => state.location.searchStr })
  const [exiting, setExiting] = useState(false)

  const missingPath = new URLSearchParams(
    searchStr.startsWith('?') ? searchStr.slice(1) : searchStr,
  ).get('path') ?? ''

  function handleGoHome() {
    if (exiting) return
    setExiting(true)
    void navigateHomeFromNotFound({
      getPathname: () => router.state.location.pathname,
      navigateHome: async () => {
        await router.navigate({ href: '/', replace: true })
      },
      onRestore: () => setExiting(false),
    })
  }

  return (
    <main className="relative flex h-dvh w-screen flex-col items-center justify-center overflow-hidden bg-page p-6 text-ink">
      <div
        data-desktop-drag-strip=""
        aria-hidden="true"
        className="pointer-events-none absolute inset-x-0 top-0 z-10 h-10"
      />
      <DotMatrixBg className="pointer-events-none absolute inset-0" />

      <section
        className={cn(
          'login-scope relative flex w-full max-w-[22rem] -translate-y-8 flex-col items-center gap-8 transition-[opacity,transform] duration-[175ms] ease-out motion-reduce:transition-none',
          exiting ? 'scale-[0.88] opacity-0 motion-reduce:scale-100 motion-reduce:opacity-100' : 'scale-100 opacity-100',
        )}
      >
        <div className="flex flex-col items-center gap-3 text-center">
          <img
            src="/logo.svg"
            className="size-12"
            alt=""
            aria-hidden="true"
          />
          <h1 className="login-headline">
            {m.desktopNotFound_title()}
          </h1>
          <div className="flex flex-col gap-1 text-[13.5px] leading-snug text-ink-2">
            <p className="break-all">
              {missingPath
                ? m.desktopNotFound_description({ path: missingPath })
                : m.desktopNotFound_descriptionNoPath()}
            </p>
            <p className="text-ink-3">{m.desktopNotFound_hint()}</p>
          </div>
        </div>

        <Button
          type="button"
          variant="primary"
          size="md"
          disabled={exiting}
          onClick={handleGoHome}
          className="login-primary-btn w-full"
        >
          {m.desktopNotFound_backHome()}
        </Button>
      </section>
    </main>
  )
}
