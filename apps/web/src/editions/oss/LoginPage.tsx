import { useRouter } from '@tanstack/react-router'
import { getBrowserHost } from '@/infra/browser-host'
import { consumeSignInReturnTo } from '@/shared/routing/return-to'
import { useState } from 'react'
import { Button, Input } from '@memohai/ui'
import { useCredentials } from './credentials'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function LoginPage() {
  const m = useMessages()
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const login = useCredentials()
  const router = useRouter()
  const host = getBrowserHost()
  const configurable = host.serverConnection && !host.getRuntimeConfig().capabilities.managedServer
  async function submit() {
    try {
      await login.mutateAsync({ username: username.trim(), password })
      const search = new URLSearchParams(router.history.location.search)
      await router.navigate({ href: consumeSignInReturnTo(search.get('return_to')), replace: true })
    } catch (error) {
      toastApiError(error, m.common_requestFailed())
    }
  }
  return (
    <main className="grid min-h-dvh place-items-center">
      <form className="grid w-full max-w-sm gap-4 p-6" onSubmit={event => { event.preventDefault(); void submit() }}>
        <h1 className="text-xl font-semibold">Memoh</h1>
        <Input required autoComplete="username" aria-label={m.auth_username()} placeholder={m.auth_username()} value={username} onChange={event => setUsername(event.target.value)} />
        <Input required type="password" autoComplete="current-password" aria-label={m.auth_password()} placeholder={m.auth_password()} value={password} onChange={event => setPassword(event.target.value)} />
        <Button type="submit" disabled={login.isPending || !username.trim()}>{m.auth_login()}</Button>
        {configurable && <Button type="button" variant="ghost" disabled={login.isPending} onClick={() => void router.navigate({ href: '/connect' })}>{m.desktopConnection_title()}</Button>}
      </form>
    </main>
  )
}
