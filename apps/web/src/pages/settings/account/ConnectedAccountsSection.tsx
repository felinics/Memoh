import {
  Avatar,
  Button,
  Collapse,
  ConfirmPopover,
  CopyField,
  IconButton,
  SettingsRow,
  SettingsSection,
  Spinner,
  TargetScope,
  cn,
} from '@memohai/ui'
import { Plus, RefreshCw, Trash2 } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  currentWorkspaceSessionKey,
  useCurrentTeamId,
  useDisconnectChannelIdentityMutation,
  useIssueChannelLinkMutation,
  useMyChannelIdentitiesQuery,
  useWorkspaceSessionKey,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { copySensitiveText } from '@/infra/native-mobile'
import { toastApiError } from '@/shared/feedback/toast-error'
import { formatChannelPlatformLabel } from '@/shared/format'
import { ChannelIcon } from '@/shared/icons'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'

interface ChannelBindingRecord {
  readonly id?: string
  readonly channel_identity_id?: string
  readonly channel_identity_display_name?: string
  readonly channel_identity_avatar_url?: string
  readonly channel_subject_id?: string
  readonly channel_type?: string
}

function bindingLabel(binding: ChannelBindingRecord): string {
  return (
    binding.channel_identity_display_name
    || binding.channel_subject_id
    || binding.channel_identity_id
    || ''
  )
}

function formatCountdown(msRemaining: number): string {
  const totalSec = Math.ceil(Math.max(0, msRemaining) / 1000)
  const minutes = Math.floor(totalSec / 60)
  const seconds = totalSec % 60
  return `${minutes}:${String(seconds).padStart(2, '0')}`
}

export function ConnectedAccountsSection({ onBack }: { onBack?: () => void }) {
  const scope = useWorkspaceSessionKey()
  return <ConnectedAccounts key={scope} scope={scope} onBack={onBack} />
}

