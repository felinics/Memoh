// The browser can suppress beforeunload prompts. Automatic recovery must
// consult the same checks before requesting a reload, even without a gesture.
const checks = new Set<() => boolean>()

export function hasPendingPageChanges(): boolean {
  for (const check of checks) {
    if (check()) return true
  }
  return false
}

function warnBeforeUnload(event: BeforeUnloadEvent) {
  if (hasPendingPageChanges()) event.preventDefault()
}

export function registerPageLeaveGuard(check: () => boolean) {
  checks.add(check)
  if (checks.size === 1) window.addEventListener('beforeunload', warnBeforeUnload)
  return () => {
    checks.delete(check)
    if (!checks.size) window.removeEventListener('beforeunload', warnBeforeUnload)
  }
}
