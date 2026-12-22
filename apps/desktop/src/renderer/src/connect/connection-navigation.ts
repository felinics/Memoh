import {
  sanitizeReturnTo,
  toReturnToParam,
} from '@/shared/routing/return-to'

export interface PostConnectNavigationInput {
  changed: boolean
  hasToken: boolean
  returnTo: unknown
}

export interface SessionCleanupStorage {
  removeItem(key: string): void
}

export interface SessionCleanupClearableStorage {
  clear(): void
}

export function isCurrentServerProbe(probedBaseUrl: string, currentBaseUrl: string): boolean {
  return probedBaseUrl === currentBaseUrl
}

export async function applyPostConnectSessionCleanup(
  clearAuth: boolean,
  deps: {
    exitLogin: () => void | Promise<void>
    localStorage: SessionCleanupStorage
    sessionStorage: SessionCleanupClearableStorage
  },
): Promise<void> {
  if (!clearAuth) return
  await deps.exitLogin()
  deps.localStorage.removeItem('user')
  deps.sessionStorage.clear()
}

export type PostConnectNavigation =
  | { clearAuth: true; animateLogin: true; destination: '/login' }
  | { clearAuth: false; animateLogin: true; destination: string }
  | { clearAuth: false; animateLogin: false; destination: string }

export function decidePostConnectNavigation(
  input: PostConnectNavigationInput,
): PostConnectNavigation {
  if (input.changed) {
    return { clearAuth: true, animateLogin: true, destination: '/login' }
  }
  if (!input.hasToken) {
    const safeReturnTo = toReturnToParam(input.returnTo)
    return {
      clearAuth: false,
      animateLogin: true,
      destination: safeReturnTo
        ? `/login?return_to=${encodeURIComponent(safeReturnTo)}`
        : '/login',
    }
  }
  return {
    clearAuth: false,
    animateLogin: false,
    destination: sanitizeReturnTo(input.returnTo),
  }
}
