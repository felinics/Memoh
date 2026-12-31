import {
  ConnectTokenStatus,
  parseApiError,
  WorkspaceLifecycle,
  type GetConnectStatusResponse,
} from '@memoh/api-sdk'
import {
  Badge,
  Button,
  CalloutBanner,
  CodePanel,
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  Input,
  SegmentedControl,
  SegmentedItem,
  Select,
  Spinner,
} from '@memohai/ui'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, CircleAlert, Copy, Laptop } from 'lucide-react'
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import {
  isCurrentWorkspaceIdentity,
  isWorkspaceAccessLost,
  timestampToDate,
  validateOptionalWorkdir,
  validateOptionalWorkspaceName,
  workspaceCallOptions,
  workspaceConnectionState,
  workspaceKeys,
  type ConnectPlatform,
  type ConnectScope,
  type WorkspaceIdentity,
} from '@/data'
import { workspaceClient } from '@/data/v2'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { formatDateTime } from '@/shared/format/datetime'
import {
  CONNECT_STATUS_POLL_MS,
  useWorkspaceEnrollment,
  type EnrollmentIssueKind,
} from './useWorkspaceEnrollment'

export interface ConnectWorkspaceDialogProps {
  readonly open: boolean
  readonly identity: WorkspaceIdentity
  readonly canManageTenant?: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onRegistered: () => void
  readonly onAccessLost: () => void
}

export function ConnectWorkspaceDialog({
  open,
  onOpenChange,
  ...rest
}: ConnectWorkspaceDialogProps) {
  if (!open) return null
  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        <ConnectWorkspaceContent {...rest} />
      </DialogContent>
    </Dialog>
  )
}

function formatIssueError(kind: EnrollmentIssueKind | null, m: Messages): string | null {
  switch (kind) {
    case 'code_unavailable':
      return m.workspaces_connectCodeUnavailable()
    case 'copy_failed':
      return m.workspaces_connectCopyFailed()
    case 'clipboard_unavailable':
      return m.workspaces_connectClipboardUnavailable()
    case 'invalid_response':
      return m.workspaces_connectInvalidResponse()
    default:
      return null
  }
}

