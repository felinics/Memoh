import { h } from 'vue'
import { RouterView, type RouteLocationNormalized, type RouteRecordRaw } from 'vue-router'
import { i18nRef, LOCALE_OPTIONS } from './i18n'
import { loadLocaleMessages } from './i18n/messages'
import { getBotBreadcrumbName } from './lib/bot-breadcrumb'
import { prefetchInIdle } from './lib/idle-prefetch'
import { withStylesheetRecovery } from './lib/chunk-load-error'

/**
 * The persistent chat workspace (sidebar + workbench). App.vue mounts it outside
 * RouterView on chat and settings routes and loads it on demand: it carries
 * the chat UI, Markdown rendering and code highlighting, which the login and
 * onboarding pages must not wait on. prefetchAppPages warms it first.
 */
export const loadMainSection = withStylesheetRecovery(() => import('@/pages/main-section/index.vue'))

/** These routes render in the overlay above the mounted chat workbench. */
export function showsWorkspaceOverlay(route: Pick<RouteLocationNormalized, 'name' | 'path'>): boolean {
  return route.name === 'projects' || route.path.startsWith('/settings')
}

/** Keep the workbench mounted behind projects and settings. */
export function showsChatWorkspace(route: Pick<RouteLocationNormalized, 'name' | 'path'>): boolean {
  return route.name === 'home' || route.name === 'bot' || showsWorkspaceOverlay(route)
}

// ── Settings page loaders ────────────────────────────────────────────────────
// Named consts instead of inline arrows so prefetchAppPages warms EXACTLY
// the functions the routes reference — one copy of each import path, no drift.
// Each is wrapped with withStylesheetRecovery: a stylesheet that failed during
// the background warm-up must not leave the page unstyled when it opens.
const pageSettings = withStylesheetRecovery(() => import('@/pages/settings-section/index.vue'))
const pageBots = withStylesheetRecovery(() => import('@/pages/bots/index.vue'))
const pageBotNew = withStylesheetRecovery(() => import('@/pages/bots/new.vue'))
const pageBotCreateProgress = withStylesheetRecovery(() => import('@/pages/bots/new-progress.vue'))
const pageBotDetail = withStylesheetRecovery(() => import('@/pages/bots/detail.vue'))
const pageProviders = withStylesheetRecovery(() => import('@/pages/providers/index.vue'))
const pageRuntimes = withStylesheetRecovery(() => import('@/pages/runtimes/index.vue'))
const pageUsage = withStylesheetRecovery(() => import('@/pages/usage/index.vue'))
const pagePeople = withStylesheetRecovery(() => import('@/pages/people/index.vue'))
const pageAppearance = withStylesheetRecovery(() => import('@/pages/appearance/index.vue'))
const pageKeyboard = withStylesheetRecovery(() => import('@/pages/keyboard-shortcuts/index.vue'))
const pageProfile = withStylesheetRecovery(() => import('@/pages/profile/index.vue'))
const pageSupermarket = withStylesheetRecovery(() => import('@/pages/supermarket/index.vue'))
const pageSupermarketCategory = withStylesheetRecovery(() => import('@/pages/supermarket/category.vue'))
const pageSupermarketAppDetail = withStylesheetRecovery(() => import('@/pages/supermarket/app-detail.vue'))
const pageAbout = withStylesheetRecovery(() => import('@/pages/about/index.vue'))

/**
 * Settings page loaders warmed by prefetchAppPages, ordered sidebar
 * destinations FIRST and drill-in sub-pages (only reachable through a list
 * page) LAST — warming drill-ins early just competes with the pages a first
 * click can actually hit. Exported so routes.test.ts can pin it to the route
 * table (adding a settings page without adding its loader fails that test).
 */
export const settingsPageLoaders = [
  pageSettings,
  pageBots, pageProviders, pageRuntimes,
  pageUsage, pagePeople, pageAppearance, pageKeyboard,
  pageProfile, pageSupermarket, pageAbout,
  pageBotNew, pageBotCreateProgress, pageBotDetail,
  pageSupermarketCategory, pageSupermarketAppDetail,
]

