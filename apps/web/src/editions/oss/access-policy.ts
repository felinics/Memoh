import type { AccessPolicy } from '../types'

export const ossAccessPolicy: AccessPolicy = {
  async evaluate({ pathname, query, returnTo, ensureOnboarding, resetOnboarding, meta }) {
    if (query.restart_onboarding === '1' && resetOnboarding) {
      const reset = await resetOnboarding()
      return { kind: 'redirect', to: reset ? '/onboarding' : '/', replace: true }
    }
    if (meta.accessLevel !== 'runtime') return { kind: 'allow' }
    const complete = await ensureOnboarding()
    if (pathname === '/onboarding') {
      if (complete) return { kind: 'redirect', to: returnTo.consume(query.return_to), replace: true }
    } else if (!complete) {
      return { kind: 'redirect', to: returnTo.buildOnboardingRedirect(returnTo.captureCurrent()), replace: true }
    }
    return { kind: 'allow' }
  },
}
