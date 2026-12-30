import {
  Button,
  MobileTopBarButton,
  ModalShellTitleAction,
  SearchInput,
  Tabs,
  TabsList,
  TabsTrigger,
  cn,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { useRouter } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { useEffect, useState } from 'react'
import {
  MODEL_SOURCES,
  modelSourceLogo,
  prefetchProvidersWorkspace,
  useCurrentTeamId,
  useWorkspaceSessionKey,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { preloadProviderIcons } from '@/shared/icons'
import { NativeProviderContext } from './native-providers'
import { settings, useNativePanel } from '@/shared/settings/native-panel'
import { tryBackFromSettings, useSettingsPages } from '@/shared/routing'
import { useTargetOrchestrator } from '@/shared/targets'
import { ModelsTabPanel } from './ModelsTabPanel'
import {
  PROVIDER_SCOPES,
  SCOPES_WITH_ADD,
  buildProvidersSubpath,
  getProviderScopeLabel,
  isProviderScopeTab,
  parseProvidersSubpath,
  parseProvidersTargetScope,
  type ProviderScopeTab,
} from './provider-scopes'
import { VideoTabPanel } from './VideoTabPanel'
import { VoiceTabPanel } from './VoiceTabPanel'
import { WebSearchTabPanel } from './WebSearchTabPanel'

let catalogPreload: Promise<void> | undefined

export interface ProvidersSettingsPageProps {
  readonly subpath?: readonly string[]
  readonly initialSubpath?: readonly string[]
  readonly onSubpathChange?: (
    subpath?: readonly string[],
    options?: { readonly replace?: boolean; readonly target?: string },
  ) => void
}

export function ProvidersSettingsPage(props: ProvidersSettingsPageProps = {}) {
  const scope = useWorkspaceSessionKey()
  return <ProvidersWorkspace key={scope} {...props} />
}

function ProvidersWorkspace({
  subpath,
  initialSubpath,
  onSubpathChange,
}: ProvidersSettingsPageProps) {
  const m = useMessages()
  const router = useRouter()
  const native = useNativePanel()
  const isMobile = useSettingsPages()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const effectiveSubpath = subpath ?? initialSubpath
  const parsedRoute = parseProvidersSubpath(effectiveSubpath)

  useEffect(() => {
    prefetchProvidersWorkspace(queryClient, teamId)
    if (native) return
    catalogPreload ??= preloadProviderIcons(MODEL_SOURCES.map(modelSourceLogo)).finally(() => {
      catalogPreload = undefined
    })
  }, [native, queryClient, teamId])

  const targetOrchestrator = useTargetOrchestrator()
  const activeTarget = targetOrchestrator?.activeTarget ?? null
  const [dismissedTarget, setDismissedTarget] = useState<string | null>(null)
  const targetScope =
    activeTarget && activeTarget !== dismissedTarget
      ? parseProvidersTargetScope(activeTarget)
      : null

  const [localScope, setLocalScope] = useState<ProviderScopeTab>(parsedRoute.scope)
  const [localDetailKey, setLocalDetailKey] = useState<string | undefined>(parsedRoute.detailKey)
  const [prevAppliedTargetScope, setPrevAppliedTargetScope] = useState<ProviderScopeTab | null>(targetScope)
  const [searchQuery, setSearchQuery] = useState('')
  const [addOpenScope, setAddOpenScope] = useState<ProviderScopeTab | null>(null)

  const isControlled = subpath !== undefined && Boolean(onSubpathChange)
  if (!isControlled && targetScope && targetScope !== prevAppliedTargetScope) {
    setPrevAppliedTargetScope(targetScope)
    setLocalScope(targetScope)
    setLocalDetailKey(undefined)
  } else if (!targetScope && prevAppliedTargetScope !== null) {
    setPrevAppliedTargetScope(null)
  }

  const activeScope: ProviderScopeTab =
    targetScope ?? (isControlled ? parsedRoute.scope : localScope)
  const activeDetailKey: string | undefined = targetScope
    ? undefined
    : isControlled
      ? parsedRoute.detailKey
      : localDetailKey

  // Persist a deep-link scope transition into route state so clearing activeTarget
  // after highlight completion does not snap the Providers view back to the Models tab.
  useEffect(() => {
    if (!targetScope || !isControlled) return
    if (parsedRoute.scope !== targetScope || parsedRoute.detailKey) {
      onSubpathChange?.(buildProvidersSubpath(targetScope), { replace: true, target: activeTarget ?? undefined })
    }
  }, [activeTarget, isControlled, onSubpathChange, parsedRoute.detailKey, parsedRoute.scope, targetScope])

  const isDetail = Boolean(activeDetailKey)
  const showAdd = SCOPES_WITH_ADD.has(activeScope)

  function handleSelectScope(nextScope: ProviderScopeTab) {
    if (activeTarget) setDismissedTarget(activeTarget)
    setLocalScope(nextScope)
    setLocalDetailKey(undefined)
    setAddOpenScope(null)
    onSubpathChange?.(buildProvidersSubpath(nextScope), { replace: true })
  }

  function handleOpenDetail(scope: ProviderScopeTab, key: string) {
    if (activeTarget) setDismissedTarget(activeTarget)
    setLocalScope(scope)
    setLocalDetailKey(key)
    // Saving a template assigns its permanent ID within the same editor.
    onSubpathChange?.(buildProvidersSubpath(scope, key), { replace: !isMobile || isDetail })
  }

  function handleCloseDetail(scope: ProviderScopeTab) {
    if (activeTarget) setDismissedTarget(activeTarget)
    setLocalScope(scope)
    setLocalDetailKey(undefined)
    if (isControlled && isMobile && tryBackFromSettings(router)) return
    onSubpathChange?.(buildProvidersSubpath(scope), { replace: true })
  }

  const panels = (
    <>
      {activeScope === 'models' && (
        <ModelsTabPanel
          searchQuery={searchQuery}
          detailKey={activeDetailKey}
          onOpenDetail={(key) => handleOpenDetail('models', key)}
          onCloseDetail={() => handleCloseDetail('models')}
          addOpen={addOpenScope === 'models'}
          onAddOpenChange={(open) => setAddOpenScope(open ? 'models' : null)}
        />
      )}

      {activeScope === 'voice' && (
        <VoiceTabPanel
          searchQuery={searchQuery}
          detailKey={activeDetailKey}
          onOpenDetail={(key) => handleOpenDetail('voice', key)}
          onCloseDetail={() => handleCloseDetail('voice')}
          addSpeechOpen={addOpenScope === 'voice'}
          onAddSpeechOpenChange={(open) => setAddOpenScope(open ? 'voice' : null)}
        />
      )}

      {activeScope === 'video' && (
        <VideoTabPanel
          searchQuery={searchQuery}
          detailKey={activeDetailKey}
          onOpenDetail={(key) => handleOpenDetail('video', key)}
          onCloseDetail={() => handleCloseDetail('video')}
          addOpen={addOpenScope === 'video'}
          onAddOpenChange={(open) => setAddOpenScope(open ? 'video' : null)}
        />
      )}

      {activeScope === 'web-search' && (
        <WebSearchTabPanel
          searchQuery={searchQuery}
          detailKey={activeDetailKey}
          onOpenDetail={(key) => handleOpenDetail('web-search', key)}
          onCloseDetail={() => handleCloseDetail('web-search')}
        />
      )}
    </>
  )

  if (native) {
    const page = {
      name: 'providers',
      action: showAdd
        ? settings.action('add', m.provider_addBtn(), () => setAddOpenScope(activeScope))
        : undefined,
      groups: [settings.group(undefined,
        settings.choice('scope', m.sidebar_providers(), activeScope, PROVIDER_SCOPES.map(scope => ({
          label: getProviderScopeLabel(scope.tab, m), value: scope.tab,
        })), handleSelectScope, { tabs: true }),
        settings.field('search', m.provider_searchPlaceholder(), searchQuery, setSearchQuery, { format: 'search' }))],
    }
    return <NativeProviderContext value={page}>{panels}</NativeProviderContext>
  }

  return (
    <div className="flex flex-col gap-6 max-md:gap-5">
      {isMobile && !isDetail && showAdd && (
        <ModalShellTitleAction>
          <MobileTopBarButton
            label={m.provider_addBtn()}
            onClick={() => setAddOpenScope(activeScope)}
          >
            <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
          </MobileTopBarButton>
        </ModalShellTitleAction>
      )}

      {!isDetail && (
        <div className="flex flex-wrap items-center justify-between gap-3 max-md:flex-col max-md:items-stretch max-md:gap-3">
          <div className="max-md:scroll-none max-md:-mx-4 max-md:overflow-x-auto max-md:px-4">
            <Tabs
              value={activeScope}
              onValueChange={(nextValue) => {
                if (isProviderScopeTab(nextValue)) {
                  handleSelectScope(nextValue)
                }
              }}
            >
              <TabsList
                variant="pill"
                className="max-md:flex max-md:w-max max-md:min-w-full max-md:p-1"
              >
                {PROVIDER_SCOPES.map((scope) => (
                  <TabsTrigger
                    key={scope.tab}
                    value={scope.tab}
                    className="max-md:h-9 max-md:flex-1 max-md:px-3.5 max-md:text-[13.5px]"
                  >
                    {getProviderScopeLabel(scope.tab, m)}
                  </TabsTrigger>
                ))}
              </TabsList>
            </Tabs>
          </div>

          <div className="flex items-center">
            <SearchInput
              className="md:w-44"
              value={searchQuery}
              placeholder={m.provider_searchPlaceholder()}
              onValueChange={setSearchQuery}
            />
            {!isMobile && (
              <div
                className={cn(
                  'overflow-hidden transition-[max-width,margin] duration-200 ease-out',
                  showAdd ? 'ml-2 max-w-32' : 'ml-0 max-w-0',
                )}
                inert={!showAdd ? true : undefined}
              >
                <Button
                  variant="primary"
                  size="sm"
                  leadingIcon={<Plus size={14} strokeWidth={1.6} aria-hidden="true" />}
                  className={cn(
                    'whitespace-nowrap transition-opacity duration-200',
                    showAdd ? 'opacity-100' : 'opacity-0',
                  )}
                  onClick={() => setAddOpenScope(activeScope)}
                >
                  {m.provider_addBtn()}
                </Button>
              </div>
            )}
          </div>
        </div>
      )}

      {panels}
    </div>
  )
}
