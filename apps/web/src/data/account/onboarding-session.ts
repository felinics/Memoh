import { readTabScopedJson, safeSessionRemove, writeTabScopedJson } from '@/infra/tab-storage'
import type { BotDetailResult } from '../bots/bots.queries'
import { registerSessionResetHook } from '../sync/auth-session'
import { matchesV10Workspace } from '../upgrade/v10-to-v15/workspace'
import { ONBOARDING_DRAFT_STORAGE_KEY } from './auth.queries'

const STORAGE_KEY = 'memoh:v15:onboarding'

// Setup is for the first Bot only. A shared or paused Bot is still existing
// work. Returning to the workspace does not grant permission to chat with it.
export function hasEstablishedBot(bots: readonly BotDetailResult[]): boolean {
  return bots.some((bot) => bot.id && bot.status === 'ready')
}

interface OnboardingSession {
  step?: number
  restarted?: boolean
  draft?: unknown
}

// A returning 1.0 workspace can be empty after the last Bot was removed.
// Explicit setup and unfinished drafts still belong to the first-Bot flow.
export function shouldSkipFirstBot(scope: string, bots: readonly BotDetailResult[], progress: OnboardingSession) {
  return hasEstablishedBot(bots)
    || (!bots.length && !progress.restarted && !progress.draft && matchesV10Workspace(scope))
}

function sessions(): Record<string, OnboardingSession> {
  const value = readTabScopedJson<Record<string, OnboardingSession>>(STORAGE_KEY, {})
  return value && typeof value === 'object' && !Array.isArray(value) ? value : {}
}

export function readOnboardingSession(scope: string): OnboardingSession {
  const value = scope && sessions()[scope]
  if (!value || typeof value !== 'object') return {}
  return {
    step: Number.isInteger(value.step) ? value.step : undefined,
    restarted: value.restarted === true,
    draft: value.draft,
  }
}

export function updateOnboardingSession(scope: string, patch: OnboardingSession | null): void {
  if (!scope) return
  const all = sessions()
  if (patch) all[scope] = { ...readOnboardingSession(scope), ...patch }
  else delete all[scope]
  if (Object.keys(all).length) writeTabScopedJson(STORAGE_KEY, all)
  else safeSessionRemove(STORAGE_KEY)
}

// Reopening Cloud setup preserves both the server profile and the draft.
export function replayOnboardingSession(scope: string): boolean {
  if (!scope) return false
  updateOnboardingSession(scope, { step: 0, restarted: true })
  return readOnboardingSession(scope).restarted === true
}

export function restartOnboardingSession(scope: string): void {
  updateOnboardingSession(scope, { step: 0, restarted: true, draft: undefined })
}

registerSessionResetHook('onboarding', (reason) => {
  // Earlier experimental builds did not record an owner for these fields.
  safeSessionRemove(ONBOARDING_DRAFT_STORAGE_KEY)
  if (reason === 'logout' || reason === 'token-cleared') {
    safeSessionRemove(STORAGE_KEY)
    // Earlier versions also stored pending bot creation requests in this tab.
    safeSessionRemove('memoh:v15:bot-creation')
  }
})
