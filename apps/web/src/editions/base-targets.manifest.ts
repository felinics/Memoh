import type { TargetDomainEntry } from '@memohai/core/targets'

export const baseTargetDomains: readonly TargetDomainEntry[] = [
  {
    prefix: 'chat',
    hostRoute: '/@{$handle}',
    params: ['handle', 'session'],
    gate: 'auth',
    kind: 'focus',
    safety: 'readonly',
    description: 'Active conversation view',
  },
  {
    prefix: 'settings',
    hostHash: '#settings',
    gate: 'auth',
    kind: 'open',
    safety: 'readonly',
    description: 'Global settings overlay',
  },
  {
    prefix: 'settings.general',
    hostHash: '#settings/appearance',
    gate: 'auth',
    kind: 'focus',
    safety: 'readonly',
    description: 'General preferences',
  },
  {
    prefix: 'settings.about',
    hostHash: '#settings/about',
    gate: 'auth',
    kind: 'focus',
    safety: 'readonly',
    description: 'About Memoh, version info, desktop updates, and server connection',
  },
  {
    prefix: 'auth.login',
    hostRoute: '/login',
    gate: 'public',
    kind: 'navigate',
    safety: 'readonly',
    description: 'Sign in screen',
  },
]

export const baseTargetMoved: Readonly<Record<string, string>> = {}
