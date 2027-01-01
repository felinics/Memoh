import { parseApiError } from '@memoh/api-sdk'
import { Button, Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle, Input } from '@memohai/ui'
import { useEffect, useRef, useState, type ReactNode } from 'react'
import { accountClient, performPasskeyAssertion, StepUpContext, supportsWebAuthn } from '@/data/v2'
import { onBrowserSessionChange } from '@/data/account/browser-session'
import { useMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'

type Challenge = Awaited<ReturnType<typeof accountClient.beginStepUp>>

export function StepUpProvider({ children }: { children: ReactNode }) {
  const [active, setChallenge] = useState<{ challenge: Challenge; owner: { promise: Promise<boolean> } }>()
  const pending = useRef<{ promise: Promise<boolean>; resolve: (ok: boolean) => void } | null>(null)

  function settle(ok: boolean) {
    pending.current?.resolve(ok)
    pending.current = null
    setChallenge(undefined)
  }

  useEffect(() => {
    const unsubscribe = onBrowserSessionChange(() => settle(false))
    return () => {
      unsubscribe()
      pending.current?.resolve(false)
      pending.current = null
    }
  }, [])

  function requestStepUp() {
    if (pending.current) return pending.current.promise
    const request = Promise.withResolvers<boolean>()
    pending.current = request
    void accountClient.beginStepUp({}).then(result => {
      if (pending.current === request) setChallenge({ challenge: result, owner: request })
    }, error => {
      if (pending.current === request) pending.current = null
      request.reject(error)
    })
    return request.promise
  }

  async function runWithStepUp<T>(action: () => Promise<T>): Promise<T> {
    try {
      return await action()
    } catch (error) {
      if (parseApiError(error).code !== 'iam.step_up_required') throw error
      if (!await requestStepUp()) throw new DOMException('Cancelled', 'AbortError')
      return action()
    }
  }

  return (
    <StepUpContext.Provider value={{ requestStepUp, runWithStepUp }}>
      {children}
      {active && <Verification challenge={active.challenge} finish={ok => {
        if (pending.current === active.owner) settle(ok)
      }} />}
    </StepUpContext.Provider>
  )
}

function Verification({ challenge, finish }: { challenge: Challenge; finish: (ok: boolean) => void }) {
  const m = useMessages()
  const methods = challenge.methods.filter(method => ['totp', 'password', 'email_otp'].includes(method))
  const [method, setMethod] = useState(methods[0] ?? '')
  const [challengeId, setChallengeId] = useState(challenge.challengeId)
  const [value, setValue] = useState('')
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState('')
  const email = method === 'email_otp'
  const password = method === 'password'
  const label = (name: string) => name === 'password' ? m.auth_password()
    : name === 'totp' ? m.auth_unified_mfaSubtitle() : m.auth_unified_codeTitle()

  async function submit(passkey: boolean) {
    if (busy) return
    setBusy(true)
    setFailure('')
    try {
      if (passkey) {
        const start = await accountClient.beginPasskeyStepUp({})
        const assertionJson = await performPasskeyAssertion(start.optionsJson)
        await accountClient.finishPasskeyStepUp({ challengeId: start.challengeId, assertionJson })
      } else if (email && !challengeId) {
        const response = await accountClient.beginStepUp({ preferredMethod: 'email_otp' })
        setChallengeId(response.challengeId)
        return
      } else {
        await accountClient.verifyStepUp({
          challengeId: email ? challengeId : '',
          password: password ? value : '',
          totpCode: method === 'totp' ? value.trim() : '',
          otpCode: email ? value.trim() : '',
        })
      }
      finish(true)
    } catch (error) {
      const fallback = passkey ? m.errors_iam_passkey_invalid()
        : password ? m.errors_INVALID_PASSWORD()
          : email && !challengeId ? m.auth_unified_sendFailed() : m.auth_unified_invalidCode()
      setFailure(parseApiError(error).code === 'iam.otp_challenge_not_found'
        ? fallback
        : formatLocalizedApiError(error, fallback, { m }).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open onOpenChange={open => { if (!open) finish(false) }}>
      <DialogContent size="md">
        <DialogHeader><DialogTitle>{m.auth_unified_verify()}</DialogTitle></DialogHeader>
        {method && <form className="flex flex-col gap-3" onSubmit={event => { event.preventDefault(); void submit(false) }}>
          <label htmlFor="step-up-proof">{label(method)}</label>
          {(!email || challengeId) && <Input id="step-up-proof" type={password ? 'password' : 'text'}
            autoComplete={password ? 'current-password' : 'one-time-code'} required disabled={busy}
            value={value} onChange={event => setValue(event.target.value)} />}
          <Button type="submit" disabled={busy}>{email && !challengeId ? m.auth_unified_sendCode() : m.common_confirm()}</Button>
          {methods.filter(item => item !== method).map(item => (
            <Button key={item} type="button" variant="secondary" disabled={busy} onClick={() => {
              setMethod(item)
              setValue('')
              setFailure('')
            }}>{label(item)}</Button>
          ))}
        </form>}
        {challenge.methods.includes('passkey') && <Button disabled={busy || !supportsWebAuthn()} onClick={() => void submit(true)}>{m.auth_passkey()}</Button>}
        {failure && <p role="alert">{failure}</p>}
        <DialogFooter><Button variant="secondary" onClick={() => finish(false)}>{m.common_cancel()}</Button></DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