/**
 * Warm the chat workspace and the settings page chunks during browser idle time.
 *
 * The chat workspace goes first: on the login and onboarding pages it is the
 * next screen, and it is the largest chunk, so warming it while the user types
 * lets the chat open right after sign-in. On chat and settings routes it is
 * already loading (router.ts starts it with the first route), and the warm-up
 * resolves from the module cache.
 *
 * Every settings page is a lazy route chunk, and vue-router only starts
 * loading one AFTER the nav click — the URL and the page both wait on the
 * download, so on a slow connection a first-time click reads as a dead click
 * (measured ~0.6-0.7s on Slow 4G). Warming during idle makes first clicks hit
 * the module cache instead (ES module requests dedupe by URL, so the later
 * real navigation costs nothing). The chunks download one at a time; see
 * lib/idle-prefetch.ts.
 *
 * The other UI languages follow (a few dozen KB each), so a language picked
 * later applies at once. The appearance pages also start them on open, in case
 * the queue hasn't reached them yet.
 */
export function prefetchAppPages(): void {
  prefetchInIdle([
    loadMainSection,
    ...settingsPageLoaders,
    ...LOCALE_OPTIONS.map(({ value }) => () => loadLocaleMessages(value)),
  ])
}

/** Shared page routes; each host owns its router, history, and navigation guards. */
export function createAppRoutes(platform: 'web' | 'desktop'): RouteRecordRaw[] {
  const desktop = platform === 'desktop'
  return [
    {
      path: '/onboarding',
      name: 'onboarding',
      component: () => import('@/pages/onboarding/index.vue'),
    },
    {
      // Chat area. The chat UI (main-section: sidebar + workbench) is mounted
      // persistently in App.vue, NOT here — these routes exist only so the URL
      // (/, /bot/:name) matches and the breadcrumb/active-bot sync works. Their
      // components render nothing; App.vue shows the persistent MainSection on
      // these route names. This is what lets chat survive a trip into settings
      // (fixed overlay) without unmounting/relayout/re-scroll.
      path: '/',
      component: { render: () => null },
      children: [
        {
          name: 'home',
          path: '',
          component: { render: () => null },
          meta: {
            breadcrumb: i18nRef('sidebar.chat'),
          },
        },
        {
          name: 'bot',
          path: desktop ? '/bot/:botName?/:sessionId?' : '/bot/:botName?',
          component: { render: () => null },
          meta: {
            breadcrumb: i18nRef('sidebar.chat'),
          },
        },
        {
          // Backwards-compatible redirect for legacy UUID-based chat links.
          path: desktop ? '/chat/:botName?/:sessionId?' : '/chat/:botName?',
          redirect: (to) => {
            const botName = (to.params.botName as string) ?? ''
            return botName
              ? { name: 'bot', params: { botName, ...(desktop ? { sessionId: to.params.sessionId } : {}) } }
              : { name: 'home' }
          },
        },
      ],
    },
    {
      path: '/projects/:projectId?',
      name: 'projects',
      component: withStylesheetRecovery(() => import('@/pages/projects/index.vue')),
      meta: { breadcrumb: i18nRef('projects.title') },
    },
    {
      path: '/settings',
      component: pageSettings,
      // Web needs bare /settings for the mobile navigation list.
      ...(desktop ? { redirect: '/settings/bots' } : {}),
      children: [
        {
          path: 'bots',
          component: { render: () => h(RouterView) },
          meta: {
            breadcrumb: i18nRef('sidebar.bots'),
          },
          children: [
            {
              name: 'bots',
              path: '',
              component: pageBots,
            },
            {
              name: 'bot-new',
              path: 'new',
              component: pageBotNew,
              meta: {
                breadcrumb: i18nRef('bots.createBot'),
              },
            },
            {
              name: 'bot-create-progress',
              path: 'new/progress',
              component: pageBotCreateProgress,
              meta: {
                breadcrumb: i18nRef('bots.createBot'),
              },
            },
            {
              name: 'bot-detail',
              path: ':botName',
              component: pageBotDetail,
              meta: {
                // Resolve the bot's display name from the registry the detail page
                // populates; never echo the raw `bot-<uuid>` route param. Unknown
                // names yield '' so the back affordance shows its generic label.
                breadcrumb: (route: RouteLocationNormalized) =>
                  getBotBreadcrumbName(String(route.params.botName ?? '')),
              },
            },
          ],
        },
        {
          name: 'providers',
          path: 'providers',
          component: pageProviders,
          meta: {
            breadcrumb: i18nRef('sidebar.providers'),
          },
        },
        {
          name: 'runtimes',
          path: 'runtimes',
          component: pageRuntimes,
          meta: {
            breadcrumb: i18nRef('sidebar.runtimes'),
          },
        },
        {
          name: 'web-search',
          path: 'web-search',
          redirect: to => ({ name: 'providers', query: { ...to.query, tab: 'web-search' }, hash: to.hash }),
        },
        {
          name: 'voice',
          path: 'voice',
          redirect: to => ({ name: 'providers', query: { ...to.query, tab: 'voice' }, hash: to.hash }),
        },
        {
          name: 'video',
          path: 'video',
          redirect: to => ({ name: 'providers', query: { ...to.query, tab: 'video' }, hash: to.hash }),
        },
        // Preserve legacy voice links, including their provider detail query.
        {
          path: 'speech',
          redirect: to => ({ name: 'providers', query: { ...to.query, tab: 'voice' }, hash: to.hash }),
        },
        {
          path: 'transcription',
          redirect: to => ({ name: 'providers', query: { ...to.query, tab: 'voice' }, hash: to.hash }),
        },
        // The Memory page was removed — its settings now live in each bot's
        // Memories tab — so old links and desktop deep links land on Bots.
        {
          path: 'memory',
          redirect: { name: 'bots' },
        },
        {
          name: 'usage',
          path: 'usage',
          component: pageUsage,
          meta: {
            breadcrumb: i18nRef('sidebar.usage'),
          },
        },
        {
          name: 'people',
          path: 'people',
          component: pagePeople,
          meta: {
            breadcrumb: i18nRef('sidebar.people'),
            adminOnly: true,
          },
        },
        {
          name: 'appearance',
          path: 'appearance',
          component: pageAppearance,
          meta: {
            breadcrumb: i18nRef('sidebar.appearance'),
          },
        },
        {
          name: 'keyboard',
          path: 'keyboard',
          component: pageKeyboard,
          meta: {
            breadcrumb: i18nRef('sidebar.keyboard'),
          },
        },
        {
          name: 'profile',
          path: 'profile',
          component: pageProfile,
          meta: {
            breadcrumb: i18nRef('sidebar.settings'),
          },
        },
        {
          path: 'supermarket',
          component: { render: () => h(RouterView) },
          meta: {
            breadcrumb: i18nRef('sidebar.supermarket'),
          },
          children: [
            {
              name: 'supermarket',
              path: '',
              component: pageSupermarket,
            },
            {
              name: 'supermarket-category',
              path: 'category/:categoryId',
              component: pageSupermarketCategory,
              meta: {
                breadcrumb: (route: RouteLocationNormalized) => route.params.categoryId,
              },
            },
            {
              name: 'supermarket-app-detail',
              path: ':registryId/:appId',
              component: pageSupermarketAppDetail,
              meta: {
                breadcrumb: (route: RouteLocationNormalized) => route.params.appId,
              },
            },
          ],
        },
        {
          name: 'about',
          path: 'about',
          component: pageAbout,
          meta: {
            breadcrumb: i18nRef('sidebar.about'),
          },
        },
      ],
    },
    {
      name: 'Login',
      path: '/login',
      component: () => import('@/pages/login/index.vue'),
    },
    {
      name: 'oauth-mcp-callback',
      path: '/oauth/mcp/callback',
      component: () => import('@/pages/oauth/mcp-callback.vue'),
    },
    {
      path: '/supermarket',
      redirect: '/settings/supermarket',
    },
    {
      path: '/supermarket/:pathMatch(.*)*',
      redirect: (to) => {
        const rest = Array.isArray(to.params.pathMatch)
          ? to.params.pathMatch.join('/')
          : (to.params.pathMatch ?? '')
        return { path: rest ? `/settings/supermarket/${rest}` : '/settings/supermarket' }
      },
    },
    {
      // Generic provider deep-link target (`#payload=` carries the prefilled
      // provider as base64url JSON; see utils/provider-connect.ts). Standalone
      // confirm page — the key stays in the fragment and is only saved after
      // explicit user confirmation.
      name: 'provider-connect',
      path: '/providers/connect',
      component: () => import('@/pages/providers/connect.vue'),
    },
    // Dev-only component wall. Registered ONLY in dev builds, so the chunk and
    // its auth-bypass guard never exist in production. Reached by setting the
    // `memoh:dev-tools` localStorage flag and navigating to /dev/components.
    ...(import.meta.env.DEV
      ? [
          {
            name: 'dev-components',
            path: '/dev/components',
            component: () => import('@/pages/dev/components/index.vue'),
          },
          {
            name: 'dev-generative-ui',
            path: '/dev/generative-ui',
            component: () => import('@/pages/dev/generative-ui/index.vue'),
          },
        ]
      : []),
    {
      path: '/:pathMatch(.*)*',
      redirect: () => ({ path: '/', query: {}, hash: '' }),
    },
  ]
}
