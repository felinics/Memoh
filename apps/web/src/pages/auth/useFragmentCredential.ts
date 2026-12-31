import { useRouter, useRouterState } from '@tanstack/react-router'
import { useLayoutEffect, useState } from 'react'

// Browser-only, single-use secrets never enter search, persistence or query keys.
// Opening a link alone must never approve the action (including link scanners).
export function useFragmentCredential(prefix: string | null): string {
  const router = useRouter()
  const hash = useRouterState({ select: state => state.location.hash.replace(/^#/, '') })
  const [token, setToken] = useState('')
  // Retain the captured value after replace clears the hash. A new, invalid
  // fragment must clear the previous credential before any action can use it.
  if (prefix && hash) {
    const next = hash.startsWith(prefix) ? hash : ''
    if (next !== token) setToken(next)
  }
  useLayoutEffect(() => {
    if (!prefix || !hash) return
    const { pathname, search, state } = router.history.location
    router.history.replace(pathname + search, state)
  }, [hash, prefix, router])
  return token
}
