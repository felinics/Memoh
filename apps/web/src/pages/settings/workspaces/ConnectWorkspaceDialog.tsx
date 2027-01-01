import {
  PortalEnrollmentDecision as Decision,
  PortalEnrollmentState as State,
  PortalSessionMode,
  WorkspaceOwnerScope,
  type PortalEnrollmentProjection,
} from '@memoh/api-sdk'
import {
  Badge, Button, CalloutBanner, CodePanel, Dialog, DialogBody, DialogClose, DialogContent,
  DialogDescription, DialogFooter, DialogHeader, DialogTitle, FieldStack, Input, SegmentedControl,
  SegmentedItem, Select, Spinner, StatusDot,
} from '@memohai/ui'
import { Check, Copy } from 'lucide-react'
import { useEffect, useState } from 'react'
import {
  parseTimestampMs, timestampToDate, validateOptionalWorkdir, validateOptionalWorkspaceName,
  type ConnectPlatform, type ConnectScope,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatDateTime } from '@/shared/format/datetime'
import type { EnrollmentIssueKind, useWorkspaceEnrollment } from './useWorkspaceEnrollment'

type Enrollment = ReturnType<typeof useWorkspaceEnrollment>

interface Props {
  open: boolean
  canManageTenant: boolean
  enrollment: Enrollment
  liveStatus?: 'online' | 'offline' | 'unknown'
  onOpenChange: (open: boolean) => void
}

function issueMessage(kind: EnrollmentIssueKind, m: Messages) {
  switch (kind) {
    case 'code_unavailable': return m.workspaces_connectCodeUnavailable()
    case 'copy_failed': return m.workspaces_connectCopyFailed()
    case 'clipboard_unavailable': return m.workspaces_connectClipboardUnavailable()
    case 'invalid_response': return m.workspaces_connectInvalidResponse()
    case 'maintenance': return m.workspaces_portalApprovalMaintenance()
    case 'checking': return m.workspaces_portalApprovalChecking()
    case 'conflict': return m.workspaces_portalApprovalConflict()
    case 'failed': return m.common_requestFailed()
  }
}

