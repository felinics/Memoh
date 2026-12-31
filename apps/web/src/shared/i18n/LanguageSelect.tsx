import { Select } from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import {
  authKeys,
  clearSessionLocaleGuard,
  getAuthSessionVersion,
  invalidateAccessSessionCache,
  isPlatformApiErrorReason,
  useUpdateCurrentUserMutation,
  verifyPlatformActor,
  type PlatformUserProfile,
} from '@/data'
import {
  changeLocale,
  clearPreLoginLocaleOverride,
  getActiveLocale,
  markPreLoginLocaleOverride,
  toApiLocale,
  useLocale,
  useMessages,
  type Locale,
} from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

// Setup and settings can unmount while a save is pending. Serialize edits
// for this login and retain the last language acknowledged by the server.
let localeWrite: { version: number; userId: string; saved: Promise<Locale> } | undefined

function saveLanguage(
  previous: Locale,
  next: Locale,
  currentUserId: () => string,
  save: () => Promise<PlatformUserProfile>,
  onError: (error: unknown, rollback: Locale) => void,
) {
  // Renewing the same account's cookie retires requests, but does not
  // end its session. The mutation rechecks the cookie before each PATCH.
  const version = getAuthSessionVersion()
  const userId = currentUserId()
  const isCurrent = () => version === getAuthSessionVersion() && userId === currentUserId()
  const base = localeWrite?.version === version && localeWrite.userId === userId
    ? localeWrite.saved
    : Promise.resolve(previous)
  const saved: Promise<Locale> = base.then(async (confirmed) => {
    try {
      if (!isCurrent() || localeWrite?.saved !== saved) return confirmed
      const profile = await save()
      if (profile.id !== userId || !isCurrent()) return confirmed
      // A route change may have loaded the old profile while this write was in flight.
      if (localeWrite?.saved === saved && getActiveLocale() !== next) await changeLocale(next)
      void invalidateAccessSessionCache()
      return next
    } catch (error) {
      if (isPlatformApiErrorReason(error, 'ACCOUNT_CHANGED')) {
        // A same-account renewal can interrupt the preflight itself. Only
        // restore this tab's previous language after confirming the actor.
        try {
          await verifyPlatformActor(userId)
        } catch {
          return confirmed
        }
      }
      if (isCurrent() && localeWrite?.saved === saved) {
        onError(error, confirmed)
      }
      return confirmed
    } finally {
      if (localeWrite?.saved === saved) localeWrite = undefined
    }
  })
  localeWrite = { version, userId, saved }
}

export function useLanguageSelection(syncWithAccount: boolean, reportError = toastApiError) {
  const m = useMessages()
  const { locale, options, setLocale } = useLocale()
  const queryClient = useQueryClient()
  const updateCurrentUserMutation = useUpdateCurrentUserMutation()

  function handleLocaleChange(next: Locale) {
    if (next === locale) return
    const previous = locale
    void setLocale(next).then((applied) => {
      if (!applied) return
      if (!syncWithAccount) {
        markPreLoginLocaleOverride(next)
        return
      }
      clearPreLoginLocaleOverride()
      clearSessionLocaleGuard()
      saveLanguage(
        previous,
        next,
        () => queryClient.getQueryData<PlatformUserProfile>(authKeys.me())?.id ?? '',
        () => updateCurrentUserMutation.mutateAsync({ locale: toApiLocale(next) }),
        (error, rollback) => {
          void setLocale(rollback)
          reportError(error, m.settings_profileUpdateFailed(), { prefixFallback: true })
        },
      )
    })
  }

  return { label: m.settings_language(), value: locale, options, onValueChange: handleLocaleChange }
}

export function LanguageSelect({ syncWithAccount, className }: {
  readonly syncWithAccount: boolean
  readonly className?: string
}) {
  const selection = useLanguageSelection(syncWithAccount)
  return <Select {...selection} className={className} />
}
