import { useEffect, useState } from 'react'
import { safeLocalGet, safeLocalSet, safeSessionGet, safeSessionSet } from '@/infra/tab-storage'
import { readOnboardingSession } from '../../account/onboarding-session'
import { readBotCreation } from '../../bots/creation-session'
import { matchesV10Workspace } from './workspace'

interface WelcomeState {
  readonly scope: string
  readonly open: boolean
  readonly preview: boolean
}

interface WorkspaceEntry {
  readonly blocked: boolean
  readonly searchStr: string
  readonly searchOpen: boolean
  readonly workspaceOpen: boolean
}

function initialWelcome(scope: string, { blocked, searchStr, searchOpen, workspaceOpen }: WorkspaceEntry): WelcomeState {
  const preview = import.meta.env.DEV && searchStr === '?preview=upgrade'
  const closed: WelcomeState = { scope, open: false, preview }
  if (!scope || blocked || searchOpen || workspaceOpen || (searchStr && !preview)) return closed
  if (!preview && !matchesV10Workspace(scope)) return closed

  const key = welcomeKey(scope)
  if (!preview && (safeLocalGet(key) || safeSessionGet(key))) return closed
  const progress = readOnboardingSession(scope)
  if (progress.step !== undefined || progress.draft || progress.restarted
    || readBotCreation(scope, 'dialog') || readBotCreation(scope, 'onboarding')) return closed

  return { ...closed, open: true }
}

function welcomeKey(scope: string) {
  return `memoh:v15:upgrade:welcome:${scope}`
}

// Decide once on workspace entry. Closing a deep-linked panel must not
// unexpectedly start a tour in the middle of the user's work.
export function useUpgradeWelcome(scope: string, entry: WorkspaceEntry) {
  const [state, setState] = useState(() => initialWelcome(scope, entry))
  if (state.scope !== scope) {
    setState(initialWelcome(scope, entry))
  } else if (state.open && (entry.blocked || entry.searchOpen)) {
    setState({ ...state, open: false })
  }

  useEffect(() => {
    if (!state.open || state.preview) return
    const key = welcomeKey(state.scope)
    function handleStorage(event: StorageEvent) {
      if (event.key === key && event.newValue === '1') setState({ ...state, open: false })
    }
    window.addEventListener('storage', handleStorage)
    return () => window.removeEventListener('storage', handleStorage)
  }, [state])

  function markSeen() {
    if (!state.preview) {
      const key = welcomeKey(scope)
      safeLocalSet(key, '1')
      if (!safeLocalGet(key)) safeSessionSet(key, '1')
    }
  }

  function dismiss() {
    markSeen()
    setState({ ...state, open: false })
  }

  return { open: state.open, markSeen, dismiss, deferAnnouncements: state.open || entry.searchOpen }
}
