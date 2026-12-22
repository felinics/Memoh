import { prefersReducedMotion } from '@memohai/ui'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'

export const APP_ENTRY_ANIMATION_KEY = 'memoh:entry:animation'

/** Marks the next main-workbench mount to play the 450ms scale-in entrance transition. */
export function markAppEntryAnimation(): void {
  if (prefersReducedMotion()) return
  safeSessionSet(APP_ENTRY_ANIMATION_KEY, '1')
}

/** Consumes the one-shot workbench entrance flag; returns true only when motion is allowed. */
export function consumeAppEntryAnimation(): boolean {
  const active = safeSessionGet(APP_ENTRY_ANIMATION_KEY) === '1'
  if (active) {
    safeSessionRemove(APP_ENTRY_ANIMATION_KEY)
  }
  return active && !prefersReducedMotion()
}