function ConnectWorkspaceContent({
  identity,
  canManageTenant = false,
  onRegistered,
  onAccessLost,
}: Omit<ConnectWorkspaceDialogProps, 'open' | 'onOpenChange'>) {
  const m = useMessages()
  const { locale } = useLocale()

  const [workspaceName, setWorkspaceName] = useState('')
  const [workdir, setWorkdir] = useState('')
  const [ownerScope, setOwnerScope] = useState<ConnectScope>('user')
  const [platform, setPlatform] = useState<ConnectPlatform>('posix')
  const [manualOpen, setManualOpen] = useState(false)

  const formatError = useCallback(
    (error: unknown) => formatLocalizedApiError(error, m.common_requestFailed(), { m }).message,
    [m],
  )

  const effectiveScope: ConnectScope = canManageTenant && ownerScope === 'tenant' ? 'tenant' : 'user'
  const nameCheck = validateOptionalWorkspaceName(workspaceName)
  const workdirCheck = validateOptionalWorkdir(workdir)

  const enrollment = useWorkspaceEnrollment({
    identity,
    canManageTenant,
    formatError,
    onRegistered,
    onAccessLost,
  })
  const {
    issued,
    status,
    currentStatus,
    secretAvailable,
    copiedKind,
    generating,
    copying,
    errorText,
    issueError,
    invalidateAll,
    generateCode,
    copyEnrollment,
  } = enrollment

  const canGenerate = !generating && !copying && !nameCheck.invalid && !workdirCheck.invalid

  if (status?.status === ConnectTokenStatus.REDEEMED) {
    return (
      <ConnectionResultView
        identity={identity}
        registration={status}
        onAccessLost={onAccessLost}
        onRegistered={onRegistered}
      />
    )
  }

  const expired = currentStatus === ConnectTokenStatus.EXPIRED
  const canShowIssued = Boolean(issued && (canManageTenant || issued.ownerScope !== 'tenant'))
  const activePlatform: ConnectPlatform =
    platform === 'powershell' && issued?.powershell ? 'powershell' : 'posix'
  const selectedPlatformCommand =
    activePlatform === 'powershell'
      ? (issued?.powershell?.command ?? null)
      : (issued?.posix.command ?? null)
  const supportsOneCopy = activePlatform === 'posix' && Boolean(issued?.posix.supportsSetupPipe)
  const issueErrorMessage = formatIssueError(issueError, m)
  const displayError = errorText ?? issueErrorMessage
  const showManualDetails = !supportsOneCopy || manualOpen
  const expiresAtFormatted = issued
    ? formatDateTime(timestampToDate(issued.expiresAt), { locale })
    : ''

  return (
    <>
      <DialogHeader>
        <DialogTitle>{m.workspaces_connectTitle()}</DialogTitle>
        <DialogDescription>{m.workspaces_connectDescription()}</DialogDescription>
      </DialogHeader>
      <DialogBody className="flex flex-col gap-5" data-sentry-block="">
        <form
          className="flex flex-col gap-3.5"
          onSubmit={(event) => {
            event.preventDefault()
            setManualOpen(false)
            void generateCode(workspaceName, workdir, effectiveScope)
          }}
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <FieldStack
              label={m.workspaces_connectNameLabel()}
              htmlFor="workspace-connect-name"
              error={Boolean(workspaceName) && nameCheck.invalid ? m.workspaces_connectNameInvalid() : undefined}
            >
              <Input
                id="workspace-connect-name"
                placeholder={m.workspaces_connectNamePlaceholder()}
                autoComplete="off"
                disabled={generating || copying}
                invalid={Boolean(workspaceName) && nameCheck.invalid}
                value={workspaceName}
                onChange={(event) => {
                  if (issued || errorText || issueError) invalidateAll()
                  setWorkspaceName(event.target.value)
                }}
              />
            </FieldStack>

            <FieldStack
              label={m.workspaces_connectWorkdirLabel()}
              htmlFor="workspace-connect-workdir"
              error={Boolean(workdir) && workdirCheck.invalid ? m.workspaces_connectWorkdirInvalid() : undefined}
            >
              <Input
                id="workspace-connect-workdir"
                className="font-mono text-[13px]"
                placeholder={m.workspaces_connectWorkdirPlaceholder()}
                autoComplete="off"
                spellCheck={false}
                disabled={generating || copying}
                invalid={Boolean(workdir) && workdirCheck.invalid}
                value={workdir}
                onChange={(event) => {
                  if (issued || errorText || issueError) invalidateAll()
                  setWorkdir(event.target.value)
                }}
              />
            </FieldStack>
          </div>

          <FieldStack
            label={m.workspaces_connectScopeLabel()}
            htmlFor="workspace-connect-scope"
            help={
              effectiveScope === 'tenant'
                ? m.workspaces_connectScopeTenantHint()
                : m.workspaces_connectScopeUserHint()
            }
          >
            {canManageTenant ? (
              <Select
                id="workspace-connect-scope"
                variant="field"
                label={m.workspaces_connectScopeLabel()}
                disabled={generating || copying}
                value={effectiveScope}
                onValueChange={(next: ConnectScope) => {
                  invalidateAll()
                  setOwnerScope(next)
                }}
                options={[
                  { value: 'user', label: m.workspaces_connectScopeUserOption() },
                  { value: 'tenant', label: m.workspaces_connectScopeTenantOption() },
                ]}
              />
            ) : (
              <div className="flex items-center gap-2 pt-1">
                <Badge variant="surface" size="sm">
                  {m.workspaces_connectScopeUserOption()}
                </Badge>
              </div>
            )}
          </FieldStack>

          <div className="flex justify-end">
            <Button type="submit" size="sm" variant="primary" loading={generating} disabled={!canGenerate}>
              {issued ? m.workspaces_connectRegenerate() : m.workspaces_connectGenerate()}
            </Button>
          </div>
        </form>

        {canShowIssued && issued && (
          <section className="flex flex-col gap-3.5 border-t border-line pt-4" data-sentry-block="">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <Badge variant={expired ? 'neutral' : 'warning'} size="sm">
                {expired ? m.workspaces_connectStatusExpired() : m.workspaces_connectStatusWaiting()}
              </Badge>
              {issued.powershell && (
                <SegmentedControl label={m.workspaces_connectTitle()} size="sm">
                  <SegmentedItem
                    active={activePlatform === 'posix'}
                    disabled={copying}
                    onClick={() => setPlatform('posix')}
                  >
                    {m.workspaces_platformPosix()}
                  </SegmentedItem>
                  <SegmentedItem
                    active={activePlatform === 'powershell'}
                    disabled={copying}
                    onClick={() => setPlatform('powershell')}
                  >
                    {m.workspaces_platformPowerShell()}
                  </SegmentedItem>
                </SegmentedControl>
              )}
            </div>

            {supportsOneCopy ? (
              <div className="flex flex-col gap-3">
                <CalloutBanner
                  tone="warning"
                  description={m.workspaces_connectPrivateWarning()}
                />
                <div className="flex flex-wrap items-center gap-2">
                  <Button
                    type="button"
                    size="sm"
                    variant="primary"
                    loading={copying}
                    disabled={!secretAvailable || expired || copying}
                    leadingIcon={
                      copiedKind === 'setup-command' ? (
                        <Check size={14} strokeWidth={1.85} aria-hidden="true" />
                      ) : (
                        <Copy size={14} strokeWidth={1.75} aria-hidden="true" />
                      )
                    }
                    onClick={() => void copyEnrollment('setup-command', 'posix')}
                  >
                    {copiedKind === 'setup-command'
                      ? m.common_copied()
                      : m.workspaces_connectCopyWithCode()}
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    aria-expanded={manualOpen}
                    onClick={() => setManualOpen((prev) => !prev)}
                  >
                    {m.workspaces_connectManualSetup()}
                  </Button>
                </div>
                {copiedKind !== null && !expired && (
                  <p className="text-[12.5px] leading-relaxed text-ink-2">
                    {m.workspaces_connectCodeCopiedHint()}
                  </p>
                )}
              </div>
            ) : (
              <CalloutBanner
                tone="info"
                description={m.workspaces_connectWindowsManualRequired()}
              />
            )}

            {showManualDetails && selectedPlatformCommand && (
              <div className="flex flex-col gap-3.5 border-t border-line pt-3.5">
                <div className="flex flex-col gap-1.5">
                  <h4 className="text-[13px] font-medium text-ink">
                    {m.workspaces_connectStep1Title()}
                  </h4>
                  <p className="text-[12px] leading-relaxed text-ink-3">
                    {m.workspaces_connectStep1Hint()}
                  </p>
                  <CodePanel
                    code={selectedPlatformCommand}
                    copyLabel={m.workspaces_connectCopyCommand()}
                    copiedLabel={m.common_copied()}
                  />
                </div>

                <div className="flex flex-col gap-2 border-t border-line pt-3">
                  <h4 className="text-[13px] font-medium text-ink">
                    {m.workspaces_connectStep2Title()}
                  </h4>
                  <p className="text-[12px] leading-relaxed text-ink-3">
                    {m.workspaces_connectStep2Hint()}
                  </p>
                  <div className="flex flex-wrap items-center gap-2">
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      loading={copying}
                      disabled={!secretAvailable || expired || copying}
                      leadingIcon={
                        copiedKind === 'code-only' ? (
                          <Check size={14} strokeWidth={1.85} aria-hidden="true" />
                        ) : (
                          <Copy size={14} strokeWidth={1.75} aria-hidden="true" />
                        )
                      }
                      onClick={() => void copyEnrollment('code-only', activePlatform)}
                    >
                      {copiedKind === 'code-only'
                        ? m.common_copied()
                        : m.workspaces_connectCopyCode()}
                    </Button>
                  </div>
                  {!supportsOneCopy && copiedKind === 'code-only' && !expired && (
                    <p className="text-[12.5px] leading-relaxed text-ink-2">
                      {m.workspaces_connectCodeCopiedHint()}
                    </p>
                  )}
                </div>
              </div>
            )}

            <div className="flex flex-col gap-1 text-[12px] leading-relaxed text-ink-3">
              <p>{m.workspaces_connectCommandHint({ expiresAt: expiresAtFormatted })}</p>
              <p>{m.workspaces_connectRegenerateHint()}</p>
            </div>
          </section>
        )}

        {displayError && (
          <p role="alert" className="text-[12.5px] text-danger">
            {displayError}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <DialogClose render={<Button variant="ghost" />} disabled={generating || copying}>
          {m.common_close()}
        </DialogClose>
      </DialogFooter>
    </>
  )
}

function ConnectionResultView({
  identity,
  registration,
  onAccessLost,
  onRegistered,
}: Pick<ConnectWorkspaceDialogProps, 'identity' | 'onAccessLost' | 'onRegistered'> & {
  readonly registration: GetConnectStatusResponse
}) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const closeRef = useRef<HTMLButtonElement>(null)
  const { workspaceId, enrollmentId } = registration

  const query = useQuery({
    queryKey: workspaceKeys.connection(identity.tenantId, identity.userId, enrollmentId, workspaceId),
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      if (!isCurrentWorkspaceIdentity(identity, queryClient)) return null
      const { workspace } = await workspaceClient.getWorkspace(
        { workspaceId },
        workspaceCallOptions(identity, signal),
      )
      if (
        signal.aborted
        || !isCurrentWorkspaceIdentity(identity, queryClient)
        || workspace?.id !== workspaceId
        || workspace.lifecycle !== WorkspaceLifecycle.REGISTERED
      ) {
        return null
      }
      return workspaceConnectionState(workspace) === 'online' ? 'online' : 'waiting'
    },
    refetchInterval: ({ state }) => {
      if (state.data !== 'waiting' || state.error) return false
      return state.dataUpdateCount < 15 ? CONNECT_STATUS_POLL_MS : 10_000
    },
  })

  const online = query.isSuccess && query.data === 'online'
  const lost = query.data === null || (query.isError && isWorkspaceAccessLost(parseApiError(query.error)))

  const notifyState = useEffectEvent(() => {
    if (!isCurrentWorkspaceIdentity(identity, queryClient)) return
    if (lost) onAccessLost()
    else onRegistered()
  })

  useEffect(() => {
    if (lost || online) notifyState()
  }, [lost, online])

  useLayoutEffect(() => {
    if (!query.isError && document.activeElement === document.body) {
      closeRef.current?.focus({ preventScroll: true })
    }
  }, [query.isError])

  if (lost || !isCurrentWorkspaceIdentity(identity, queryClient)) return null

  const errorMessage = query.isError
    ? formatLocalizedApiError(query.error, m.common_requestFailed(), { m }).message
    : null

  return (
    <>
      <DialogBody className="mt-0 flex flex-col items-center pt-4 text-center" data-sentry-block="">
        <div aria-hidden="true" className="relative flex size-20 shrink-0 items-center justify-center rounded-full bg-surface">
          <Laptop size={36} strokeWidth={1.35} className="text-ink-2" />
          <span className="absolute right-0 bottom-0 grid size-7 place-items-center rounded-full bg-dialog ring-2 ring-dialog">
            {online ? (
              <Check size={16} strokeWidth={2.5} className="size-full rounded-full bg-status-ok p-1 text-dialog" />
            ) : query.isError ? (
              <CircleAlert size={20} className="text-danger" />
            ) : (
              <Spinner size="sm" />
            )}
          </span>
        </div>
        <DialogTitle className="mt-3 text-[18px] font-semibold tracking-tight">
          <output>
            {online
              ? m.workspaces_connectSuccess()
              : query.isError
                ? m.workspaces_statusUnknown()
                : m.workspaces_connectConnecting()}
          </output>
        </DialogTitle>
        <DialogDescription className="mt-1 max-w-full text-[13.5px] break-words">
          <bdi>{registration.workspaceName}</bdi>
        </DialogDescription>
        {errorMessage && (
          <p role="alert" className="mt-3 text-[13px] text-danger">
            {errorMessage}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <DialogClose
          ref={closeRef}
          render={<Button className="flex-1" variant={online ? 'primary' : 'secondary'} />}
        >
          {online ? m.workspaces_connectDone() : m.common_close()}
        </DialogClose>
        {query.isError && (
          <Button
            variant="primary"
            className="flex-1"
            onClick={() => void query.refetch()}
            loading={query.isFetching}
          >
            {m.common_retry()}
          </Button>
        )}
      </DialogFooter>
    </>
  )
}