function ConnectedAccounts({ scope, onBack }: { readonly scope: string; onBack?: () => void }) {
  const native = useNativePanel()
  const m = useMessages()
  const { teamId } = useCurrentTeamId()

  const [code, setCode] = useState<{
    token: string
    expiresAtMs: number
    existingIds: Set<string>
  } | null>(null)
  const activeCode = code?.token ?? ''
  const expiresAtMs = code?.expiresAtMs ?? 0
  const [nowMs, setNowMs] = useState(() => Date.now())
  const issuing = useRef(false)
  const disconnecting = useRef(new Set<string>())
  const [busyIds, setBusyIds] = useState<Record<string, true>>({})

  const expired = Boolean(activeCode) && expiresAtMs > 0 && nowMs >= expiresAtMs
  const pollingActive = Boolean(activeCode) && !expired

  // A link code belongs to this account. Only Bot managers can inspect channel
  // configs, so that list cannot tell us whether a member can send /link.
  const identitiesQuery = useMyChannelIdentitiesQuery({
    refetchInterval: pollingActive ? 3_000 : false,
    refetchIntervalInBackground: false,
  })

  const issueLinkMutation = useIssueChannelLinkMutation()
  const disconnectMutation = useDisconnectChannelIdentityMutation()

  const bindings = identitiesQuery.isError ? [] : (identitiesQuery.data?.items ?? [])

  // Tick countdown every 1s while a link code is active and not yet expired
  useEffect(() => {
    if (!activeCode || expired) return
    const timer = setInterval(() => {
      setNowMs(Date.now())
    }, 1_000)
    return () => clearInterval(timer)
  }, [activeCode, expired])

  // A new binding can replace a different one between polling intervals.
  const newlyLinked = code && !expired && bindings.some(
    (binding) => !code.existingIds.has(binding.channel_identity_id!),
  )
  useEffect(() => {
    if (!newlyLinked) return
    queueMicrotask(() => {
      if (scope !== currentWorkspaceSessionKey()) return
      setCode(null)
      toast.success(getMessages().settings_connectedAccounts_linked())
    })
  }, [newlyLinked, scope])

  async function handleIssueCode() {
    if (issuing.current || !scope || !identitiesQuery.isSuccess) return
    issuing.current = true
    try {
      const issued = await issueLinkMutation.mutateAsync({ teamId, scope })
      if (scope !== currentWorkspaceSessionKey()) return
      setCode({ ...issued, existingIds: new Set(bindings.map((binding) => binding.channel_identity_id!)) })
      setNowMs(Date.now())
    } catch (error) {
      if (scope === currentWorkspaceSessionKey()) toastApiError(error, m.settings_connectedAccounts_issueFailed())
    } finally {
      issuing.current = false
      issueLinkMutation.reset()
    }
  }

  async function handleDisconnect(binding: ChannelBindingRecord) {
    const identityId = binding.channel_identity_id
    if (!identityId || !scope || disconnecting.current.has(identityId)) return
    disconnecting.current.add(identityId)
    setBusyIds((prev) => ({ ...prev, [identityId]: true }))
    try {
      await disconnectMutation.mutateAsync({ channelIdentityId: identityId, teamId, scope })
      if (scope !== currentWorkspaceSessionKey()) return
      const refreshed = await identitiesQuery.refetch({ throwOnError: true })
      if (scope !== currentWorkspaceSessionKey()) return
      if (!refreshed.data?.items || refreshed.data.items.some((item) => item.channel_identity_id === identityId)) {
        toast.error(m.settings_connectedAccounts_disconnectFailed())
        return
      }
      toast.success(m.settings_connectedAccounts_disconnected())
    } catch (error) {
      if (scope === currentWorkspaceSessionKey()) toastApiError(error, m.settings_connectedAccounts_disconnectFailed())
    } finally {
      disconnecting.current.delete(identityId)
      setBusyIds((prev) => {
        const next = { ...prev }
        delete next[identityId]
        return next
      })
    }
  }

  const remainingLabel = formatCountdown(expiresAtMs - nowMs)
  const linkCommand = activeCode ? `/link ${activeCode}` : ''

  if (native) return (
    <NativeConnections
      onBack={onBack} pending={identitiesQuery.isPending} failed={identitiesQuery.isError}
      retry={() => identitiesQuery.refetch()} bindings={bindings} busyIds={busyIds}
      handleIssueCode={handleIssueCode} handleDisconnect={handleDisconnect} issuing={issueLinkMutation.isPending}
      expired={expired} remainingLabel={remainingLabel} linkCommand={linkCommand}
    />
  )

  return (
    <TargetScope prefix="settings.account">
      <SettingsSection title={m.settings_connectedAccounts_title()} target="connected-accounts">
      {identitiesQuery.isError ? (
        <SettingsRow label={m.common_loadFailed()} stack="sm">
          <Button
            type="button"
            variant="secondary"
            size="sm"
            loading={identitiesQuery.isFetching}
            onClick={() => void identitiesQuery.refetch()}
          >
            {m.common_retry()}
          </Button>
        </SettingsRow>
      ) : identitiesQuery.isPending ? (
        <div className="flex min-h-14 items-center justify-center py-3">
          <Spinner size="md" className="text-ink-3" />
        </div>
      ) : (
        <>
          {bindings.map((binding) => {
            const label = bindingLabel(binding)
            const key = binding.id || binding.channel_identity_id || label
            const isBusy = Boolean(
              binding.channel_identity_id && busyIds[binding.channel_identity_id],
            )
            return (
              <SettingsRow
                key={key}
                summary
                leading={
                  <Avatar
                    src={binding.channel_identity_avatar_url || null}
                    name={label}
                    size="sm"
                    shape="circle"
                  />
                }
                label={<span className="block truncate">{label}</span>}
                description={binding.channel_type && (
                  <span className="flex items-center gap-1.5">
                    <ChannelIcon channel={binding.channel_type} size="1em" />
                    <span className="truncate">
                      {formatChannelPlatformLabel(binding.channel_type, { m })}
                    </span>
                  </span>
                )}
              >
                <ConfirmPopover
                  title={m.settings_connectedAccounts_disconnectConfirm()}
                  cancelLabel={m.common_cancel()}
                  confirmLabel={m.settings_connectedAccounts_disconnect()}
                  destructive
                  onConfirm={() => handleDisconnect(binding)}
                  trigger={
                    <IconButton
                      label={m.settings_connectedAccounts_disconnect()}
                      size="xs"
                      disabled={isBusy}
                      className="max-md:size-10"
                    >
                      <Trash2 size={14} strokeWidth={1.65} aria-hidden="true" />
                    </IconButton>
                  }
                />
              </SettingsRow>
            )
          })}

          <SettingsRow
            label={
              bindings.length === 0
                ? m.settings_connectedAccounts_empty()
                : m.settings_connectedAccounts_linkAnother()
            }
            description={m.settings_connectedAccounts_subtitle()}
            stack="sm"
            className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
          >
            <Button
              type="button"
              variant="secondary"
              size="sm"
              loading={issueLinkMutation.isPending}
              className="max-md:h-10 max-md:w-full"
              leadingIcon={<Plus size={13.5} strokeWidth={1.75} aria-hidden="true" />}
              onClick={() => void handleIssueCode()}
            >
              {m.settings_connectedAccounts_connect()}
            </Button>
          </SettingsRow>

          <Collapse open={Boolean(activeCode)}>
            <div className="space-y-2.5 border-t border-line px-3.5 py-3.5">
              <div className="flex items-center justify-between gap-2">
                <p className="text-[12px] text-ink-3">
                  {m.settings_connectedAccounts_codeInstruction()}
                </p>
                <span
                  className={cn(
                    'shrink-0 text-[12px] tabular-nums',
                    expired ? 'text-danger' : 'text-ink-3',
                  )}
                >
                  {expired
                    ? m.settings_connectedAccounts_expired()
                    : m.settings_connectedAccounts_expiresIn({ time: remainingLabel })}
                </span>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                {!expired ? (
                  <CopyField
                    value={linkCommand}
                    copyLabel={m.settings_connectedAccounts_copy()}
                    copiedLabel={m.settings_connectedAccounts_copied()}
                    className="min-w-0 flex-1"
                  />
                ) : (
                  <>
                    <div className="flex h-9 min-w-0 flex-1 items-center rounded-control border border-control-border bg-control px-3 font-mono text-[12.5px] text-ink-3 line-through opacity-70">
                      <span className="truncate">{linkCommand}</span>
                    </div>
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      loading={issueLinkMutation.isPending}
                      leadingIcon={<RefreshCw size={13} strokeWidth={1.65} aria-hidden="true" />}
                      onClick={() => void handleIssueCode()}
                    >
                      {m.settings_connectedAccounts_connect()}
                    </Button>
                  </>
                )}
              </div>
            </div>
          </Collapse>
        </>
      )}
      </SettingsSection>
    </TargetScope>
  )
}

