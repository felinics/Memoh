import './login.css'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { useRouter } from '@tanstack/react-router'
import { Button, Input, SecretInput, TargetScope, cn, prefersReducedMotion, useUiPageTarget } from '@memohai/ui'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { AuthBots } from '@/pages/auth/AuthBots'
import { toastApiError } from '@/shared/feedback/toast-error'
import { LanguageSelect } from '@/shared/i18n/LanguageSelect'
import { consumeSignInReturnTo, markAppEntryAnimation } from '@/shared/routing'
import { useTheme } from '@/shared/theme'
import { useCredentials } from './credentials'

const EXIT_DURATION_MS = 175

export function LoginPage() {
  const m = useMessages()
  const pageTarget = useUiPageTarget('auth.login')
  const [identifier, setIdentifier] = useState('')
  const [password, setPassword] = useState('')
  const [exiting, setExiting] = useState(false)
  const login = useCredentials()
  const router = useRouter()
  const host = getBrowserHost()
  const configurable = host.serverConnection && !host.getRuntimeConfig().capabilities.managedServer
  const macTrafficReserve = host.kind === 'desktop' && /Mac/i.test(navigator.userAgent)
  const { isDark } = useTheme()
  const busy = login.isPending || exiting
  const canSubmitPassword = identifier.trim().length > 0 && password.length > 0
  const exitTimerRef = useRef<number | null>(null)
  useEffect(() => () => {
    if (exitTimerRef.current !== null) window.clearTimeout(exitTimerRef.current)
  }, [])

  async function handleEntrySubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || !canSubmitPassword) return
    const location = router.history.location
    try {
      await login.mutateAsync({ username: identifier.trim(), password })
      if (router.history.location.href !== location.href) return
      const nextPath = consumeSignInReturnTo(new URLSearchParams(location.search).get('return_to'))
      if (prefersReducedMotion()) {
        router.history.replace(nextPath)
        return
      }
      setExiting(true)
      markAppEntryAnimation()
      exitTimerRef.current = window.setTimeout(() => {
        exitTimerRef.current = null
        router.history.replace(nextPath)
      }, EXIT_DURATION_MS)
    } catch (error) {
      toastApiError(error, m.common_requestFailed())
    }
  }

  return (
    <TargetScope prefix="auth.login">
      <main
        {...pageTarget}
        className={cn(
          'relative flex min-h-full w-full flex-col items-center justify-center bg-surface px-6 max-md:bg-page dark:bg-page pt-[calc(var(--safe-top,0px)+16px)] pb-[calc(var(--safe-bottom,0px)+16px)] md:pt-[calc(var(--safe-top,0px)+54px)] md:pb-[calc(var(--safe-bottom,0px)+56px)]',
          exiting && 'cursor-not-allowed',
        )}
        aria-busy={busy}
      >
        {macTrafficReserve && (
          <div className="absolute inset-x-0 top-0 z-10 h-[54px] [-webkit-app-region:drag]" />
        )}
        <div
          className={cn(
            'absolute top-[calc(var(--safe-top,0px)+12px)] right-3 z-20 md:right-5 [-webkit-app-region:no-drag] motion-safe:transition-opacity motion-safe:duration-[175ms] motion-safe:ease-out',
            exiting && 'pointer-events-none opacity-0',
          )}
        >
          <LanguageSelect syncWithAccount={false} />
        </div>
        <section
          className={cn(
            'login-scope relative w-full max-w-[340px] will-change-transform motion-safe:transition-[opacity,scale] motion-safe:duration-[175ms] motion-safe:ease-out',
            exiting ? 'scale-[0.88] opacity-0' : 'scale-100 opacity-100',
          )}
        >
          <header>
            <div className="mb-[17px]"><AuthBots complete={exiting} /></div>
            <h1 className="login-title-enter mb-[25px] dark:mb-[34px] text-center text-[26px] leading-[1.3] font-semibold tracking-[-0.6px] text-ink">
              {m.auth_loginTitle()}
            </h1>
          </header>
          <div className="login-flow min-h-[164px] dark:min-h-[198px]">
            <form
              className="flex w-full flex-col gap-2.5 max-md:gap-3"
              onSubmit={(event) => void handleEntrySubmit(event)}
            >
              <Input
                id="login-identifier"
                type="text"
                pattern={String.raw`.*\S.*`}
                autoComplete="username"
                autoCapitalize="none"
                autoCorrect="off"
                spellCheck={false}
                enterKeyHint="next"
                aria-label={m.auth_username()}
                placeholder={m.auth_username()}
                value={identifier}
                onChange={(event) => setIdentifier(event.target.value)}
                disabled={busy}
                required
                size="xl"
                shape="pill"
              />
              <SecretInput
                id="login-password"
                autoComplete="current-password"
                enterKeyHint="go"
                aria-label={m.auth_password()}
                placeholder={m.auth_passwordPlaceholder()}
                value={password}
                onChange={setPassword}
                disabled={busy}
                required
                size="xl"
                shape="pill"
              />
              <Button
                type="submit"
                variant="primary"
                shape="rounded"
                loading={login.isPending}
                disabled={busy || (isDark && !canSubmitPassword)}
                className="login-primary-btn w-full max-md:mt-1"
              >
                {m.auth_continue()}
              </Button>
              {configurable && (
                <button type="button" className="login-quiet-btn" disabled={busy} onClick={() => void router.navigate({ href: '/connect' })}>
                  {m.desktopConnection_title()}
                </button>
              )}
            </form>
          </div>
        </section>
      </main>
    </TargetScope>
  )
}
