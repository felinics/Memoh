import { useRouter } from '@tanstack/react-router'
import { ArrowUpRight } from 'lucide-react'
import {
  Button,
  InlineLoadingRow,
  Select,
  SettingsRow,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import {
  canSetPrimaryTarget,
  primaryComputer,
  useSetPrimaryWorkspaceTargetMutation,
  useWorkspaceSessionKey,
  useWorkspaceTargetsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ComputerAccessList } from '@/shared/computer-access'
import { toastApiError } from '@/shared/feedback/toast-error'
import { openSettingsOverlay } from '@/shared/routing'
import { targetDisplayName } from '../../shared/workspace-targets'

export interface RemoteTargetsSectionProps {
  readonly botId: string
  readonly botName?: string
  readonly teamId?: string
}

interface WorkspaceTargetLike {
  readonly target_id?: string
  readonly kind?: string
  readonly name?: string
  readonly status?: string
  readonly primary?: boolean
}

export function RemoteTargetsSection({
  botId,
  botName,
  teamId,
}: RemoteTargetsSectionProps) {
  const m = useMessages()
  const router = useRouter()
  const targetsQuery = useWorkspaceTargetsQuery(botId, { teamId })
  const setPrimaryMutation = useSetPrimaryWorkspaceTargetMutation()

  const scope = useWorkspaceSessionKey()

  const validTargets = (targetsQuery.data?.targets ?? []).filter(
    (target): target is WorkspaceTargetLike & { target_id: string; kind: string } =>
      Boolean(target.target_id && target.kind),
  )

  const serverPrimaryId = primaryComputer(validTargets)

  function handleOpenComputers() {
    openSettingsOverlay(router, 'runtimes')
  }

  async function handlePrimaryChange(nextTargetId: string) {
    if (!serverPrimaryId || !nextTargetId || nextTargetId === serverPrimaryId || setPrimaryMutation.isPending) {
      return
    }
    try {
      await setPrimaryMutation.mutateAsync({
        botId,
        teamId,
        scope,
        previousId: serverPrimaryId,
        body: { target_id: nextTargetId },
      })
    } catch (error) {
      toastApiError(error, m.bots_remoteRuntime_primarySaveFailed())
    }
  }

  const botSubject = { id: botId, name: botName?.trim() || botId }

  return (
    <TargetScope prefix="bot.container">
      <SettingsSection
        title={m.bots_remoteRuntime_workspaceTitle()}
        target="computers"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
      >
        {targetsQuery.isPending && !targetsQuery.data ? (
          <InlineLoadingRow surface="card-row">{m.bots_remoteRuntime_loading()}</InlineLoadingRow>
        ) : targetsQuery.isError || !serverPrimaryId ? (
          <SettingsRow
            first
            stack="sm"
            label={m.bots_remoteRuntime_loadFailed()}
            description={m.bots_remoteRuntime_loadFailedDescription()}
          >
            <Button
              type="button"
              variant="secondary"
              size="xs"
              className="w-full @[420px]/settings-card:w-auto"
              onClick={() => {
                void targetsQuery.refetch()
              }}
            >
              {m.runtimes_retry()}
            </Button>
          </SettingsRow>
        ) : (
          <SettingsRow
            first
            label={m.bots_remoteRuntime_primary()}
          >
            <Select
              label={m.bots_remoteRuntime_primary()}
              variant="quiet"
              className="max-w-[min(46cqw,14rem)]"
              value={serverPrimaryId}
              disabled={setPrimaryMutation.isPending || validTargets.length === 0}
              width="w-[var(--anchor-width)] min-w-[200px]"
              options={validTargets.map((target) => ({
                value: target.target_id,
                label: targetDisplayName(target, { m }),
                disabled: !canSetPrimaryTarget(target),
              }))}
              onValueChange={(next) => {
                void handlePrimaryChange(next)
              }}
            />
          </SettingsRow>
        )}
        <ComputerAccessList embedded bot={botSubject} teamId={teamId} />
        <SettingsRow label={m.bots_remoteRuntime_manageComputers()} onClick={handleOpenComputers}>
          <ArrowUpRight size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
        </SettingsRow>
      </SettingsSection>
    </TargetScope>
  )
}
