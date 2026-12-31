import type { TargetManifest } from '@memohai/core/targets'
import { baseTargetDomains, baseTargetMoved } from '../base-targets.manifest'
import { createSuspendedRoute } from '../create-suspended-route'
import type { Edition } from '../types'
import { ossAccessPolicy } from './access-policy'

const OssSetupRoute = createSuspendedRoute(() =>
  import('@/pages/auth/SetupPage').then((mod) => ({ default: mod.SetupPage })),
)

export const ossTargetManifest: TargetManifest = {
  domains: [
    ...baseTargetDomains,
    {
      prefix: 'workbench',
      hostRoute: '/',
      gate: 'auth',
      kind: 'navigate',
      safety: 'readonly',
      description: 'Primary workbench shell',
    },
    {
      prefix: 'settings.providers',
      hostHash: '#settings/providers',
      params: ['provider'],
      gate: 'auth',
      kind: 'navigate',
      safety: 'readonly',
      description: 'Model and capability providers',
    },
    {
      prefix: 'settings.workspaces',
      hostHash: '#settings/workspaces',
      gate: 'auth',
      kind: 'navigate',
      safety: 'readonly',
      description: 'Connected workspaces and setup',
    },
    {
      prefix: 'setup',
      hostRoute: '/setup',
      gate: 'public',
      kind: 'navigate',
      safety: 'readonly',
      description: 'Initial administrator setup flow',
    },
    {
      prefix: 'connect.provider',
      hostRoute: '/connect/provider',
      params: ['provider'],
      gate: 'auth',
      kind: 'open',
      safety: 'confirm-required',
      description: 'Provider connection flow',
    },
  ],
  moved: {
    ...baseTargetMoved,
  },
}

export const ossEdition: Edition = {
  id: 'oss',
  displayName: 'Memoh OSS',
  routes: [
    {
      id: 'oss-setup',
      path: '/setup',
      label: 'Setup',
      access: {
        accessLevel: 'public',
        layout: 'fullscreen',
        exemptUnauthorizedRedirect: true,
      },
      component: OssSetupRoute,
    },
  ],
  legacyRedirects: [],
  accessPolicy: ossAccessPolicy,
  authProvider: {
    id: 'oss-local-auth',
    supportsEmailCode: false,
    supportsOAuth: false,
    supportsPasswordLogin: true,
    supportsMultiTeam: false,
    supportsPlatformAccount: false,
    loginPath: '/login',
  },
  targetManifest: ossTargetManifest,
}