function NativeConnections({
  onBack, pending, failed, retry, bindings, busyIds, handleIssueCode, handleDisconnect, issuing, expired, remainingLabel, linkCommand,
}: {
  onBack?: () => void
  pending: boolean
  failed: boolean
  retry: () => void
  bindings: readonly ChannelBindingRecord[]
  busyIds: Record<string, true>
  handleIssueCode: () => void
  handleDisconnect: (binding: ChannelBindingRecord) => void
  issuing: boolean
  expired: boolean
  remainingLabel: string
  linkCommand: string
}) {
  const m = useMessages()
  const expiry = expired ? m.settings_connectedAccounts_expired() : m.settings_connectedAccounts_expiresIn({ time: remainingLabel })
  return (
    <NativePanel
      name="account/connections"
      title={m.settings_connectedAccounts_title()}
      onBack={onBack}
      loading={pending}
      groups={pending ? [] : failed ? [
        settings.group(m.common_loadFailed(), settings.action('retry', m.common_retry(), retry)),
      ] : [
        ...bindings.map(binding => {
          const label = bindingLabel(binding)
          const id = binding.channel_identity_id
          return settings.group(undefined,
            settings.info(label, binding.channel_type ? formatChannelPlatformLabel(binding.channel_type, { m }) : undefined),
            id ? settings.action(`disconnect/${id}`, m.settings_connectedAccounts_disconnect(), () => handleDisconnect(binding), {
              disabled: Boolean(busyIds[id]), tone: 'danger',
              confirm: { title: m.settings_connectedAccounts_disconnectConfirm(), description: label },
            }) : null,
          )
        }),
        settings.group(bindings.length ? m.settings_connectedAccounts_linkAnother() : m.settings_connectedAccounts_empty(),
          settings.action('issue', m.settings_connectedAccounts_connect(), handleIssueCode, {
            description: m.settings_connectedAccounts_subtitle(), disabled: issuing,
          }),
          Boolean(linkCommand) && settings.info(m.settings_connectedAccounts_codeInstruction(), expiry),
          Boolean(linkCommand) && !expired && settings.action('copyCode', m.settings_connectedAccounts_copy(), async () => {
            if (await copySensitiveText(linkCommand)) toast.success(m.settings_connectedAccounts_copied())
            else toast.error(m.common_copyFailed())
          }),
        ),
      ]}
    />
  )
}
