import { ResourceLimitsRow } from '@/modules/bots/overview/ResourceLimitsRow'
import { ResourceLimitsDialog } from '@/modules/bots/settings/container/ResourceLimitsDialog'
import { LoginPage } from './LoginPage'
import { BotMembers, useBotOptions } from './BotMembers'
import { PasswordSection } from './PasswordSection'
import type { TargetManifest } from '@memohai/core/targets'
import { baseTargetDomains, baseTargetMoved } from '../base-targets.manifest'
import { createSuspendedRoute } from '../create-suspended-route'
import type { Edition } from '../types'
import { ossAccessPolicy } from './access-policy'

const UsersRoute = createSuspendedRoute(() =>
  import('./UsersPage').then(mod => ({ default: mod.UsersPage })),
)

const OssUsageRoute = createSuspendedRoute(() =>
  import('@/pages/settings/usage/UsageSettingsPage').then(mod => ({ default: mod.UsageSettingsPage })),
)

const OssOnboardingRoute = createSuspendedRoute(() =>
  import('@/pages/auth/OnboardingPage').then((mod) => ({ default: mod.OnboardingPage })),
)

export const ossTargetManifest: TargetManifest = {
  domains: [
    ...baseTargetDomains,
    {
      prefix: 'settings.users', hostHash: '#settings/users', gate: 'auth', kind: 'navigate',
      safety: 'readonly', description: 'Manage local user accounts',
    },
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
      prefix: 'settings.runtimes',
      hostHash: '#settings/runtimes',
      gate: 'auth',
      kind: 'navigate',
      safety: 'confirm-required',
      description: 'Connected runtimes and computer access',
    },
    {
      prefix: 'settings.supermarket',
      hostHash: '#settings/supermarket',
      params: ['app'],
      gate: 'auth',
      kind: 'navigate',
      safety: 'readonly',
      description: 'App supermarket catalog',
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
  extensions: {
    workspace: {
      resources: ResourceLimitsRow,
      resourceDialog: ResourceLimitsDialog,
      members: BotMembers,
      useCreateOptions: useBotOptions,
    },
  },
  useAccountAccess: () => ({ owner: false, isLoading: false }),
  useSearchOptions: () => ({ passwordLogin: true }),
  usePasswordEnabled: () => true,
  usePasswordUpdate: () => undefined,
  useReadiness: () => ({
    query: { error: null, data: null, refetch: () => {}, isFetching: false },
    state: 'active', failed: false, title: '', subtitle: '',
  }),
  useCatalog: () => ({ refresh: async () => {}, pending: false }),
  usePlanAccess: () => false,
  loginPage: LoginPage,
  id: 'oss',
  displayName: 'Memoh OSS',
  routes: [
    {
      id: 'oss-onboarding',
      path: '/onboarding',
      label: 'Onboarding',
      access: {
        accessLevel: 'runtime',
        layout: 'fullscreen',
      },
      component: OssOnboardingRoute,
    },
  ],
  legacyRedirects: [],
  accessPolicy: ossAccessPolicy,
  settingsNavItems: [
    { id: 'users', adminOnly: true, getLabel: m => m.people_members(), group: 'system', order: 10, component: UsersRoute },
    { id: 'usage', getLabel: m => m.sidebar_usage(), group: 'system', order: 20, component: OssUsageRoute },
  ],
  slots: { security: PasswordSection },
  authProvider: {
    id: 'oss-local-auth',
    supportsEmailCode: false,
    supportsOAuth: false,
    supportsPasswordLogin: true,
    supportsMultiTeam: false,
    supportsPlatformAccount: false,
    supportsDeviceSessions: false,
    loginPath: '/login',
  },
  targetManifest: ossTargetManifest,
}