function Countdown({ until, approval = false }: { until: number; approval?: boolean }) {
  const m = useMessages()
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [])
  const seconds = Math.max(0, Math.ceil((until - now) / 1000))
  const time = `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
  return (
    <span className="tabular-nums">
      {approval ? m.workspaces_portalApprovalTime({ time }) : m.workspaces_portalApprovalExchange({ time })}
    </span>
  )
}

function ApprovalCard({ projection: p }: { projection: PortalEnrollmentProjection }) {
  const m = useMessages()
  const shared = p.ownerScope === WorkspaceOwnerScope.TENANT
  const rows = [
    [m.workspaces_portalApprovalDevice(), p.deviceName],
    [m.workspaces_portalApprovalHost(), p.hostname],
    [m.workspaces_portalApprovalPlatform(), `${p.platform} / ${p.arch} / ${p.clientVersion}`],
    [m.workspaces_portalApprovalDirectory(), p.workdir],
    [m.workspaces_portalApprovalWorkspace(), p.workspaceDisplayName],
    [m.workspaces_connectScopeLabel(), shared ? m.workspaces_connectScopeTenantOption() : m.workspaces_connectScopeUserOption()],
    [m.workspaces_portalApprovalActor(), p.initiatorDisplay],
    [m.workspaces_portalApprovalTeam(), p.tenantName],
    [m.workspaces_portalApprovalTeamId(), p.tenantId],
    [m.workspaces_portalApprovalSession(), p.sessionMode === PortalSessionMode.REUSE_SESSION
      ? m.workspaces_portalApprovalReuse() : m.workspaces_portalApprovalNew()],
    [m.workspaces_portalApprovalMigration(), p.expectedOldWorkspaceId || m.workspaces_portalApprovalNone()],
  ]
  return (
    <section data-sentry-block="" className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <bdi className="rounded-lg bg-surface px-3 py-2 font-mono text-xl font-semibold tracking-widest">
          {p.verificationFingerprint}
        </bdi>
        <Countdown approval until={parseTimestampMs(p.approvalExpiresAt) ?? 0} />
      </div>
      <p className="text-[13px] text-ink-2">{m.workspaces_portalApprovalCompare()}</p>
      <dl className="flex flex-col gap-2 text-[13px]">
        {rows.map(([label, value]) => (
          <div className="grid grid-cols-[36%_minmax(0,1fr)] gap-2" key={label}>
            <dt className="text-ink-3">{label}</dt>
            <dd className="whitespace-pre-wrap [overflow-wrap:anywhere]"><bdi>{value}</bdi></dd>
          </div>
        ))}
      </dl>
      <CalloutBanner tone="warning" description={m.workspaces_portalApprovalWarning()} />
      {shared && <CalloutBanner tone="warning" description={m.workspaces_portalApprovalShared()} />}
    </section>
  )
}

function SetupCommands({ enrollment: e }: { enrollment: Enrollment }) {
  const m = useMessages()
  const { locale } = useLocale()
  const [platform, setPlatform] = useState<ConnectPlatform>('posix')
  const [manual, setManual] = useState(false)
  const { issued, copyEligible, copiedKind, busy } = e
  if (!issued) return null
  const command = issued[platform]
  const expiresAt = formatDateTime(timestampToDate(issued.expiresAt), { locale })
  return (
    <section className="flex min-w-0 flex-col gap-3 border-t border-line pt-3" data-sentry-block="">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Badge variant="warning" size="sm">{m.workspaces_connectStatusWaiting()}</Badge>
        <Countdown until={issued.expiresAtMs} />
      </div>
      <SegmentedControl label={m.workspaces_connectTitle()} size="sm">
        <SegmentedItem active={platform === 'posix'} disabled={!!busy} onClick={() => setPlatform('posix')}>
          {m.workspaces_platformPosix()}
        </SegmentedItem>
        <SegmentedItem active={platform === 'powershell'} disabled={!!busy} onClick={() => setPlatform('powershell')}>
          {m.workspaces_platformPowerShell()}
        </SegmentedItem>
      </SegmentedControl>
      {command.supportsSetupPipe ? (
        <>
          <CalloutBanner tone="warning" description={m.workspaces_connectPrivateWarning()} />
          <div className="flex flex-wrap gap-2">
            <Button size="sm" variant="primary" disabled={!copyEligible || !!busy}
              leadingIcon={copiedKind === 'setup-command' ? <Check size={14} /> : <Copy size={14} />}
              onClick={() => void e.copyEnrollment('setup-command', platform)}>
              {copiedKind === 'setup-command' ? m.common_copied() : m.workspaces_connectCopyWithCode()}
            </Button>
            <Button size="sm" variant="ghost" aria-expanded={manual} onClick={() => setManual(!manual)}>
              {m.workspaces_connectManualSetup()}
            </Button>
          </div>
        </>
      ) : <CalloutBanner tone="warning" description={m.workspaces_connectWindowsManualRequired()} />}
      {(!command.supportsSetupPipe || manual) && (
        <>
          <h4>{m.workspaces_connectStep1Title()}</h4>
          <p>{m.workspaces_connectStep1Hint()}</p>
          <CodePanel code={command.command} copyLabel={m.workspaces_connectCopyCommand()} copiedLabel={m.common_copied()} />
          <h4>{m.workspaces_connectStep2Title()}</h4>
          <p>{m.workspaces_connectStep2Hint()}</p>
          <Button size="sm" variant="secondary" disabled={!copyEligible || !!busy}
            onClick={() => void e.copyEnrollment('code-only', platform)}>
            {copiedKind === 'code-only' ? m.common_copied() : m.workspaces_connectCopyCode()}
          </Button>
        </>
      )}
      {copiedKind && <p>{m.workspaces_connectCodeCopiedHint()}</p>}
      <p className="text-[12px] text-ink-3">{m.workspaces_connectCommandHint({ expiresAt })}</p>
      <p className="text-[12px] text-ink-3">{m.workspaces_connectRegenerateHint()}</p>
    </section>
  )
}

function Setup({ enrollment: e, canManageTenant }: Pick<Props, 'canManageTenant' | 'enrollment'>) {
  const m = useMessages()
  const [name, setName] = useState('')
  const [workdir, setWorkdir] = useState('')
  const restored = e.currentStatus === State.ISSUED && !e.issued
  const recoveredScope = e.ownerScope === WorkspaceOwnerScope.TENANT ? 'tenant' : 'user'
  const [ownerScope, setOwnerScope] = useState<ConnectScope>(recoveredScope)
  const [confirmed, setConfirmed] = useState<ConnectScope | null>(null)
  const scope = canManageTenant ? ownerScope : 'user'
  const labelFor = (value: ConnectScope) => value === 'tenant'
    ? m.workspaces_connectScopeTenantOption() : m.workspaces_connectScopeUserOption()
  const invalidName = validateOptionalWorkspaceName(name).invalid
  const invalidDir = validateOptionalWorkdir(workdir).invalid
  const locked = !!e.busy || !!e.issued
  const canGenerate = !e.busy && !invalidDir && !invalidName && e.issueError !== 'checking' && (!restored || confirmed === scope)
  const terminal = {
    [State.DENIED]: m.workspaces_portalApprovalDenied(),
    [State.CANCELED]: m.workspaces_portalApprovalCanceled(),
    [State.EXPIRED]: m.workspaces_connectStatusExpired(),
    [State.CONFIRM_EXPIRED]: m.workspaces_portalApprovalConfirmExpired(),
  } as Partial<Record<State, string>>
  const result = terminal[e.currentStatus]
  return (
    <>
      {result && <output>{result}</output>}
      <form className="flex flex-col gap-3" onSubmit={(event) => {
        event.preventDefault()
        if (canGenerate) void e.generateCode(name, workdir, scope)
      }}>
        {restored && (
          <CalloutBanner tone="info" description={
            <span className="flex flex-col items-start gap-2">
              {m.workspaces_portalApprovalRestoreIssued()}
              <strong>{m.workspaces_connectScopeLabel()}: {labelFor(recoveredScope)}</strong>
            </span>
          } />
        )}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <FieldStack label={m.workspaces_connectNameLabel()} htmlFor="workspace-connect-name"
            error={invalidName ? m.workspaces_connectNameInvalid() : undefined}>
            <Input id="workspace-connect-name" placeholder={m.workspaces_connectNamePlaceholder()}
              autoComplete="off" disabled={locked} invalid={invalidName} value={name}
              onChange={(event) => setName(event.target.value)} />
          </FieldStack>
          <FieldStack label={m.workspaces_connectWorkdirLabel()} htmlFor="workspace-connect-workdir"
            error={invalidDir ? m.workspaces_connectWorkdirInvalid() : undefined}>
            <Input id="workspace-connect-workdir" placeholder={m.workspaces_connectWorkdirPlaceholder()}
              autoComplete="off" spellCheck={false} disabled={locked} invalid={invalidDir}
              value={workdir} onChange={(event) => setWorkdir(event.target.value)} />
          </FieldStack>
        </div>
        <FieldStack label={m.workspaces_connectScopeLabel()} htmlFor="workspace-connect-scope"
          help={scope === 'tenant' ? m.workspaces_connectScopeTenantHint() : m.workspaces_connectScopeUserHint()}>
          {canManageTenant ? (
            <Select id="workspace-connect-scope" variant="field" label={m.workspaces_connectScopeLabel()}
              disabled={locked} value={scope} onValueChange={(value: ConnectScope) => {
                setOwnerScope(value)
                setConfirmed(null)
              }}
              options={[
                { value: 'user', label: m.workspaces_connectScopeUserOption() },
                { value: 'tenant', label: m.workspaces_connectScopeTenantOption() },
              ]} />
          ) : <Badge variant="surface" size="sm">{labelFor(scope)}</Badge>}
        </FieldStack>
        {restored && (
          <label className="flex items-center gap-2">
            <input type="checkbox" disabled={locked} checked={confirmed === scope}
              onChange={(event) => setConfirmed(event.target.checked ? scope : null)} />
            {scope === recoveredScope
              ? m.workspaces_portalApprovalConfirmScope({ scope: labelFor(scope) })
              : `${m.common_confirm()} · ${m.workspaces_connectRegenerate()} · ${labelFor(scope)}`}
          </label>
        )}
        <div className="flex justify-end">
          <Button type="submit" variant="primary" size="sm" loading={e.busy === 'generate'}
            disabled={!canGenerate}>
            {result || e.activeEnrollment ? m.workspaces_connectRegenerate() : m.workspaces_connectGenerate()}
          </Button>
        </div>
      </form>
      <SetupCommands enrollment={e} />
    </>
  )
}

export function ConnectWorkspaceDialog({ open, enrollment: e, canManageTenant, liveStatus = 'online', onOpenChange }: Props) {
  const m = useMessages()
  if (!open) return null
  const { currentStatus, approvalProjection, connectionObservation, issueError } = e
  const awaiting = currentStatus === State.AWAITING_APPROVAL
  const waiting = currentStatus === State.APPROVED || currentStatus === State.CLAIMED_BOUND || !!connectionObservation
  const checking = currentStatus === State.UNSPECIFIED && !!e.activeEnrollment
  const online = Boolean(connectionObservation?.online && liveStatus === 'online')
  const offlineAfterConnect = Boolean(connectionObservation?.online && liveStatus === 'offline')
  const unknownAfterConnect = Boolean(connectionObservation?.online && liveStatus === 'unknown')
  const disabled = !!e.busy || issueError === 'checking'
  return (
    <Dialog open onOpenChange={(next) => { if (!e.busy) onOpenChange(next) }}>
      <DialogContent size="lg" showClose={!awaiting && !e.busy}>
        <DialogHeader>
          <DialogTitle>{awaiting ? m.workspaces_portalApprovalTitle() : m.workspaces_connectTitle()}</DialogTitle>
          {!waiting && !awaiting && <DialogDescription>{m.workspaces_connectDescription()}</DialogDescription>}
        </DialogHeader>
        <DialogBody data-sentry-block="" className="flex flex-col gap-4 text-[13px]">
          {approvalProjection ? <ApprovalCard projection={approvalProjection} />
            : awaiting || checking ? <output>{m.workspaces_portalApprovalChecking()}</output>
              : waiting ? (
                <div className="flex flex-col items-center gap-3 py-4 text-center">
                  {online ? (
                    <Check size={32} className="text-status-ok" />
                  ) : offlineAfterConnect ? (
                    <StatusDot status="neutral" pulse={false} />
                  ) : unknownAfterConnect ? (
                    <StatusDot status="warning" pulse={false} />
                  ) : (
                    <Spinner size="md" />
                  )}
                  <output>
                    {online
                      ? m.workspaces_connectSuccess()
                      : offlineAfterConnect
                        ? m.workspaces_statusOffline()
                        : unknownAfterConnect
                          ? m.workspaces_statusUnknown()
                        : m.workspaces_connectConnecting()}
                  </output>
                  {connectionObservation && <bdi>{connectionObservation.workspaceId}</bdi>}
                </div>
              ) : <Setup key={currentStatus === State.ISSUED ? State.UNSPECIFIED : currentStatus}
                  enrollment={e} canManageTenant={canManageTenant} />}
          {issueError && <p role="alert" className="text-danger">{issueMessage(issueError, m)}</p>}
        </DialogBody>
        <DialogFooter>
          {awaiting ? (
            <>
              <Button variant="secondary" disabled={disabled || !approvalProjection}
                onClick={() => void e.decide(Decision.DENY)}>{m.workspaces_portalApprovalDeny()}</Button>
              <Button variant="primary" disabled={disabled || !approvalProjection}
                onClick={() => void e.decide(Decision.APPROVE)}>{m.workspaces_portalApprovalApprove()}</Button>
            </>
          ) : (
            <>
              {(currentStatus === State.ISSUED || currentStatus === State.APPROVED) && (
                <Button variant="secondary" disabled={disabled} onClick={() => void e.decide('cancel')}>
                  {m.workspaces_portalApprovalCancel()}
                </Button>
              )}
              <DialogClose render={<Button variant={online ? 'primary' : 'ghost'} />} disabled={!!e.busy}>
                {online ? m.workspaces_connectDone() : m.common_close()}
              </DialogClose>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
