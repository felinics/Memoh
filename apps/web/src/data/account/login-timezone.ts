import { readBrowserTimezone, updateCurrentUser, type PlatformUserProfile } from './auth.queries'

export async function syncSignInTimezone(user: PlatformUserProfile) {
  if (!user.id || user.timezone) return null
  const timezone = readBrowserTimezone()
  return timezone ? updateCurrentUser({ timezone }, AbortSignal.timeout(3000)) : null
}
