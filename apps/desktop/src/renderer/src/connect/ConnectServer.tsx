import type { HostServerConnectionErrorCode } from '@memohai/core/host'
import { Button, Input, cn, prefersReducedMotion } from '@memohai/ui'
import {
  DotMatrixBg,
  getBrowserHost,
  getMessages,
  invalidateAccessSessionCache,
  markAppEntryAnimation,
  notifyAuthSessionCleared,
  restoreConnectedSession,
  useMessages,
  type Messages,
} from '@memohai/web/desktop-entry'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { useEffect, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  applyPostConnectSessionCleanup,
  decidePostConnectNavigation,
} from './connection-navigation'

const DEPLOY_DOCS_URL = 'https://github.com/felinics/Memoh#deploy-to-server'
const EXIT_DURATION_MS = 175

function formatServerConnectionError(
  code: HostServerConnectionErrorCode,
  status: number | undefined,
  m: Messages,
): string {
  switch (code) {
    case 'http-error':
      return status
        ? m.desktopConnection_errors_http({ status: String(status) })
        : m.desktopConnection_errors_unreachable()
    case 'required':
      return m.desktopConnection_errors_required()
    case 'invalid-url':
      return m.desktopConnection_errors_invalid_url()
    case 'unsupported-protocol':
      return m.desktopConnection_errors_unsupported_protocol()
    case 'timeout':
      return m.desktopConnection_errors_timeout()
    case 'invalid-response':
      return m.desktopConnection_errors_invalid_response()
    case 'unreachable':
      return m.desktopConnection_errors_unreachable()
  }
}

async function runConnectSubmit(params: {
  readonly baseUrl: string
  readonly returnTo: string | null
  readonly navigate: (href: string) => Promise<void>
  readonly onExiting: (exiting: boolean) => void
  readonly onFinally: () => void
}): Promise<void> {
  const m = getMessages()
  const host = getBrowserHost()
  const serverConnection = host.serverConnection
  if (!serverConnection) {
    toast.error(m.desktopConnection_failed(), {
      description: m.desktopConnection_errors_unreachable(),
    })
    params.onFinally()
    return
  }

  try {
    const result = await serverConnection.connect(params.baseUrl)
    if (!result.ok) {
      const description = formatServerConnectionError(result.error, result.status, m)
      toast.error(m.desktopConnection_failed(), { description })
      return
    }

    params.onExiting(true)
    const exitDuration = prefersReducedMotion() ? 0 : EXIT_DURATION_MS
    if (exitDuration > 0) {
      await new Promise<void>((resolve) => {
        window.setTimeout(resolve, exitDuration)
      })
    }

    const hasActiveSession = await restoreConnectedSession(result.changed)
    const navigation = decidePostConnectNavigation({
      changed: result.changed,
      hasToken: hasActiveSession,
      returnTo: params.returnTo,
    })

    await applyPostConnectSessionCleanup(navigation.clearAuth, {
      exitLogin: async () => {
        await notifyAuthSessionCleared('logout')
        await invalidateAccessSessionCache()
      },
      localStorage,
      sessionStorage,
    })

    if (navigation.animateLogin) {
      markAppEntryAnimation()
    }
    if (result.changed) window.location.reload()
    else await params.navigate(navigation.destination)
  } catch {
    params.onExiting(false)
    toast.error(m.desktopConnection_failed(), {
      description: m.desktopConnection_errors_unreachable(),
    })
  } finally {
    params.onFinally()
  }
}

export function ConnectServer() {
  const m = useMessages()
  const router = useRouter()
  const searchStr = useRouterState({ select: (state) => state.location.searchStr })

  const [baseUrl, setBaseUrl] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [exiting, setExiting] = useState(false)

  useEffect(() => {
    const serverConnection = getBrowserHost().serverConnection
    if (!serverConnection) return
    let active = true
    void serverConnection
      .getStatus()
      .then((status) => {
        if (active && status.baseUrl) {
          setBaseUrl(status.baseUrl)
        }
      })
      .catch(() => {})
    return () => {
      active = false
    }
  }, [])

  const trimmedBaseUrl = baseUrl.trim()
  const returnTo = new URLSearchParams(
    searchStr.startsWith('?') ? searchStr.slice(1) : searchStr,
  ).get('returnTo')
    ?? new URLSearchParams(
      searchStr.startsWith('?') ? searchStr.slice(1) : searchStr,
    ).get('return_to')

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!trimmedBaseUrl || submitting) return
    setSubmitting(true)
    void runConnectSubmit({
      baseUrl: trimmedBaseUrl,
      returnTo,
      navigate: async (href) => {
        await router.navigate({ href, replace: true })
      },
      onExiting: setExiting,
      onFinally: () => setSubmitting(false),
    })
  }

  function handleOpenDeployDocs() {
    void getBrowserHost().openExternal(DEPLOY_DOCS_URL).catch(() => {})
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
          'login-scope relative flex w-full max-w-[22rem] -translate-y-8 flex-col items-center gap-6 transition-[opacity,transform] duration-[175ms] ease-out motion-reduce:transition-none',
          exiting ? 'scale-[0.88] opacity-0 motion-reduce:scale-100 motion-reduce:opacity-100' : 'scale-100 opacity-100',
        )}
      >
        <div className="flex flex-col items-center gap-3 text-center">
          <img
            src="/logo.svg"
            className="size-14"
            alt=""
            aria-hidden="true"
          />
          <h1 className="login-headline">
            {m.desktopConnection_title()}
          </h1>
          <p className="max-w-[18rem] text-[13.5px] leading-snug text-ink-2">
            {m.desktopConnection_subtitle()}
          </p>
        </div>

        <form
          className="flex w-full flex-col gap-2.5"
          onSubmit={handleSubmit}
        >
          <Input
            id="server-url"
            type="text"
            inputMode="url"
            autoComplete="url"
            autoFocus
            value={baseUrl}
            onChange={(event) => setBaseUrl(event.target.value)}
            placeholder={m.desktopConnection_placeholder()}
            disabled={submitting}
            size="xl"
            shape="pill"
          />
          <Button
            type="submit"
            variant="primary"
            size="md"
            loading={submitting}
            disabled={!trimmedBaseUrl || submitting}
            className="login-primary-btn w-full"
          >
            {m.desktopConnection_connect()}
          </Button>
        </form>
      </section>

      <div className="absolute bottom-24 left-1/2 w-full max-w-2xl -translate-x-1/2 space-y-1 px-8 text-center text-[12px] text-ink-3">
        <p>
          {m.desktopConnection_fullInstallLead()}{' '}
          <button
            type="button"
            onClick={handleOpenDeployDocs}
            className="underline underline-offset-2 transition-colors hover:text-ink"
          >
            {m.desktopConnection_fullInstallAction()}
          </button>
        </p>
        <p>{m.desktopConnection_fullInstallHint()}</p>
      </div>
    </main>
  )
}
