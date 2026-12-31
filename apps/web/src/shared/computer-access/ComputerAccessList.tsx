import {
  Button,
  InlineLoadingRow,
  SettingsRow,
  SettingsSection,
  StatusDot,
  Switch,
} from '@memohai/ui'
import { Cloud, Monitor } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import {
  useBotsQuery,
  useComputerAccessQuery,
  useGrantComputerAccessMutation,
  useRemoteRuntimesQuery,
  useRevokeComputerAccessMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared/bot-avatar'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { toastApiError } from '@/shared/feedback/toast-error'

export interface ComputerAccessSubject {
  readonly id: string
  readonly name: string
}

export interface ComputerAccessListProps {
  /** Runtime perspective: lists all bots in the team and toggles access to this computer. */
  readonly runtime?: ComputerAccessSubject | null
  /** Bot perspective: lists Native Workspace + all connected remote computers for this bot. */
  readonly bot?: ComputerAccessSubject | null
  /** Fired by the zero-state ghost row in bot perspective to open the Connect Computer wizard. */
  readonly onAddComputer?: () => void
  readonly nativePage?: { close: () => void; done: string }
  readonly teamId?: string
  /** Render rows inside an existing settings card. */
  readonly embedded?: boolean
  readonly className?: string
}

type AccessRow = {
  readonly key: string
  readonly botId: string
  readonly runtimeId: string
  readonly name: string
  readonly enabled: boolean
  readonly targetId?: string
} & (
  | {
      readonly kind: 'bot'
      readonly avatarUrl?: string | null
      readonly metadata?: Record<string, unknown>
    }
  | {
      readonly kind: 'runtime'
      readonly online: boolean
    }
)

export function useGrantBotsComputerAccess() {
  const grantMutation = useGrantComputerAccessMutation()

  async function grantBots(
    runtimeId: string,
    botIds: readonly string[],
    teamId: string,
    shouldContinue: () => boolean,
  ): Promise<unknown[]> {
    const failures: unknown[] = []
    for (const botId of botIds) {
      if (!shouldContinue()) break
      try {
        await grantMutation.mutateAsync({ botId, runtimeId, teamId })
      } catch (error) {
        failures.push(error)
      }
    }
    return failures
  }

  return { grantBots, isPending: grantMutation.isPending }
}

export function ComputerAccessList({
  runtime,
  bot,
  onAddComputer,
  teamId,
  embedded = false,
  nativePage,
  className,
}: ComputerAccessListProps) {
  const m = useMessages()
  const subject: 'runtime' | 'bot' = runtime ? 'runtime' : 'bot'

  const grantsQuery = useComputerAccessQuery({ teamId })
  const botsQuery = useBotsQuery({ enabled: subject === 'runtime', teamId })
  const runtimesQuery = useRemoteRuntimesQuery({ enabled: subject === 'bot', teamId })

  const grantMutation = useGrantComputerAccessMutation()
  const revokeMutation = useRevokeComputerAccessMutation()

  const [overrides, setOverrides] = useState<Record<string, boolean>>({})
  const [pendingKeys, setPendingKeys] = useState<Record<string, true>>({})

  const grants = (grantsQuery.data?.grants ?? []).filter(
    (grant): grant is typeof grant & { target_id: string; bot_id: string; runtime_id: string } =>
      Boolean(grant.target_id && grant.bot_id && grant.runtime_id),
  )

  const initialLoading =
    grantsQuery.isPending
    || (subject === 'runtime' && botsQuery.isPending)
    || (subject === 'bot' && runtimesQuery.isPending)

  const loadFailed =
    (Boolean(grantsQuery.error) && grants.length === 0 && !grantsQuery.data)
    || (subject === 'runtime' && Boolean(botsQuery.error) && !botsQuery.data)
    || (subject === 'bot' && Boolean(runtimesQuery.error) && !runtimesQuery.data)

  const rows: AccessRow[] =
    subject === 'runtime'
      ? (botsQuery.data?.items ?? []).flatMap<AccessRow>((item) => {
          const botId = item.id?.trim() ?? ''
          const runtimeId = runtime?.id ?? ''
          if (!botId || !runtimeId) return []
          const grant = grants.find((g) => g.bot_id === botId && g.runtime_id === runtimeId)
          return [
            {
              kind: 'bot',
              key: `${botId}:${runtimeId}`,
              botId,
              runtimeId,
              name: item.display_name?.trim() || item.name?.trim() || botId,
              avatarUrl: item.avatar_url,
              metadata: item.metadata,
              enabled: Boolean(grant),
              targetId: grant?.target_id,
            },
          ]
        })
      : (runtimesQuery.data ?? []).flatMap<AccessRow>((item) => {
          const runtimeId = item.id?.trim() ?? ''
          const botId = bot?.id ?? ''
          if (!runtimeId || !botId) return []
          const grant = grants.find((g) => g.bot_id === botId && g.runtime_id === runtimeId)
          return [
            {
              kind: 'runtime',
              key: `${botId}:${runtimeId}`,
              botId,
              runtimeId,
              name: item.name?.trim() || item.hostname?.trim() || runtimeId,
              online: Boolean(item.online),
              enabled: Boolean(grant),
              targetId: grant?.target_id,
            },
          ]
        })

  async function toggleRow(row: AccessRow, nextEnabled: boolean): Promise<void> {
    if (pendingKeys[row.key]) return
    if (!nextEnabled && !row.targetId) return

    setPendingKeys((prev) => ({ ...prev, [row.key]: true }))
    setOverrides((prev) => ({ ...prev, [row.key]: nextEnabled }))
    try {
      if (nextEnabled) {
        await grantMutation.mutateAsync({
          botId: row.botId,
          runtimeId: row.runtimeId,
          teamId,
        })
      } else {
        await revokeMutation.mutateAsync({
          botId: row.botId,
          targetId: row.targetId!,
          teamId,
        })
      }
      await grantsQuery.refetch()
    } catch (error) {
      toastApiError(error, m.computerAccess_updateFailed())
    } finally {
      setPendingKeys((prev) => {
        const next = { ...prev }
        delete next[row.key]
        return next
      })
      setOverrides((prev) => {
        const next = { ...prev }
        delete next[row.key]
        return next
      })
    }
  }

  function handleRetry(): void {
    void grantsQuery.refetch()
    if (subject === 'runtime') {
      void botsQuery.refetch()
    } else {
      void runtimesQuery.refetch()
    }
  }

  function renderRows(content: ReactNode) {
    return embedded ? content : (
      <SettingsSection bordered className={className}>{content}</SettingsSection>
    )
  }

  if (nativePage && runtime) {
    return (
      <NativePanel
        name={`runtimes/access/${runtime.id}`}
        title={runtime.name}
        onBack={nativePage.close}
        action={settings.action('done', nativePage.done, nativePage.close)}
        loading={initialLoading}
        groups={[
          !initialLoading && settings.group(
            m.computerAccess_subtitleRuntime(),
            loadFailed && settings.action('retry', m.runtimes_retry(), handleRetry, { description: m.common_loadFailed() }),
            !loadFailed && !rows.length && settings.info(m.computerAccess_emptyBots()),
            ...rows.map(row => settings.toggle(
              row.key, row.name, overrides[row.key] ?? row.enabled, next => void toggleRow(row, next),
              { disabled: Boolean(pendingKeys[row.key]) },
            )),
          ),
        ]}
      />
    )
  }

  if (initialLoading) {
    return renderRows(
      <SettingsRow>
        <InlineLoadingRow size="md">{m.common_loading()}</InlineLoadingRow>
      </SettingsRow>,
    )
  }

  if (loadFailed) {
    return renderRows(
      <SettingsRow label={m.common_loadFailed()}>
        <Button type="button" variant="secondary" size="sm" onClick={handleRetry}>
          {m.runtimes_retry()}
        </Button>
      </SettingsRow>,
    )
  }

  if (rows.length === 0 && subject === 'runtime') {
    return renderRows(<SettingsRow label={m.computerAccess_emptyBots()} />)
  }

  return renderRows(
    <>
      {subject === 'bot' && (
        <SettingsRow
          label={m.bots_remoteRuntime_nativeWorkspace()}
          leading={!embedded && <Cloud size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />}
        >
          <Switch
            checked
            disabled
            aria-label={m.bots_remoteRuntime_nativeWorkspace()}
          />
        </SettingsRow>
      )}

      {rows.map((row, index) => {
        const effectiveChecked =
          row.key in overrides ? Boolean(overrides[row.key]) : row.enabled
        const isPending = Boolean(pendingKeys[row.key])

        const settingsRow = (
          <SettingsRow
            key={row.key}
            first={row.kind === 'bot' ? index === 0 : false}
            label={row.name}
            leading={
              row.kind === 'bot' ? (
                <BotAvatar
                  bot={{
                    id: row.botId,
                    display_name: row.name,
                    avatar_url: row.avatarUrl,
                    metadata: row.metadata,
                  }}
                  size={24}
                  shape="circle"
                />
              ) : !embedded && (
                <Monitor size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
              )
            }
          >
            <div className="flex items-center gap-2.5">
              {row.kind === 'runtime' && (
                <span className="flex shrink-0 items-center gap-1.5 text-[12px] text-ink-3">
                  <StatusDot status={row.online ? 'ok' : 'neutral'} size="xs" />
                  <span>
                    {row.online ? m.runtimes_status_online() : m.runtimes_status_offline()}
                  </span>
                </span>
              )}
              <Switch
                checked={effectiveChecked}
                disabled={isPending}
                aria-label={row.name}
                onCheckedChange={(checked) => {
                  void toggleRow(row, checked)
                }}
              />
            </div>
          </SettingsRow>
        )

        return row.kind === 'bot' ? (
          <div key={row.key} data-gaze-zone>
            {settingsRow}
          </div>
        ) : (
          settingsRow
        )
      })}

      {!embedded && subject === 'bot' && rows.length === 0 && (
        <SettingsRow
          stack="sm"
          label={m.computerAccess_yourComputer()}
          description={m.computerAccess_notConnected()}
          leading={<Monitor size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />}
        >
          <Button
            type="button"
            variant="secondary"
            size="xs"
            className="w-full @[420px]/settings-card:w-auto"
            onClick={onAddComputer}
          >
            {m.chat_continueOn_addComputer()}
          </Button>
        </SettingsRow>
      )}
    </>
  )
}
