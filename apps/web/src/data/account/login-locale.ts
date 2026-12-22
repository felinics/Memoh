import {
  changeLocale,
  clearPreLoginLocaleOverride,
  consumePreLoginLocaleOverride,
  getActiveLocale,
  normalizeLocaleTag,
  syncUserLocale,
  toApiLocale,
  type Locale,
} from '@/infra/i18n'
import { getAuthRequestVersion, registerSessionResetHook } from '../sync/auth-session'
import { withBrowserWriteLock } from '../sync/browser-write-lock'
import { fetchCurrentUser, updateCurrentUser, type PlatformUserProfile } from './auth.queries'

interface SessionLocaleGuard {
  readonly userId: string
  readonly locale: Locale
}

let sessionLocaleGuard: SessionLocaleGuard | null = null

export function clearSessionLocaleGuard(): void {
  sessionLocaleGuard = null
}

registerSessionResetHook('login-locale', (reason) => {
  sessionLocaleGuard = null
  if (reason === 'logout' || reason === 'token-cleared') {
    clearPreLoginLocaleOverride()
  }
})

export function withAccountLocaleLock<T>(userId: string, save: () => Promise<T>): Promise<T> {
  return withBrowserWriteLock(`memoh:locale:${userId}`, save)
}

export interface ReconcileSignInLocaleOptions {
  readonly isSignIn: boolean
  readonly supportsPlatformAccount: boolean
}

export async function reconcileSignInLocale(
  user: PlatformUserProfile,
  options: ReconcileSignInLocaleOptions,
): Promise<PlatformUserProfile | null> {
  const override = consumePreLoginLocaleOverride()
  const serverLocale = normalizeLocaleTag(user.locale)

  if (override) {
    if (getActiveLocale() !== override) {
      await changeLocale(override)
    }
    if (!options.supportsPlatformAccount || !user.id || serverLocale === override) {
      return null
    }
    const version = getAuthRequestVersion()
    try {
      const updated = await withAccountLocaleLock(user.id, async () => {
        if (version !== getAuthRequestVersion()) return null
        return updateCurrentUser({ locale: toApiLocale(override) }, AbortSignal.timeout(3000))
      })
      if (!updated || updated.id !== user.id || version !== getAuthRequestVersion()) {
        return null
      }
      sessionLocaleGuard = null
      return updated
    } catch (error) {
      // Keep the user's explicit pre-login choice in this tab so a follow-up
      // session refresh does not overwrite the UI with the stale server value.
      sessionLocaleGuard = { userId: user.id, locale: override }
      throw error
    }
  }

  if (sessionLocaleGuard && user.id && sessionLocaleGuard.userId === user.id) {
    if (serverLocale === sessionLocaleGuard.locale) {
      sessionLocaleGuard = null
      return null
    }
    if (getActiveLocale() !== sessionLocaleGuard.locale) {
      await changeLocale(sessionLocaleGuard.locale)
    }
    return null
  }

  if (serverLocale) {
    await syncUserLocale(user.locale)
    return null
  }

  if (!options.isSignIn || !options.supportsPlatformAccount || !user.id) {
    return null
  }

  const version = getAuthRequestVersion()
  const detected = getActiveLocale()
  const saved = await withAccountLocaleLock(user.id, async () => {
    const signal = AbortSignal.timeout(3000)
    const latest = await fetchCurrentUser(signal)
    if (version !== getAuthRequestVersion() || latest.id !== user.id) return null
    if (normalizeLocaleTag(latest.locale)) return latest
    return updateCurrentUser({ locale: toApiLocale(detected) }, signal)
  })
  if (!saved || saved.id !== user.id || version !== getAuthRequestVersion()) return null
  return saved === user ? null : saved
}
