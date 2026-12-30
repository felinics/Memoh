import {
  AccountIcon,
  AdjustmentsIcon,
  ForwardIcon,
  ProviderIcon,
  SupermarketIcon,
  TeamIcon,
  type LucideProps,
  AppearanceIcon,
  ComputerIcon,
  FeedbackIcon,
  InfoIcon,
  UsageIcon,
} from '@memohai/icon/ui'
import {
  touchFeedback,
  BorderlessFields,
  GroupedCard,
  createMobileTopBarOverrideStore,
  ModalShell,
  useUiPageTarget,
  SettingsRow,
  SettingsSection,
  Spinner,
  TargetScope,
  useTargetPendingBarrier,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { useLocation, useRouter } from '@tanstack/react-router'
import { Suspense, useEffect, useRef, useState, type ComponentProps, type ComponentType, type ReactNode } from 'react'
import { prefetchProvidersWorkspace, useCurrentTeamId, useCurrentUserQuery, supportActions, useSupportState } from '@/data'
import { activeEdition, type Edition, type EditionSettingsNavItem } from '@/editions'
import { lazyPanel, PanelLoadFailure, type PanelRetryProps } from '@/embeds/lazy-panel'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import {
  backOrSettingsOverlay,
  closeSettingsOverlay,
  isAppearanceAdvancedTarget,
  parseSettingsHash,
  switchSettingsSection,
  useSettingsPages,
} from '@/shared/routing'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import { NativePanelError, NativeSectionPanel, useNativePanel } from '@/shared/settings/native-panel'
import { SettingsNavGroups } from '@/shared/settings/SettingsNavGroups'
import { useNativeSettings } from './native/native-settings'
import { SettingsSearch } from './SettingsSearch'
import type { SearchResult } from './settings-search'
import type { ProvidersSettingsPageProps } from './providers/ProvidersSettingsPage'
import { buildProvidersSubpath, parseProvidersTargetScope } from './providers/provider-scopes'
import { ProviderLeaveContext, type ProviderLeaveGuard } from './providers/provider-leave-context'

type NativeSettingsProps = ComponentProps<typeof import('./native/NativeSettings').NativeSettings>

function SettingsLoadFailure({ onRetry, retrying }: PanelRetryProps) {
  if (useNativePanel()) return <NativePanelError retry={onRetry} disabled={retrying} />
  return <PanelLoadFailure onRetry={onRetry} retrying={retrying} />
}

function SettingsSectionFallback() {
  useTargetPendingBarrier(true, 'settings')
  if (useNativePanel()) return <NativeSectionPanel loading groups={[]} />
  return (
    <div className="flex min-h-[240px] flex-1 items-center justify-center">
      <Spinner size="md" />
    </div>
  )
}

const LazyProvidersSettingsPage = lazyPanel<ProvidersSettingsPageProps>(
  async () => ({ default: (await import('./providers/ProvidersSettingsPage')).ProvidersSettingsPage }),
  SettingsLoadFailure,
)
const LazyAppearanceSettingsPage = lazyPanel<{ onOpenAdvanced?: () => void }>(
  async () => ({ default: (await import('./appearance/AppearanceSettingsPage')).AppearanceSettingsPage }),
  SettingsLoadFailure,
)
const LazyAppearanceAdvancedContent = lazyPanel<object>(
  async () => ({ default: (await import('./appearance/AppearanceAdvancedDialog')).AppearanceAdvancedContent }),
  SettingsLoadFailure,
)
const LazyAboutSettingsPage = lazyPanel<object>(
  async () => ({ default: (await import('./about/AboutSettingsPage')).AboutSettingsPage }),
  SettingsLoadFailure,
)
const LazyRuntimesSettingsPage = lazyPanel<object>(
  async () => ({ default: (await import('./runtimes/RuntimesSettingsPage')).RuntimesSettingsPage }),
  SettingsLoadFailure,
)
const LazySupermarketSettingsPage = lazyPanel<object>(
  async () => ({ default: (await import('./supermarket/SupermarketSettingsPage')).SupermarketSettingsPage }),
  SettingsLoadFailure,
)
const LazyAccountSettingsPage = lazyPanel<object>(
  async () => ({ default: (await import('./account/AccountSettingsPage')).AccountSettingsPage }),
  SettingsLoadFailure,
)
const LazyNativeSettings = lazyPanel<NativeSettingsProps>(
  async () => ({ default: (await import('./native/NativeSettings')).NativeSettings }),
)

const CORE_SECTION_PRELOADERS: Readonly<Record<string, () => void>> = {
  providers: () => LazyProvidersSettingsPage.preload(),
  appearance: () => LazyAppearanceSettingsPage.preload(),
  about: () => LazyAboutSettingsPage.preload(),
  runtimes: () => LazyRuntimesSettingsPage.preload(),
  supermarket: () => LazySupermarketSettingsPage.preload(),
  account: () => LazyAccountSettingsPage.preload(),
}

const DEFAULT_SECTION_ID = 'providers'

const REMOVED_SECTION_IDS = new Set(['bots', 'notifications'])

const SECTION_ALIASES: Readonly<Record<string, string>> = {
  general: 'appearance',
  keyboard: 'appearance',
  profile: 'account',
  people: 'users',
}

type NavGroupId = EditionSettingsNavItem['group']

const NAV_GROUP_ORDER: readonly NavGroupId[] = ['workspace', 'team', 'system']

export interface SettingsSectionRenderProps {
  readonly section: string
  readonly subpath: readonly string[]
  readonly onSelectSection: (section: string, subpath?: string | readonly string[]) => void
  readonly onClose: () => void
}

export type SettingsSectionRenderer = (props: SettingsSectionRenderProps) => ReactNode

export interface SettingsOverlayProps {
  readonly open?: boolean
  readonly section?: string
  readonly subpath?: readonly string[]
  readonly onClose?: () => void
  readonly onSelectSection?: (section: string, subpath?: string | readonly string[]) => void
  readonly supportDialog?: ReactNode
  readonly edition?: Edition
  readonly editionSectionRenderers?: Readonly<Record<string, SettingsSectionRenderer>>
}

type NavIconComponent = ComponentType<LucideProps>

interface ResolvedNavItem {
  readonly id: string
  readonly label: string
  readonly icon: NavIconComponent
  readonly group: NavGroupId
  readonly component?: ComponentType
}

const EDITION_NAV_ICONS: Readonly<Record<string, NavIconComponent>> = {
  team: TeamIcon,
  people: TeamIcon,
  users: TeamIcon,
  usage: UsageIcon,
}

function getCoreNavItems(m: Messages): ResolvedNavItem[] {
  return [
    { id: 'providers', label: m.sidebar_providers(), icon: ProviderIcon, group: 'workspace' },
    { id: 'runtimes', label: m.sidebar_runtimes(), icon: ComputerIcon, group: 'workspace' },
    { id: 'supermarket', label: m.sidebar_supermarket(), icon: SupermarketIcon, group: 'workspace' },
    { id: 'account', label: m.settings_accountSection(), icon: AccountIcon, group: 'system' },
    { id: 'appearance', label: m.settings_appearance_title(), icon: AppearanceIcon, group: 'system' },
    { id: 'about', label: m.sidebar_about(), icon: InfoIcon, group: 'system' },
  ]
}

function buildNavGroups(edition: Edition, m: Messages, admin: boolean): {
  readonly groups: readonly { readonly id: NavGroupId; readonly items: readonly ResolvedNavItem[] }[]
  readonly navItems: readonly ResolvedNavItem[]
} {
  const coreItems = getCoreNavItems(m)
  const seen = new Set(coreItems.map((item) => item.id))

  const dynamicItems = [...edition.settingsNavItems]
    .filter(item => !item.adminOnly || admin)
    .sort((a, b) => a.order - b.order)
    .filter((item) => !REMOVED_SECTION_IDS.has(item.id) && !seen.has(item.id))
    .map<ResolvedNavItem>((item) => {
      seen.add(item.id)
      return {
        id: item.id,
        label: item.getLabel(m),
        icon: item.icon ?? EDITION_NAV_ICONS[item.id] ?? AdjustmentsIcon,
        group: item.group,
        component: item.component,
      }
    })

  const byGroup = new Map<NavGroupId, ResolvedNavItem[]>(
    NAV_GROUP_ORDER.map((groupId) => [groupId, []]),
  )

  for (const item of coreItems) {
    byGroup.get(item.group)?.push(item)
  }
  for (const item of dynamicItems) {
    byGroup.get(item.group)?.push(item)
  }

  const groups = NAV_GROUP_ORDER
    .map((id) => ({ id, items: byGroup.get(id) ?? [] }))
    .filter((group) => group.items.length > 0)

  const navItems = groups.flatMap((group) => group.items)
  return { groups, navItems }
}

function resolveActiveSection(
  rawSection: string | undefined,
  navItems: readonly ResolvedNavItem[],
): string {
  if (!rawSection || REMOVED_SECTION_IDS.has(rawSection)) {
    return DEFAULT_SECTION_ID
  }
  const canonical = SECTION_ALIASES[rawSection] ?? rawSection
  if (navItems.some((item) => item.id === canonical)) {
    return canonical
  }
  return DEFAULT_SECTION_ID
}

export function SettingsOverlay({
  open: openProp,
  section: sectionProp,
  subpath: subpathProp,
  onClose,
  onSelectSection,
  supportDialog,
  edition = activeEdition,
  editionSectionRenderers,
}: SettingsOverlayProps) {
  const m = useMessages()
  const router = useRouter()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const liveMobile = useSettingsPages()
  const rawOpen = useLocation({
    select: ({ hash }) => {
      const parsed = parseSettingsHash(hash)
      return openProp ?? Boolean(parsed && parsed.section !== 'feedback')
    },
  })
  const [latchedMobile, setLatchedMobile] = useState<boolean | null>(null)
  if (rawOpen && latchedMobile === null) {
    setLatchedMobile(liveMobile)
  } else if (!rawOpen && latchedMobile !== null) {
    setLatchedMobile(null)
  }
  const isMobile = latchedMobile ?? liveMobile
  useLocale()
  const [mobileTopBarStore] = useState(() => createMobileTopBarOverrideStore())
  const providerLeaveGuard = useRef<ProviderLeaveGuard | null>(null)
  const [registerProviderLeaveGuard] = useState(() => (guard: ProviderLeaveGuard | null) => {
    providerLeaveGuard.current = guard
  })

  const { data: actor } = useCurrentUserQuery({ enabled: false })
  const { groups, navItems } = buildNavGroups(edition, m, actor?.role === 'admin')
  const openView = useLocation({
    select: ({ hash }) => {
      const parsed = parseSettingsHash(hash)
      const open = openProp ?? Boolean(parsed && parsed.section !== 'feedback')
      if (!open) return null
      const section = sectionProp ?? parsed?.section
      const active = isMobile && !section ? null : resolveActiveSection(section, navItems)
      // A focus destination belongs to its own control, even while its chunk loads.
      const page = edition.targetManifest.domains.find(({ hostHash, kind }) => {
        if (!hostHash || kind === 'focus') return false
        const name = parseSettingsHash(hostHash)?.section
        if (!section) return !name
        return kind === 'navigate' && name === section && (SECTION_ALIASES[name] ?? name) === active
      })
      return {
        section: active,
        pageTarget: page?.prefix,
        subpath: subpathProp ?? parsed?.subpath ?? [],
        mobileView: isMobile && !section ? 'index' : 'detail',
      } as const
    },
    structuralSharing: true,
  })
  const isOpen = openView !== null
  const feedbackOpen = useSupportState(state => state.open)
  const feedbackRoute = useLocation({ select: ({ hash }) => parseSettingsHash(hash)?.section === 'feedback' })
  const supportOpen = Boolean(supportDialog) && (feedbackOpen || feedbackRoute)
  const settingsHost = useNativeSettings(isOpen || supportOpen)
  const view = useRetainedValue(openView)
  // Keep the outgoing detail stable during its fade. The index owns no
  // section, so a cold open never mounts the desktop default behind it.
  const detail = useRetainedValue(view?.mobileView === 'detail' ? view : null)
  const activeSection = detail?.section ?? ''
  const activeSubpath = detail?.subpath ?? []
  const mobileAppearance = isMobile && activeSection === 'appearance'
  const advanced = mobileAppearance && activeSubpath[0] === 'advanced'
  const mobileView = view?.mobileView ?? 'detail'
  const shouldRenderBody = view !== null

  useEffect(() => {
    if (!isOpen || isMobile) return
    edition.preloadSettingsChunks?.()
    prefetchProvidersWorkspace(queryClient, teamId)
  }, [edition, isMobile, isOpen, queryClient, teamId])

  function requestLeave(proceed: () => void) {
    if (providerLeaveGuard.current) providerLeaveGuard.current(proceed)
    else proceed()
  }

  function handleClose() {
    if (onClose) {
      onClose()
      return
    }
    if (isMobile) {
      backOrSettingsOverlay(router, null)
      return
    }
    closeSettingsOverlay(router, { replace: true })
  }

  function handleSelectSection(
    nextSection: string,
    nextSubpath?: string | readonly string[],
    options?: { readonly replace?: boolean },
  ) {
    if (onSelectSection) {
      onSelectSection(nextSection, nextSubpath)
      return
    }
    switchSettingsSection(router, nextSection, nextSubpath, {
      replace: options?.replace ?? !isMobile,
    })
  }

  function handleMobileBack() {
    if (mobileView === 'index') return handleClose()
    const overrideBack = mobileTopBarStore.getSnapshot()?.onBack
    if (overrideBack) overrideBack()
    else if (advanced && onSelectSection) onSelectSection('appearance')
    else backOrSettingsOverlay(router, advanced ? 'appearance' : undefined)
  }

  useMobileBackHandler(
    (source) => {
      if (source === 'browser') return 'history'
      handleMobileBack()
      return true
    },
    isMobile && isOpen,
    30,
  )

  const activeNavItem = navItems.find((item) => item.id === activeSection) ?? navItems[0]

  function renderSectionContent(): ReactNode {
    const customRenderer = editionSectionRenderers?.[activeSection]
    if (customRenderer) {
      return customRenderer({
        section: activeSection,
        subpath: activeSubpath,
        onSelectSection: handleSelectSection,
        onClose: handleClose,
      })
    }

    if (activeNavItem?.component) {
      const EditionSectionComponent = activeNavItem.component
      return <EditionSectionComponent />
    }

    switch (activeSection) {
      case 'providers':
        return (
          <ProviderLeaveContext value={openView?.mobileView === 'detail' ? registerProviderLeaveGuard : null}>
            <LazyProvidersSettingsPage
              subpath={activeSubpath}
              onSubpathChange={(nextSubpath, options) => {
                // The editor owns successful saves, deletes and its confirmed Back.
                if (onSelectSection) onSelectSection('providers', nextSubpath)
                else switchSettingsSection(router, 'providers', nextSubpath, { ...options, ignoreBlocker: true })
              }}
            />
          </ProviderLeaveContext>
        )
      case 'appearance':
        return (
          <LazyAppearanceSettingsPage
            onOpenAdvanced={isMobile ? () => handleSelectSection('appearance', 'advanced') : undefined}
          />
        )
      case 'about':
        return <LazyAboutSettingsPage />
      case 'runtimes':
        return <LazyRuntimesSettingsPage />
      case 'supermarket':
        return <LazySupermarketSettingsPage />
      case 'account':
        return <LazyAccountSettingsPage />
      default:
        return (
          <TargetScope prefix="settings">
            <SettingsSection title={activeNavItem?.label ?? activeSection}>
              <SettingsRow>
                <span className="text-[13px] text-ink-3">{m.common_noData()}</span>
              </SettingsRow>
            </SettingsSection>
          </TargetScope>
        )
    }
  }

  const showFeedback = isMobile && Boolean(edition.slots.userMenuSupportItems)
  function selectResult({ section, target, subpath }: SearchResult) {
    if (section.id === 'feedback') {
      requestLeave(() => supportActions().openSupport())
      return
    }
    if (isMobile && section.id === 'appearance') {
      if (target === 'settings.general.advanced') return handleSelectSection('appearance', 'advanced')
      if (isAppearanceAdvancedTarget(target)) subpath = ['advanced']
    }
    if (section.id === 'providers' && target) {
      const scope = parseProvidersTargetScope(target)
      if (scope) subpath = buildProvidersSubpath(scope)
    }
    if (onSelectSection) return requestLeave(() => onSelectSection(section.id, subpath))
    if (!target) return handleSelectSection(section.id, subpath)
    // Keep the target and its host in one history entry, including on mobile.
    const host = section.id === 'appearance' ? 'general' : section.id === 'team' ? 'people' : section.id
    switchSettingsSection(router, host, subpath, { replace: !isMobile, target })
  }

  const sidebar = (
    <SettingsSearch mobile={isMobile} edition={edition} sections={navItems} onSelect={selectResult}>
      <SettingsNavGroups
        groups={groups}
        activeSection={activeSection}
        onSelect={(section) => {
          if (onSelectSection) requestLeave(() => onSelectSection(section))
          else handleSelectSection(section)
        }}
        onHover={(id) => {
          CORE_SECTION_PRELOADERS[id]?.()
          if (id === 'providers') prefetchProvidersWorkspace(queryClient, teamId)
        }}
      />
    </SettingsSearch>
  )

  const mobileNav = groups.map(group => {
    if (group.id !== 'system' || !showFeedback) return group
    const feedback = { id: 'feedback', label: m.sidebar_feedback(), icon: FeedbackIcon, group: group.id }
    return { ...group, items: [...group.items, feedback] }
  })

  const mobileGroups = (
    <>
      {mobileNav.map((group) => (
        <GroupedCard key={group.id} mobile dividerInset="50px 1rem">
          {group.items.map((item) => {
            const Icon = item.icon
            return (
              <button
                {...touchFeedback}
                key={item.id}
                type="button"
                onClick={() => selectResult({ section: item, label: item.label })}
                className="relative flex min-h-[52px] w-full items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none"
              >
                <Icon
                  size={20}
                  className="shrink-0 text-ink-2"
                  aria-hidden="true"
                />
                <span className="min-w-0 flex-1 truncate">{item.label}</span>
                <ForwardIcon
                  size={17}
                  className="shrink-0 text-ink-3"
                  aria-hidden="true"
                />
              </button>
            )
          })}
        </GroupedCard>
      ))}
    </>
  )

  const indexTarget = useUiPageTarget(openView?.mobileView === 'index' ? openView.pageTarget : undefined)
  const mobileIndexContent = (
    <div {...indexTarget} className="mx-auto flex w-full max-w-[580px] flex-col gap-4">
      <SettingsSearch
        mobile={isMobile}
        edition={edition}
        sections={mobileNav.flatMap(group => group.items)}
        onSelect={selectResult}
      >
        {mobileGroups}
      </SettingsSearch>
    </div>
  )

  const sectionContent = detail ? (
    <ScopedErrorBoundary
      resetKey={`${activeSection}:${activeSubpath.join('/')}`}
      fallback={settingsHost.plugin ? retry => <NativePanelError retry={retry} /> : undefined}
    >
      <Suspense fallback={<SettingsSectionFallback />}>
        {renderSectionContent()}
      </Suspense>
    </ScopedErrorBoundary>
  ) : null
  const webSettings = (
    <ModalShell
      open={isOpen}
      onOpenChange={(nextOpen) => {
        if (nextOpen) return
        if (onClose) requestLeave(onClose)
        else handleClose()
      }}
      keyboardScope="settingsOverlay"
      pageTarget={openView?.pageTarget}
      scrollResetKey={activeSection}
      sidebar={shouldRenderBody ? sidebar : undefined}
      mobileLayout={isMobile}
      mobileView={mobileView}
      mobileIndexContent={shouldRenderBody ? mobileIndexContent : undefined}
      mobileIndexTitle={m.sidebar_settings()}
      mobileSubpage={mobileAppearance ? {
        open: advanced,
        title: m.settings_appearance_advanced(),
        content: (
          <ScopedErrorBoundary resetKey="appearance:advanced">
            <Suspense fallback={<SettingsSectionFallback />}>
              <LazyAppearanceAdvancedContent />
            </Suspense>
          </ScopedErrorBoundary>
        ),
      } : undefined}
      onMobileBack={handleMobileBack}
      mobileTopBarStore={mobileTopBarStore}
      title={activeSection === 'about' ? undefined : (activeNavItem?.label ?? m.sidebar_settings())}
      ariaTitle={activeNavItem?.label ?? m.sidebar_about()}
    >
      {sectionContent}
    </ModalShell>
  )

  // Settings forms share the borderless field surface with Bot settings,
  // including dialogs opened from a section.
  if (!isMobile || !settingsHost.plugin) {
    return <BorderlessFields value>{webSettings}{supportDialog}</BorderlessFields>
  }
  const page = mobileView === 'index' ? 'index'
    : mobileAppearance && !editionSectionRenderers?.appearance
      ? advanced ? 'advanced' : 'appearance'
      : editionSectionRenderers?.[activeSection] ? null : 'panel'
  return (
    <BorderlessFields value>
      {!page && webSettings}
      <Suspense fallback={null}>
        <LazyNativeSettings
          plugin={settingsHost.plugin}
          page={isOpen ? page : null}
          section={activeSection}
          supportOpen={supportOpen}
          supportDialog={supportDialog}
          title={activeNavItem?.label ?? m.sidebar_settings()}
          edition={edition}
          groups={mobileNav}
          onSelect={selectResult}
          onBack={handleMobileBack}
          onAdvanced={() => handleSelectSection('appearance', 'advanced')}
          fallback={settingsHost.fallback}
        >
          {page === 'panel' && sectionContent}
        </LazyNativeSettings>
      </Suspense>
    </BorderlessFields>
  )
}
