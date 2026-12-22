import { useRouter } from '@tanstack/react-router'
import {
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
} from '@memohai/ui'
import { BrainCircuit, Package, Plug } from 'lucide-react'
import { useEffect, useRef, useState, type ReactNode } from 'react'
import { toast } from 'sonner'
import {
  apiErrorStatus,
  appDisplayName,
  canUseBotList,
  prerequisiteOrder,
  useAppOperationsStore,
  useBotAppsQuery,
  useBotsQuery,
  useConnectorsCatalogQuery,
  useCurrentTeamId,
  useWorkspaceDependenciesQuery,
  type AppTranslations,
} from '@/data'
import { onPageHide } from '@/infra/browser-host'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { useLocale, useMessages } from '@/infra/i18n'
import { canManageBotPermissions } from '@/modules/bots/shared/permissions'
import {
  AppProgressDialog,
  canAutoStartConnectorOAuth,
  notifyAppBackgroundOutcome,
  prepareConnectorOAuthPopup,
} from '@/shared/app-operations'
import { BotSelect } from '@/shared/bot-select'
import { buildSessionPath, closeSettingsOverlay } from '@/shared/routing'

export interface InstallableAppDescriptor {
  readonly app_id: string
  readonly registry_id: string
  readonly revision?: string
  readonly name?: string
  readonly version?: string
  readonly translations?: AppTranslations
  readonly skills?: readonly { readonly skill_id?: string; readonly name?: string }[]
  readonly dependencies?: readonly string[]
  readonly connectors?: readonly { readonly type: string; readonly required: boolean }[]
}

export interface InstallAppDialogProps {
  readonly children?: ReactNode
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly pkg: InstallableAppDescriptor | null
  readonly defaultBotId?: string
  readonly lockBot?: boolean
  readonly onDismiss?: () => void
  readonly onRetryPreview?: () => void
  readonly onInstalled?: (botId: string) => void
}

