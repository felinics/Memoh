import { AppearanceIcon, ComputerIcon, ForwardIcon, InfoIcon, ProviderIcon } from '@memohai/icon/ui'
import {
  BorderlessFields,
  GroupedCard,
  ModalShell,
  Spinner,
  createMobileTopBarOverrideStore,
  touchFeedback,
  useTargetPendingBarrier,
  useUiPageTarget,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { useLocation, useRouter } from '@tanstack/react-router'
import { Suspense, useState, type ComponentProps } from 'react'
import { prefetchProvidersWorkspace, useCurrentTeamId } from '@/data'
import type { Edition } from '@/editions'
import { lazyPanel, PanelLoadFailure, type PanelRetryProps } from '@/embeds/lazy-panel'
import { useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import {
  backOrSettingsOverlay,
  closeSettingsOverlay,
  isAppearanceAdvancedTarget,
  parseSettingsHash,
  switchSettingsSection,
  useSettingsPages,
} from '@/shared/routing'
import { NativePanelError, NativeSectionPanel, useNativePanel } from '@/shared/settings/native-panel'
import { SettingsNavGroups } from '@/shared/settings/SettingsNavGroups'
import { useNativeSettings } from './native/native-settings'
import { SettingsSearch } from './SettingsSearch'
import type { SearchResult } from './settings-search'
import { ProviderLeaveContext } from './providers/provider-leave-context'
import type { ProvidersSettingsPageProps } from './providers/ProvidersSettingsPage'
import { buildProvidersSubpath, parseProvidersTargetScope } from './providers/provider-scopes'
import type { NativeSettings as NativeSettingsComponent } from './native/NativeSettings'

type NativeSettingsProps = ComponentProps<typeof NativeSettingsComponent>

function SettingsLoadFailure({ onRetry, retrying }: PanelRetryProps) {
  if (useNativePanel()) return <NativePanelError retry={onRetry} disabled={retrying} />
  return <PanelLoadFailure onRetry={onRetry} retrying={retrying} />
}

function SettingsSectionFallback() {
  useTargetPendingBarrier(true, 'settings')
  if (useNativePanel()) return <NativeSectionPanel loading groups={[]} />
  return <div className="flex min-h-[240px] flex-1 items-center justify-center"><Spinner size="md" /></div>
}

const Providers = lazyPanel<ProvidersSettingsPageProps>(
  async () => ({ default: (await import('./providers/ProvidersSettingsPage')).ProvidersSettingsPage }),
  SettingsLoadFailure,
)
const Workspaces = lazyPanel<object>(
  async () => ({ default: (await import('./workspaces/WorkspacesSettingsPage')).WorkspacesSettingsPage }),
  SettingsLoadFailure,
)
const Appearance = lazyPanel<{ onOpenAdvanced?: () => void }>(
  async () => ({ default: (await import('./appearance/AppearanceSettingsPage')).AppearanceSettingsPage }),
  SettingsLoadFailure,
)
const Advanced = lazyPanel<object>(
  async () => ({ default: (await import('./appearance/AppearanceAdvancedDialog')).AppearanceAdvancedContent }),
  SettingsLoadFailure,
)
const About = lazyPanel<object>(
  async () => ({ default: (await import('./about/AboutSettingsPage')).AboutSettingsPage }),
  SettingsLoadFailure,
)
const NativeSettings = lazyPanel<NativeSettingsProps>(
  async () => ({ default: (await import('./native/NativeSettings')).NativeSettings }),
)

export function SettingsOverlay({ edition }: { edition: Edition }) {
  const m = useMessages()
  const router = useRouter()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const navItems = [
    { id: 'providers', label: m.models_title(), icon: ProviderIcon, preload: () => Providers.preload() },
    { id: 'workspaces', label: m.settings_workspaces_title(), icon: ComputerIcon, preload: () => Workspaces.preload() },
    { id: 'appearance', label: m.settings_appearance_title(), icon: AppearanceIcon, preload: () => Appearance.preload() },
    { id: 'about', label: m.sidebar_about(), icon: InfoIcon, preload: () => About.preload() },
  ]
  const groups = [{ id: 'settings', items: navItems }]
  const liveMobile = useSettingsPages()
  const parsed = useLocation({ select: ({ hash }) => parseSettingsHash(hash), structuralSharing: true })
  const isOpen = parsed !== null
  const [latchedMobile, setLatchedMobile] = useState<boolean | null>(null)
  if (isOpen && latchedMobile === null) setLatchedMobile(liveMobile)
  else if (!isOpen && latchedMobile !== null) setLatchedMobile(null)
  const isMobile = latchedMobile ?? liveMobile
  const [mobileTopBarStore] = useState(() => createMobileTopBarOverrideStore())
  const settingsHost = useNativeSettings(isOpen)
  const view = useRetainedValue(parsed)
  const mobileView = isMobile && !view?.section ? 'index' : 'detail'
  const detail = useRetainedValue(mobileView === 'detail' ? view : null)
  const activeNavItem = navItems.find(item => item.id === detail?.section) ?? navItems[0]!
  const activeSection = activeNavItem.id
  const activeSubpath = detail?.subpath ?? []
  const mobileAppearance = isMobile && activeSection === 'appearance'
  const advanced = mobileAppearance && activeSubpath[0] === 'advanced'
  const pageTarget = edition.targetManifest.domains.find(({ hostHash, kind }) => {
    if (!hostHash || kind === 'focus') return false
    const section = parseSettingsHash(hostHash)?.section
    return !view?.section ? !section : kind === 'navigate' && section === activeSection
  })?.prefix

  function handleClose() {
    if (isMobile) backOrSettingsOverlay(router, null)
    else closeSettingsOverlay(router, { replace: true })
  }
  function handleMobileBack() {
    if (mobileView === 'index') return handleClose()
    const overrideBack = mobileTopBarStore.getSnapshot()?.onBack
    if (overrideBack) overrideBack()
    else backOrSettingsOverlay(router, advanced ? 'appearance' : undefined)
  }
  useMobileBackHandler((source) => {
    if (source === 'browser') return 'history'
    handleMobileBack()
    return true
  }, isMobile && isOpen, 30)

  function selectResult({ section, target, subpath }: SearchResult) {
    if (isMobile && section.id === 'appearance' && (target === 'settings.general.advanced' || isAppearanceAdvancedTarget(target))) {
      subpath = ['advanced']
    }
    if (section.id === 'providers' && target) {
      const scope = parseProvidersTargetScope(target)
      if (scope) subpath = buildProvidersSubpath(scope)
    }
    switchSettingsSection(router, section.id, subpath, { replace: !isMobile, target })
  }
  function openAdvanced() {
    switchSettingsSection(router, 'appearance', 'advanced', { replace: false })
  }

  const sidebar = (
    <SettingsSearch mobile={false} sections={navItems} onSelect={selectResult}>
      <SettingsNavGroups
        groups={groups}
        activeSection={activeSection}
        onSelect={(section) => switchSettingsSection(router, section, undefined, { replace: true })}
        onHover={(id) => {
          navItems.find(item => item.id === id)?.preload()
          if (id === 'providers') prefetchProvidersWorkspace(queryClient, teamId)
        }}
      />
    </SettingsSearch>
  )
  const indexTarget = useUiPageTarget(mobileView === 'index' ? pageTarget : undefined)
  const mobileIndexContent = (
    <div {...indexTarget} className="mx-auto flex w-full max-w-[580px] flex-col gap-4">
      <SettingsSearch mobile sections={navItems} onSelect={selectResult}>
        <GroupedCard mobile dividerInset="50px 1rem">
          {navItems.map(({ id, label, icon: Icon }) => (
            <button
              {...touchFeedback}
              key={id}
              type="button"
              onClick={() => switchSettingsSection(router, id, undefined, { replace: false })}
              className="relative flex min-h-[52px] w-full items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none"
            >
              <Icon size={20} className="shrink-0 text-ink-2" aria-hidden="true" />
              <span className="min-w-0 flex-1 truncate">{label}</span>
              <ForwardIcon size={17} className="shrink-0 text-ink-3" aria-hidden="true" />
            </button>
          ))}
        </GroupedCard>
      </SettingsSearch>
    </div>
  )
  const sectionContent = detail ? (
    <ScopedErrorBoundary
      resetKey={`${activeSection}:${activeSubpath.join('/')}`}
      fallback={settingsHost.plugin ? retry => <NativePanelError retry={retry} /> : undefined}
    >
      <Suspense fallback={<SettingsSectionFallback />}>
        {activeSection === 'providers' ? (
          <ProviderLeaveContext value={isOpen && mobileView === 'detail'}>
            <Providers
              subpath={activeSubpath}
              onSubpathChange={(subpath, options) => {
                // The editor already confirmed the transition on save/delete or Back.
                switchSettingsSection(router, 'providers', subpath, { ...options, ignoreBlocker: true })
              }}
            />
          </ProviderLeaveContext>
        ) : activeSection === 'workspaces' ? (
          <Workspaces />
        ) : activeSection === 'about' ? <About /> : <Appearance onOpenAdvanced={isMobile ? openAdvanced : undefined} />}
      </Suspense>
    </ScopedErrorBoundary>
  ) : null

  if (isMobile && settingsHost.plugin) {
    const page = mobileView === 'index' ? 'index' : mobileAppearance ? advanced ? 'advanced' : 'appearance' : 'panel'
    return (
      <BorderlessFields value>
        <Suspense fallback={null}>
          <NativeSettings
            plugin={settingsHost.plugin}
            page={isOpen ? page : null}
            section={activeSection}
            title={activeNavItem.label}
            groups={groups}
            onSelect={selectResult}
            onBack={handleMobileBack}
            onAdvanced={openAdvanced}
            fallback={(error) => settingsHost.fallback(error)}
          >
            {page === 'panel' && sectionContent}
          </NativeSettings>
        </Suspense>
      </BorderlessFields>
    )
  }
  return (
    <BorderlessFields value>
      <ModalShell
        open={isOpen}
        onOpenChange={(open) => { if (!open) handleClose() }}
        keyboardScope="settingsOverlay"
        pageTarget={pageTarget}
        scrollResetKey={activeSection}
        sidebar={view ? sidebar : undefined}
        mobileLayout={isMobile}
        mobileView={mobileView}
        mobileIndexContent={view ? mobileIndexContent : undefined}
        mobileIndexTitle={m.sidebar_settings()}
        mobileSubpage={mobileAppearance ? {
          open: advanced,
          title: m.settings_appearance_advanced(),
          content: (
            <ScopedErrorBoundary resetKey="appearance:advanced">
              <Suspense fallback={<SettingsSectionFallback />}><Advanced /></Suspense>
            </ScopedErrorBoundary>
          ),
        } : undefined}
        onMobileBack={handleMobileBack}
        mobileTopBarStore={mobileTopBarStore}
        title={activeSection === 'about' ? undefined : activeNavItem.label}
        ariaTitle={activeNavItem.label}
      >
        {sectionContent}
      </ModalShell>
    </BorderlessFields>
  )
}
