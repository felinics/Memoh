import { replaceWindowLocation } from '@/infra/browser-actions'
import { useState } from 'react'
import { Button, Input } from '@memohai/ui'
import { useCredentials } from './credentials'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function LoginPage({ setup = false }: { setup?: boolean } = {}) {
  const m = useMessages()
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const login = useCredentials(setup)
  async function submit() {
    try {
      await login.mutateAsync({ username: username.trim(), password })
      replaceWindowLocation(setup ? '/login' : '/')
    } catch (error) {
      toastApiError(error, m.common_requestFailed())
    }
  }
  return (
    <main className="grid min-h-dvh place-items-center">
      <form className="grid w-full max-w-sm gap-4 p-6" onSubmit={event => { event.preventDefault(); void submit() }}>
        <h1 className="text-xl font-semibold">Memoh</h1>
        <Input required autoComplete="username" aria-label={m.auth_username()} placeholder={m.auth_username()} value={username} onChange={event => setUsername(event.target.value)} />
        <Input required type="password" autoComplete={setup ? 'new-password' : 'current-password'} aria-label={m.auth_password()} placeholder={m.auth_password()} value={password} onChange={event => setPassword(event.target.value)} />
        <Button type="submit" disabled={login.isPending || !username.trim()}>{setup ? m.auth_register() : m.auth_login()}</Button>
      </form>
    </main>
  )
}

export function SetupPage() {
  return <LoginPage setup />
}