export function InstallAppDialog({
  open,
  onOpenChange,
  pkg,
  defaultBotId = '',
  lockBot = false,
  onDismiss,
  onRetryPreview,
  onInstalled,
  children,
}: InstallAppDialogProps) {
  const native = useNativePanel()
  const m = useMessages()
  const { locale } = useLocale()
  const router = useRouter()
  const { teamId } = useCurrentTeamId()

  const [selectedBotId, setSelectedBotId] = useState(defaultBotId)
  const [progressOpen, setProgressOpen] = useState(false)
  const [activeOperationKey, setActiveOperationKey] = useState<string | null>(null)
  const [oauthPopup, setOauthPopup] = useState<Window | null>(null)
  const oauthPopupRef = useRef<Window | null>(null)

  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setSelectedBotId(defaultBotId)
    }
  }

  const pkgSkills = pkg?.skills ?? []
  const directDependencies = pkg?.dependencies ?? []
  const pkgConnectors = pkg?.connectors ?? []

  const botsQuery = useBotsQuery({ enabled: open || progressOpen, verifyOnOpen: open })
  const bots = botsQuery.data?.items ?? []
  const managedBots = bots.filter(bot =>
    bot.id && bot.status !== 'deleting' && canManageBotPermissions(bot.current_user_permissions))
  const selected = managedBots.find(bot => bot.id === selectedBotId)
  const checkingBots = botsQuery.isPending || botsQuery.isFetching
  const botsAvailable = !checkingBots && !botsQuery.isError && canUseBotList(botsQuery)

  // Links and the local navigation cache may refer to a bot that has been
  // removed, transferred or restricted since the link was created.
  const appsQuery = useBotAppsQuery(selected?.id ?? '', {
    enabled: open && botsAvailable && Boolean(selected),
    verifyOnOpen: true,
  })
  const workspace = appsQuery.data?.workspace_state
  const checkingApps = appsQuery.isPending || appsQuery.isFetching
  const appsFailed = appsQuery.isError || !Array.isArray(appsQuery.data?.items)
    || (workspace != null && !['running', 'not_running', 'missing'].includes(workspace))
  const canInstall = open && botsAvailable && Boolean(selected) && !checkingApps && !appsFailed
    && (!workspace || workspace === 'running') && Boolean(pkg?.revision)

  let unavailable = ''
  let retry: (() => void) | undefined
  if (!checkingBots && !botsAvailable) {
    unavailable = m.common_loadFailed()
    retry = () => void botsQuery.refetch()
  } else if (botsAvailable && !bots.length) {
    unavailable = m.bots_emptyTitle()
  } else if (botsAvailable && (!managedBots.length || (selectedBotId && !selected))) {
    unavailable = m.supermarket_sidebar_manageRequired()
  } else if (botsAvailable && selected && !checkingApps) {
    if (appsFailed) {
      unavailable = apiErrorStatus(appsQuery.error) === 403
        ? m.supermarket_sidebar_manageRequired()
        : m.apps_loadFailed()
      retry = () => void appsQuery.refetch()
    } else if (workspace === 'missing' || workspace === 'not_running') {
      unavailable = workspace === 'missing'
        ? m.errors_workspace_dependency_workspace_missing()
        : m.errors_workspace_dependency_workspace_not_running()
      retry = () => void appsQuery.refetch()
    }
  }

  const catalogQuery = useConnectorsCatalogQuery({
    enabled: open && pkgConnectors.length > 0,
  })
  const dependencyCatalogQuery = useWorkspaceDependenciesQuery({
    enabled: open && directDependencies.length > 0,
  })

  const startOperation = useAppOperationsStore((state) => state.start)

  function closePopup() {
    oauthPopupRef.current?.close()
    oauthPopupRef.current = null
    setOauthPopup(null)
  }

  useEffect(() => {
    const unsubscribe = onPageHide(() => oauthPopupRef.current?.close())
    return () => {
      unsubscribe()
      oauthPopupRef.current?.close()
      oauthPopupRef.current = null
    }
  }, [])

  const requiresMap = new Map(
    (dependencyCatalogQuery.data?.items ?? []).map((item) => [item.id ?? '', item.requires ?? []]),
  )
  const orderedPrereqs = prerequisiteOrder([...directDependencies], (id) => requiresMap.get(id))
  const allNodes = [...directDependencies, ...orderedPrereqs]
  const prerequisites = orderedPrereqs.map((id) => ({
    id,
    requiredBy: allNodes.filter((node) => requiresMap.get(node)?.includes(id)),
  }))

  const hasPreviewItems =
    pkgSkills.length > 0
    || directDependencies.length > 0
    || prerequisites.length > 0
    || pkgConnectors.length > 0

  function handleInstall() {
    if (!canInstall || !selectedBotId || !pkg?.registry_id || !pkg.app_id || !pkg.revision) return
    closePopup()

    const firstConnector = pkgConnectors[0]
    const firstEntry = firstConnector
      ? catalogQuery.data?.find((item) => item.type === firstConnector.type)
      : undefined

    let reservedPopup: Window | null = null
    if (firstEntry?.auth_methods?.[0]?.type === 'oauth2' && canAutoStartConnectorOAuth(firstEntry.status)) {
      reservedPopup = prepareConnectorOAuthPopup(m.common_loading())
      oauthPopupRef.current = reservedPopup
      setOauthPopup(reservedPopup)
    }

    const targetBotId = selectedBotId
    const displayName = appDisplayName(pkg, locale)

    const result = startOperation({
      botId: targetBotId,
      teamId,
      registryId: pkg.registry_id,
      appId: pkg.app_id,
      name: displayName,
      action: 'install',
      installationId: appsQuery.data?.items?.find(item =>
        item.registry_id === pkg.registry_id && item.app_id === pkg.app_id)?.installation_id,
      connectorPlan: { connectors: pkg.connectors ?? [] },
      install: {
        registryId: pkg.registry_id,
        appId: pkg.app_id,
        revision: pkg.revision,
      },
      onBackgroundDone: (operation) => {
        notifyAppBackgroundOutcome(operation, m, m.supermarket_installSuccess())
      },
    })

    if (result.kind === 'busy') {
      closePopup()
      toast.error(m.apps_busy())
      return
    }
    if (result.kind === 'invalid') {
      closePopup()
      return
    }

    setActiveOperationKey(result.operation.key)
    onOpenChange(false)
    setProgressOpen(true)
  }

  function handlePreviewOpenChange(next: boolean) {
    onOpenChange(next)
    if (!next) onDismiss?.()
  }

  function handleProgressOpenChange(nextOpen: boolean) {
    setProgressOpen(nextOpen)
    if (!nextOpen) {
      closePopup()
      onDismiss?.()
    }
  }

  function handleOpenBotApps() {
    if (!selectedBotId) return
    onInstalled?.(selectedBotId)
    if (lockBot || onInstalled) return
    const matchedBot = (botsQuery.data?.items ?? []).find((bot) => bot.id === selectedBotId)
    const handle = matchedBot?.name?.trim() || selectedBotId
    closeSettingsOverlay(router, { replace: true })
    router.history.push(`${buildSessionPath(handle)}?target=bot.apps.installed`)
  }

  const progress = (
    <AppProgressDialog
      open={progressOpen}
      onOpenChange={handleProgressOpenChange}
      operationKey={activeOperationKey}
      oauthPopup={oauthPopup}
      hasSkills={pkgSkills.length > 0}
      doneLabel={lockBot || onInstalled ? m.bots_dependencies_done() : m.apps_viewBotApps()}
      onDone={handleOpenBotApps}
    />
  )
  if (native) {
    if (progressOpen) return progress
    if (!open) return children
    return (
      <NativePanel
        name="supermarket/install"
        title={m.supermarket_appInstallTitle()}
        onBack={() => handlePreviewOpenChange(false)}
        loading={checkingBots || Boolean(selected && checkingApps)}
        groups={[
          settings.group(undefined,
            pkg && settings.info(appDisplayName(pkg, locale), pkg.version),
            !lockBot && settings.choice('bot', m.supermarket_selectBot(), selected?.id ?? '', managedBots.map(bot => ({
              label: bot.display_name || bot.name || bot.id || '', value: bot.id ?? '',
            })), setSelectedBotId),
            Boolean(unavailable) && settings.info(unavailable),
            retry && settings.action('retry', m.common_retry(), retry)),
          hasPreviewItems && settings.group(m.supermarket_installPreview(),
            pkgSkills.length > 0 && settings.info(m.supermarket_installPreviewSkill({ count: pkgSkills.length })),
            ...directDependencies.map(dep => settings.info(dep, m.supermarket_installPreviewDependency())),
            ...prerequisites.map(item => settings.info(item.id,
              m.supermarket_installPreviewPrerequisite({ by: item.requiredBy.join(', ') }))),
            ...pkgConnectors.map(item => settings.info(item.type, item.required
              ? m.supermarket_installPreviewConnector() : m.supermarket_installPreviewConnectorOptional()))),
        ]}
        footer={[
          { id: 'install', label: m.supermarket_install(), run: handleInstall, tone: 'primary', disabled: !canInstall },
        ]}
      />
    )
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handlePreviewOpenChange}>
        <DialogContent size="lg" showClose>
          <DialogHeader className="pr-8">
            <DialogTitle>{m.supermarket_appInstallTitle()}</DialogTitle>
            {pkg && (
              <DialogDescription className="flex flex-wrap items-center gap-x-2 gap-y-1">
                <span>{appDisplayName(pkg, locale)}</span>
                {lockBot && selected && <span>{selected.display_name || selected.name}</span>}
                {pkg.version && <span className="font-mono text-[12px]">v{pkg.version}</span>}
              </DialogDescription>
            )}
          </DialogHeader>

          <DialogBody className="space-y-4">
            {!pkg && (onRetryPreview ? (
              <CalloutBanner
                tone="danger"
                description={m.connectors_loadFailed()}
                action={<Button size="xs" variant="secondary" onClick={onRetryPreview}>{m.common_retry()}</Button>}
              />
            ) : <p className="text-ink-2">{m.common_loading()}</p>)}
            {!lockBot && (
              <FieldStack label={m.supermarket_selectBot()} htmlFor="install-app-bot-select">
                <BotSelect
                  id="install-app-bot-select"
                  bots={managedBots}
                  value={selected?.id ?? ''}
                  onValueChange={setSelectedBotId}
                />
              </FieldStack>
            )}

            {unavailable && (
              <CalloutBanner
                tone="warning"
                description={unavailable}
                action={retry && (
                  <Button type="button" variant="secondary" size="xs" onClick={retry}>
                    {m.common_retry()}
                  </Button>
                )}
              />
            )}

            {pkg && hasPreviewItems && (
              <div className="space-y-2 rounded-xl border border-line p-3.5 text-[12.5px]">
                <p className="font-medium text-ink">{m.supermarket_installPreview()}</p>
                <ul className="space-y-1.5 text-ink-2">
                  {pkgSkills.length > 0 && (
                    <li className="flex items-center gap-2">
                      <BrainCircuit
                        size={14}
                        strokeWidth={1.65}
                        className="shrink-0 text-ink-3"
                        aria-hidden="true"
                      />
                      <span>
                        {m.supermarket_installPreviewSkill({ count: pkgSkills.length })}
                      </span>
                    </li>
                  )}
                  {directDependencies.map((dep) => (
                    <li key={dep} className="flex flex-wrap items-center gap-1.5">
                      <Package
                        size={14}
                        strokeWidth={1.65}
                        className="shrink-0 text-ink-3"
                        aria-hidden="true"
                      />
                      <span className="font-mono text-ink">{dep}</span>
                      <span className="text-ink-3">
                        {m.supermarket_installPreviewDependency()}
                      </span>
                    </li>
                  ))}
                  {prerequisites.map((prerequisite) => (
                    <li key={prerequisite.id} className="flex flex-wrap items-center gap-1.5">
                      <Package
                        size={14}
                        strokeWidth={1.65}
                        className="shrink-0 text-ink-3"
                        aria-hidden="true"
                      />
                      <span className="font-mono text-ink">{prerequisite.id}</span>
                      <span className="text-ink-3">
                        {m.supermarket_installPreviewPrerequisite({
                          by: prerequisite.requiredBy.join(', '),
                        })}
                      </span>
                    </li>
                  ))}
                  {pkgConnectors.map((connector) => (
                    <li key={connector.type} className="flex flex-wrap items-center gap-1.5">
                      <Plug
                        size={14}
                        strokeWidth={1.65}
                        className="shrink-0 text-ink-3"
                        aria-hidden="true"
                      />
                      <span className="font-mono text-ink">{connector.type}</span>
                      <span className="text-ink-3">
                        {connector.required
                          ? m.supermarket_installPreviewConnector()
                          : m.supermarket_installPreviewConnectorOptional()}
                      </span>
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </DialogBody>

          <DialogFooter>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => handlePreviewOpenChange(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="button"
              variant="primary"
              size="sm"
              aria-label={m.supermarket_install()}
              disabled={!canInstall}
              loading={checkingBots || Boolean(selected && checkingApps)}
              onClick={handleInstall}
            >
              {m.supermarket_install()}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {progress}
    </>
  )
}
