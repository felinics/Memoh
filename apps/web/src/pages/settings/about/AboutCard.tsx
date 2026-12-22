import type {
  HostServerConnectionBridge,
  HostServerConnectionErrorCode,
  HostUpdateBridge,
  HostUpdateState,
} from '@memohai/core/host'
import {
  ActionCard,
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  Input,
  SettingsRow,
  SettingsSection,
  SurfaceCard,
  Switch,
  useIsMobileViewport,
} from '@memohai/ui'
import type { UiTargetAttributes } from '@memohai/ui'
import { useRouter, useRouterState } from '@tanstack/react-router'
import {
  BookOpen,
  ChevronRight,
  ExternalLink,
  MessageSquare,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
} from 'lucide-react'
import { useState, type Ref } from 'react'
import { toast } from 'sonner'
import {
  invalidateAccessSessionCache,
  notifyAuthSessionCleared,
  setupApiClient,
  useWebReleaseQuery,
  latestReleaseUrl,
  useServerCapabilitiesQuery,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { replaceWindowLocation } from '@/infra/browser-actions'
import { applyDesktopUpdateState, useDesktopUpdates } from '@/infra/desktop-updates'
import { getMessages, useMessages, type Messages } from '@/infra/i18n'
import { MarkdownContent } from '@/modules/chat/transcript/MarkdownContent'
import { toastApiError } from '@/shared/feedback/toast-error'
import { markAppEntryAnimation, parseSettingsHash, switchSettingsSection } from '@/shared/routing'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'

const GITHUB_REPO = 'felinics/memoh'
const SEMVER_PATTERN = /^\d+\.\d+/

function normalizeVersion(version?: string | null): string {
  return (version ?? '').trim().replace(/^v/i, '')
}

function isSemverVersion(version?: string | null): boolean {
  return SEMVER_PATTERN.test(normalizeVersion(version))
}

function formatVersionBadge(version: string | null | undefined, m: Messages): string {
  const normalized = normalizeVersion(version)
  if (!normalized) return ''
  return isSemverVersion(normalized) ? m.settings_versionTag({ version: normalized }) : normalized
}

function cleanReleaseNotes(body: string): string {
  if (!body) return ''
  return body
    .replace(/<\/?samp>/gi, '')
    .replace(
      /(?:<)?(https:\/\/github\.com\/[^/]+\/[^/]+\/(?:issues|pull)\/(\d+))(?:>)?/g,
      (match, url: string, id: string, offset: number, str: string) => {
        if (str.substring(offset - 2, offset) === '](') return match
        return `[#${id}](${url})`
      },
    )
    .replace(
      /(?:<)?(https:\/\/github\.com\/[^/]+\/[^/]+\/commit\/([a-f0-9]{7})[a-f0-9]*)(?:>)?/g,
      (match, url: string, hash: string, offset: number, str: string) => {
        if (str.substring(offset - 2, offset) === '](') return match
        return `[${hash}](${url})`
      },
    )
}

function resolveUpdateLabel(
  state: HostUpdateState | null,
  fallbackVersion: string,
  m: Messages,
): string {
  if (!state || state.status === 'idle' || state.status === 'checking') {
    return m.about_currentVersion({
      version: formatVersionBadge(state?.currentVersion || fallbackVersion, m) || '—',
    })
  }
  switch (state.status) {
    case 'up-to-date':
      return m.about_upToDate()
    case 'installing':
      return m.about_applyingUpdate()
    case 'downloaded':
      return m.about_readyToRestart()
    case 'downloading':
      return m.about_updatingVersion({ version: state.latestVersion || '—' })
    case 'error':
      return m.about_desktopUpdateFailed()
    case 'unavailable':
      return m.about_desktopUpdatesUnavailable()
  }
}

function resolveUpdateDescription(state: HostUpdateState | null, m: Messages): string {
  if (!state || state.status === 'idle') return m.about_desktopCheckHint()
  switch (state.status) {
    case 'checking':
      return m.about_checking()
    case 'up-to-date':
      return ''
    case 'installing':
      return m.about_installingUpdate()
    case 'downloading':
      return state.progress == null
        ? m.about_preparingUpdate()
        : m.about_downloadingUpdate({ progress: String(state.progress) })
    case 'downloaded':
      return state.autoUpdate
        ? m.about_desktopUpdateDownloadedDesc()
        : m.about_updateReadyPaused()
    case 'error':
      return ''
    case 'unavailable':
      return m.about_desktopUpdatesUnavailableDesc()
  }
}

function resolveUpdateActionLabel(state: HostUpdateState | null, m: Messages): string {
  switch (state?.status) {
    case 'checking':
      return m.about_checking()
    case 'installing':
      return m.about_installingUpdate()
    case 'downloading':
      return state.progress == null
        ? m.about_preparingUpdate()
        : m.about_downloadingUpdate({ progress: String(state.progress) })
    case 'downloaded':
      return m.about_restartToUpdate()
    case 'error':
      return m.about_retryUpdate()
    default:
      return m.about_checkForUpdates()
  }
}

export interface AboutCardProps {
  readonly identityCardRef?: Ref<HTMLDivElement>
  readonly identityCardTargetProps?: UiTargetAttributes
}

async function runSetDesktopAutoUpdate(params: {
  readonly bridge: HostUpdateBridge
  readonly enabled: boolean
  readonly onFinally: () => void
}) {
  try {
    const next = await params.bridge.setAutoUpdate(params.enabled)
    applyDesktopUpdateState(next)
  } catch (error) {
    toastApiError(error, getMessages().about_checkFailed())
  } finally {
    params.onFinally()
  }
}

async function runDesktopUpdateCheckOrInstall(params: {
  readonly bridge: HostUpdateBridge
  readonly installReady: boolean
  readonly onFinally: () => void
}) {
  try {
    const next = params.installReady
      ? await params.bridge.install()
      : await params.bridge.check()
    applyDesktopUpdateState(next)
    if (next.status === 'error') {
      toast.error(getMessages().about_desktopUpdateFailed())
    }
  } catch (error) {
    toastApiError(error, getMessages().about_checkFailed())
  } finally {
    params.onFinally()
  }
}

function formatServerConnectionError(
  code: HostServerConnectionErrorCode,
  status: number | undefined,
  m: Messages,
): string {
  switch (code) {
    case 'http-error':
      return status
        ? m.desktopConnection_errors_http({ status: String(status) })
        : m.desktopConnection_errors_unreachable()
    case 'required':
      return m.desktopConnection_errors_required()
    case 'invalid-url':
      return m.desktopConnection_errors_invalid_url()
    case 'unsupported-protocol':
      return m.desktopConnection_errors_unsupported_protocol()
    case 'timeout':
      return m.desktopConnection_errors_timeout()
    case 'invalid-response':
      return m.desktopConnection_errors_invalid_response()
    case 'unreachable':
      return m.desktopConnection_errors_unreachable()
  }
}

async function runConnectDesktopServer(params: {
  readonly bridge: HostServerConnectionBridge
  readonly url: string
  readonly onConnected: () => void
  readonly navigateToLogin: () => Promise<void>
  readonly onFinally: () => void
}) {
  const m = getMessages()
  try {
    const result = await params.bridge.connect(params.url)
    if (!result.ok) {
      toast.error(m.desktopConnection_failed(), {
        description: formatServerConnectionError(result.error, result.status, m),
      })
      return
    }

    setupApiClient()
    if (result.changed) {
      await notifyAuthSessionCleared('logout')
      await invalidateAccessSessionCache()
      params.onConnected()
      markAppEntryAnimation()
      await params.navigateToLogin()
      return
    }

    await invalidateAccessSessionCache({ refresh: true })
    params.onConnected()
    toast.success(m.common_toast_success())
  } catch (error) {
    toastApiError(error, m.common_requestFailed())
  } finally {
    params.onFinally()
  }
}

export function AboutCard({
  identityCardRef,
  identityCardTargetProps,
}: AboutCardProps = {}) {
  const m = useMessages()
  const router = useRouter()
  const native = useNativePanel()
  const isMobile = useIsMobileViewport()
  const host = getBrowserHost()
  const runtimeConfig = host.getRuntimeConfig()
  const capabilitiesQuery = useServerCapabilitiesQuery()
  const release = useWebReleaseQuery()
  const {
    bridge: desktopUpdatesBridge,
    state: desktopUpdate,
    info: desktopUpdateInfo,
  } = useDesktopUpdates()
  const serverConnectionBridge =
    host.kind === 'desktop' && !runtimeConfig.capabilities.managedServer
      ? host.serverConnection
      : undefined

  const hashRequestsUpdates = useRouterState({
    select: (state) => {
      const parsed = parseSettingsHash(state.location.hash, state.location.searchStr)
      return parsed?.section === 'about' && parsed.subpath[0] === 'updates'
    },
  })

  const [updatesOpen, setUpdatesOpen] = useState(false)
  const [notesOpen, setNotesOpen] = useState(false)
  function handleOpenLink(href: string) {
    void host.openExternal(href).catch(() => {})
  }

  const webUpdates = host.kind === 'browser' && (
    <SettingsSection>
      <SettingsRow first label={m.about_updatesSection()} description={release.isError ? m.about_checkFailed() : release.data?.available
        ? m.about_newVersionAvailable({ version: release.data.version })
        : release.data ? m.about_upToDate() : m.about_checkHint()}>
        <Button variant="secondary" size="sm" disabled={release.isFetching} onClick={() => void release.refetch()}>
          {release.isFetching ? m.about_checking() : m.about_checkForUpdates()}
        </Button>
      </SettingsRow>
      {release.data?.available && <SettingsRow>
        <Button variant="ghost" onClick={() => setNotesOpen(true)}>{m.about_releaseNotes()}</Button>
        <Button onClick={() => handleOpenLink(latestReleaseUrl)}>{m.about_github()}</Button>
      </SettingsRow>}
    </SettingsSection>
  )
  const [updateActionPending, setUpdateActionPending] = useState(false)
  const [autoUpdatePending, setAutoUpdatePending] = useState(false)

  const [serverDialogOpen, setServerDialogOpen] = useState(false)
  const [serverUrlDraft, setServerUrlDraft] = useState('')
  const [serverSaving, setServerSaving] = useState(false)

  const isUpdatesOpen = updatesOpen || hashRequestsUpdates

  function handleUpdatesOpenChange(open: boolean) {
    setUpdatesOpen(open)
    if (!open && hashRequestsUpdates) {
      switchSettingsSection(router, 'about', undefined, { replace: true })
    }
  }

  const displayVersion =
    desktopUpdate?.currentVersion
    || desktopUpdateInfo?.version
    || capabilitiesQuery.data?.serverVersion
    || '1.5.0'
  const versionBadge = formatVersionBadge(displayVersion, m)
  const rawCommitHash = capabilitiesQuery.data?.commitHash?.trim() ?? ''
  const commitHash = rawCommitHash.toLowerCase() === 'unknown' ? '' : rawCommitHash

  const resourceLinks = [
    {
      label: m.about_github(),
      href: `https://github.com/${GITHUB_REPO}`,
      icon: ExternalLink,
    },
    {
      label: m.about_docs(),
      href: 'https://docs.memoh.ai',
      icon: BookOpen,
    },
    {
      label: m.about_feedback(),
      href: `https://github.com/${GITHUB_REPO}/issues`,
      icon: MessageSquare,
    },
  ]

  async function handleAutoUpdateToggle(enabled: boolean) {
    if (!desktopUpdatesBridge || autoUpdatePending || desktopUpdate?.status === 'unavailable') return
    setAutoUpdatePending(true)
    await runSetDesktopAutoUpdate({
      bridge: desktopUpdatesBridge,
      enabled,
      onFinally: () => setAutoUpdatePending(false),
    })
  }

  async function handleRunDesktopUpdateAction() {
    if (!desktopUpdatesBridge || updateActionPending) return
    setUpdateActionPending(true)
    await runDesktopUpdateCheckOrInstall({
      bridge: desktopUpdatesBridge,
      installReady: desktopUpdate?.status === 'downloaded',
      onFinally: () => setUpdateActionPending(false),
    })
  }

  async function handleOpenServerDialog() {
    setServerDialogOpen(true)
    if (!serverConnectionBridge) return
    try {
      const status = await serverConnectionBridge.getStatus()
      setServerUrlDraft(status.baseUrl || '')
    } catch {
      // Keep current draft if status fails
    }
  }

  async function handleConnectServer() {
    if (!serverConnectionBridge || !serverUrlDraft.trim() || serverSaving) return
    setServerSaving(true)
    await runConnectDesktopServer({
      bridge: serverConnectionBridge,
      url: serverUrlDraft.trim(),
      onConnected: () => setServerDialogOpen(false),
      navigateToLogin: async () => {
        replaceWindowLocation('/')
      },
      onFinally: () => setServerSaving(false),
    })
  }

  const autoUpdate = desktopUpdate?.autoUpdate ?? true
  const updateActionLoading =
    updateActionPending
    || desktopUpdate?.status === 'checking'
    || desktopUpdate?.status === 'downloading'
    || desktopUpdate?.status === 'installing'

  if (native) {
    return (
      <NativePanel
        name="about"
        groups={[
          settings.group(undefined,
            settings.info('Memoh', m.about_tagline(), { value: versionBadge, target: 'settings.about' }),
            settings.info(m.about_description()),
            settings.info(m.about_currentVersion({ version: versionBadge || '—' }), commitHash),
          ),
          settings.group(undefined, ...resourceLinks.map(link =>
            settings.action(link.href, link.label, () => handleOpenLink(link.href), { tone: 'link' }),
          )),
          settings.group(undefined, settings.info(m.about_license())),
        ]}
      />
    )
  }

  return (
    <section className="flex w-full flex-1 flex-col items-center">
      {isMobile ? (
        <div className="flex w-full flex-col gap-5 pb-4">
          <div
            ref={identityCardRef}
            {...identityCardTargetProps}
            className="flex flex-col items-center px-2 pt-3 pb-1 text-center"
          >
            <div className="flex size-16 items-center justify-center rounded-[18px] border border-card-border bg-surface shadow-xs">
              <img src="/logo.svg" alt="Memoh" className="size-10" />
            </div>
            <div className="mt-3.5 flex flex-wrap items-center justify-center gap-2">
              <h4 className="text-[19px] font-semibold tracking-tight text-ink">Memoh</h4>
              {versionBadge && (
                <Badge variant="surface" size="sm" className="font-mono">
                  {versionBadge}
                </Badge>
              )}
            </div>
            <p className="mt-1 text-[13.5px] leading-[19px] text-ink-3">{m.about_tagline()}</p>
            <p className="mt-2.5 max-w-[34ch] text-[13.5px] leading-[20px] text-ink-2">
              {m.about_description()}
            </p>
          </div>

          <SettingsSection cardClassName="rounded-[var(--phone-card-radius,16px)]">
            <SettingsRow
              first
              inset="left-4"
              label={m.about_currentVersion({ version: versionBadge || '—' })}
            >
              {commitHash && (
                <span className="font-mono text-[12.5px] text-ink-3">{commitHash}</span>
              )}
            </SettingsRow>
            {desktopUpdatesBridge && (
              <SettingsRow
                inset="left-[50px]"
                leading={
                  <span className="grid size-7 place-items-center text-ink-2">
                    <RefreshCw size={17} strokeWidth={1.75} aria-hidden="true" />
                  </span>
                }
                label={m.about_updatesSection()}
                description={
                  desktopUpdate && desktopUpdate.status !== 'idle'
                    ? resolveUpdateLabel(desktopUpdate, displayVersion, m)
                    : undefined
                }
                onClick={() => setUpdatesOpen(true)}
              >
                <ChevronRight
                  size={16}
                  strokeWidth={1.7}
                  className="shrink-0 text-ink-3"
                  aria-hidden="true"
                />
              </SettingsRow>
            )}
            {serverConnectionBridge && (
              <SettingsRow
                inset="left-[50px]"
                leading={
                  <span className="grid size-7 place-items-center text-ink-2">
                    <SlidersHorizontal size={17} strokeWidth={1.75} aria-hidden="true" />
                  </span>
                }
                label={m.about_serverConnection()}
                description={m.about_serverConnectionDescription()}
                onClick={() => void handleOpenServerDialog()}
              >
                <ChevronRight
                  size={16}
                  strokeWidth={1.7}
                  className="shrink-0 text-ink-3"
                  aria-hidden="true"
                />
              </SettingsRow>
            )}
          </SettingsSection>

          <SettingsSection cardClassName="rounded-[var(--phone-card-radius,16px)]">
            {resourceLinks.map((link, index) => {
              const Icon = link.icon
              return (
                <SettingsRow
                  key={link.href}
                  first={index === 0}
                  inset="left-[50px]"
                  leading={
                    <span className="grid size-7 place-items-center text-ink-2">
                      <Icon size={17} strokeWidth={1.75} aria-hidden="true" />
                    </span>
                  }
                  label={link.label}
                  onClick={() => handleOpenLink(link.href)}
                >
                  <ExternalLink
                    size={15}
                    strokeWidth={1.65}
                    className="shrink-0 text-ink-3"
                    aria-hidden="true"
                  />
                </SettingsRow>
              )
            })}
          </SettingsSection>

          {webUpdates}
          <SettingsSection cardClassName="rounded-[var(--phone-card-radius,16px)]">
            <SettingsRow first>
              <p className="text-[13px] leading-relaxed text-ink-3">{m.about_license()}</p>
            </SettingsRow>
          </SettingsSection>
        </div>
      ) : (
        <>
          <div className="mx-auto flex w-full max-w-[536px] flex-1 flex-col justify-center gap-3 pb-[4vh]">
            <SurfaceCard ref={identityCardRef} {...identityCardTargetProps}>
              <div className="flex items-center gap-4">
                <div className="flex size-14 shrink-0 items-center justify-center rounded-xl border border-line bg-page">
                  <img src="/logo.svg" alt="Memoh" className="size-9" />
                </div>
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h4 className="text-[16px] font-semibold text-ink">Memoh</h4>
                    {versionBadge && (
                      <Badge variant="surface" size="sm" className="font-mono">
                        {versionBadge}
                      </Badge>
                    )}
                  </div>
                  <p className="mt-0.5 text-[13px] leading-[18px] text-ink-3">{m.about_tagline()}</p>
                </div>
              </div>

              <p className="mt-3 text-[13px] leading-[19px] text-ink-2">{m.about_description()}</p>

              <div className="mt-4 flex flex-wrap gap-2">
                {resourceLinks.map((link) => {
                  const Icon = link.icon
                  return (
                    <Button
                      key={link.href}
                      type="button"
                      variant="secondary"
                      size="sm"
                      leadingIcon={<Icon size={14} strokeWidth={1.65} aria-hidden="true" />}
                      onClick={() => handleOpenLink(link.href)}
                    >
                      {link.label}
                    </Button>
                  )
                })}
              </div>
            </SurfaceCard>

            {webUpdates}
            {(desktopUpdatesBridge || serverConnectionBridge) && (
              <div className="space-y-2.5">
                {desktopUpdatesBridge && (
                  <ActionCard
                    title={m.about_updatesSection()}
                    icon={<RefreshCw size={16} strokeWidth={1.65} aria-hidden="true" />}
                    onClick={() => setUpdatesOpen(true)}
                  />
                )}
                {serverConnectionBridge && (
                  <ActionCard
                    title={m.about_serverConnection()}
                    description={m.about_serverConnectionDescription()}
                    icon={<SlidersHorizontal size={16} strokeWidth={1.65} aria-hidden="true" />}
                    onClick={() => void handleOpenServerDialog()}
                  />
                )}
              </div>
            )}
          </div>

          <div className="flex shrink-0 flex-col items-center gap-1 pt-4 pb-2 text-center text-[11.5px] text-ink-3">
            <p>{m.about_license()}</p>
            {commitHash && <p className="font-mono">{commitHash}</p>}
          </div>
        </>
      )}

      {desktopUpdatesBridge && (
        <>
          <Dialog open={isUpdatesOpen} onOpenChange={handleUpdatesOpenChange}>
            <DialogContent size="lg" showClose>
              <DialogHeader className="pr-8">
                <DialogTitle>{m.about_updatesSection()}</DialogTitle>
                <DialogDescription>
                  {m.about_currentVersion({ version: versionBadge || '—' })}
                </DialogDescription>
              </DialogHeader>
              <DialogBody>
                <SettingsSection bordered>
                  {desktopUpdate && desktopUpdate.status !== 'idle' && (
                    <SettingsRow
                      label={resolveUpdateLabel(desktopUpdate, displayVersion, m)}
                      description={resolveUpdateDescription(desktopUpdate, m) || undefined}
                    >
                      {desktopUpdate.releaseNotes && (
                        <Button
                          type="button"
                          variant="ghost"
                          size="xs"
                          onClick={() => setNotesOpen(true)}
                        >
                          {m.about_whatsChanged()}
                        </Button>
                      )}
                    </SettingsRow>
                  )}
                  <SettingsRow
                    label={m.about_autoUpdate()}
                    description={autoUpdate ? m.about_autoUpdateDescription() : m.about_autoUpdatePausedDescription()}
                  >
                    <Switch
                      checked={autoUpdate}
                      disabled={
                        !desktopUpdate
                        || autoUpdatePending
                        || desktopUpdate.status === 'installing'
                        || desktopUpdate.status === 'unavailable'
                      }
                      aria-label={m.about_autoUpdate()}
                      onCheckedChange={(checked) => void handleAutoUpdateToggle(checked)}
                    />
                  </SettingsRow>
                </SettingsSection>
              </DialogBody>
              {desktopUpdate?.status !== 'unavailable' && (
                <DialogFooter>
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    disabled={!desktopUpdate || updateActionLoading}
                    loading={updateActionLoading}
                    leadingIcon={
                      desktopUpdate?.status === 'downloaded' ? (
                        <RotateCcw size={13.5} strokeWidth={1.65} aria-hidden="true" />
                      ) : (
                        <RefreshCw size={13.5} strokeWidth={1.65} aria-hidden="true" />
                      )
                    }
                    onClick={() => void handleRunDesktopUpdateAction()}
                  >
                    {resolveUpdateActionLabel(desktopUpdate, m)}
                  </Button>
                </DialogFooter>
              )}
            </DialogContent>
          </Dialog>

          <Dialog open={notesOpen} onOpenChange={setNotesOpen}>
            <DialogContent size="xl" showClose>
              <DialogHeader className="pr-8">
                <DialogTitle>{m.about_releaseNotes()}</DialogTitle>
                {desktopUpdate?.latestVersion && (
                  <DialogDescription>
                    {m.about_newVersionTitle({ version: desktopUpdate.latestVersion })}
                  </DialogDescription>
                )}
              </DialogHeader>
              <DialogBody>
                {desktopUpdate?.releaseNotes && (
                  <MarkdownContent
                    content={cleanReleaseNotes(desktopUpdate.releaseNotes)}
                    dense
                  />
                )}
              </DialogBody>
            </DialogContent>
          </Dialog>
        </>
      )}

      {host.kind === 'browser' && release.data && (
        <Dialog open={notesOpen} onOpenChange={setNotesOpen}>
          <DialogContent size="xl" showClose>
            <DialogHeader><DialogTitle>{m.about_releaseNotes()}</DialogTitle></DialogHeader>
            <DialogBody><MarkdownContent content={cleanReleaseNotes(release.data.notes)} dense /></DialogBody>
          </DialogContent>
        </Dialog>
      )}
      {serverConnectionBridge && (
        <Dialog open={serverDialogOpen} onOpenChange={setServerDialogOpen}>
          <DialogContent size="md" showClose>
            <DialogHeader className="pr-8">
              <DialogTitle>{m.about_serverConnection()}</DialogTitle>
              <DialogDescription>{m.about_serverConnectionDescription()}</DialogDescription>
            </DialogHeader>
            <DialogBody>
              <FieldStack label={m.about_serverUrl()} htmlFor="about-server-url">
                <Input
                  id="about-server-url"
                  type="url"
                  value={serverUrlDraft}
                  placeholder="https://example.com"
                  onChange={(event) => setServerUrlDraft(event.target.value)}
                />
              </FieldStack>
            </DialogBody>
            <DialogFooter className="max-md:flex-col-reverse max-md:items-stretch max-md:gap-2">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                className="max-md:h-11 max-md:w-full"
                onClick={() => setServerDialogOpen(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="button"
                variant="primary"
                size="sm"
                className="max-md:h-11 max-md:w-full"
                loading={serverSaving}
                disabled={!serverUrlDraft.trim()}
                onClick={() => void handleConnectServer()}
              >
                {m.desktopConnection_connect()}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </section>
  )
}
