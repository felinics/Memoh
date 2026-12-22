import { useState } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { useNavigate } from '@tanstack/react-router'
import { Download, Upload } from 'lucide-react'
import { toast } from 'sonner'
import { NetworkSection } from './advanced/NetworkSection'
import { SettingsRow, SettingsSection, TargetScope, useTargetAvailability } from '@memohai/ui'
import {
  QUERY_KEY_HEADS,
  agentKeys,
  botKeys,
  containerKeys,
  currentWorkspaceSessionKey,
  integrationKeys,
  memoryKeys,
  runtimeKeys,
  sessionKeys,
  useBotQuery,
  useBotSettingsQuery,
  useCurrentTeamId,
  useDeleteBotMutation,
  useUpdateBotMutation,
  useWorkspaceSessionKey,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { buildSessionPath } from '@/shared/routing'
import { useTargetOrchestrator } from '@/shared/targets'
import { TimezoneSelect } from '@/shared/timezone-select'
import { BotAddressField } from './advanced/BotAddressField'
import { CompactionLogsSection } from './advanced/CompactionLogsSection'
import { DesktopDisplaySection } from './advanced/DesktopDisplaySection'
import { ToolApprovalSection } from './advanced/ToolApprovalSection'
import { BotDangerZone } from './general/BotDangerZone'
import { BotExportDialog } from './general/BotExportDialog'
import { BotImportDialog } from './general/BotImportDialog'
import { BotInstructionsSection } from './general/BotInstructionsSection'
import type { BotWorkspaceBackend } from './types'

export interface AdvancedSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly workspaceBackend?: BotWorkspaceBackend
  readonly onBotDeleted?: (botId: string) => void
}

function invalidateBotScopedQueries(
  queryClient: QueryClient,
  teamId: string,
  botId: string,
): void {
  const keys: readonly (readonly unknown[])[] = [
    // Bot detail, settings, checks, backup & stats
    botKeys.detail(teamId, botId),
    botKeys.settings(teamId, botId),
    botKeys.checks(teamId, botId),
    botKeys.backupSummary(teamId, botId),
    [QUERY_KEY_HEADS.bots, 'token-usage', teamId, botId],
    [QUERY_KEY_HEADS.bots, 'token-usage-records', teamId, botId],
    [QUERY_KEY_HEADS.bots, 'compaction-logs', teamId, botId],
    // Channels
    integrationKeys.botChannels(teamId, botId),
    integrationKeys.channelManagers(teamId, botId),
    // MCP
    integrationKeys.mcpList(teamId, botId),
    [QUERY_KEY_HEADS.mcp, 'detail', teamId, botId],
    [QUERY_KEY_HEADS.mcp, 'oauth-status', teamId, botId],
    // Agents
    agentKeys.list(teamId, botId),
    [QUERY_KEY_HEADS.agents, 'detail', teamId, botId],
    [QUERY_KEY_HEADS.agents, 'credential', teamId, botId],
    [QUERY_KEY_HEADS.agents, 'account', teamId, botId],
    [QUERY_KEY_HEADS.agents, 'models', teamId, botId],
    [QUERY_KEY_HEADS.agents, 'quota', teamId, botId],
    [QUERY_KEY_HEADS.agents, 'runtime-controls', teamId, botId],
    agentKeys.acpOptions(teamId, botId),
    // Apps, connectors & dependencies
    integrationKeys.appsList(teamId, botId),
    [QUERY_KEY_HEADS.apps, 'detail', teamId, botId],
    [QUERY_KEY_HEADS.apps, 'removal-preview', teamId, botId],
    integrationKeys.connectors(teamId, botId),
    [QUERY_KEY_HEADS.apps, 'connector-detail', teamId, botId],
    integrationKeys.botDependencies(teamId, botId),
    // Skills, container, workdirs & workspace targets
    containerKeys.detail(teamId, botId),
    containerKeys.skills(teamId, botId),
    [QUERY_KEY_HEADS.container, 'skills-catalog', teamId, botId],
    containerKeys.workdirsAll(teamId, botId),
    [QUERY_KEY_HEADS.container, 'workdir-directories', teamId, botId],
    [QUERY_KEY_HEADS.container, 'workdir-git-branch', teamId, botId],
    containerKeys.workspaceTargets(teamId, botId),
    containerKeys.fsAll(teamId, botId),
    containerKeys.snapshots(teamId, botId),
    // Schedules & hooks
    integrationKeys.schedules(teamId, botId),
    [QUERY_KEY_HEADS.schedules, 'detail', teamId, botId],
    [QUERY_KEY_HEADS.schedules, 'logs', teamId, botId],
    [QUERY_KEY_HEADS.schedules, 'sessions', teamId, botId],
    integrationKeys.hooksEvents(teamId, botId),
    [QUERY_KEY_HEADS.botHooksConfig, teamId, botId],
    // ACL & grants
    integrationKeys.aclRules(teamId, botId),
    integrationKeys.aclDefaultEffect(teamId, botId),
    [QUERY_KEY_HEADS.acl, 'identities', teamId, botId],
    [QUERY_KEY_HEADS.acl, 'channel-type-conversations', teamId, botId],
    [QUERY_KEY_HEADS.acl, 'channel-identity-conversations', teamId, botId],
    runtimeKeys.botUserAccess(teamId, botId),
    [QUERY_KEY_HEADS.bots, 'user-access', 'candidates', teamId, botId],
    runtimeKeys.computerAccess(teamId),
    // Memory & sessions
    memoryKeys.botList(teamId, botId),
    memoryKeys.botGraph(teamId, botId),
    memoryKeys.botStatus(teamId, botId),
    memoryKeys.botUsage(teamId, botId),
    sessionKeys.botLists(teamId, botId),
  ]

  for (const queryKey of keys) {
    void queryClient.invalidateQueries({ queryKey })
  }
}

export function AdvancedSettingsPanel({
  botId,
  teamId,
  workspaceBackend = 'container',
  onBotDeleted,
}: AdvancedSettingsPanelProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const botQuery = useBotQuery(botId, { teamId })
  const settingsQuery = useBotSettingsQuery(botId, undefined, { teamId })
  const updateBot = useUpdateBotMutation()
  const deleteBot = useDeleteBotMutation()
  const scope = useWorkspaceSessionKey()

  const bot = botQuery.data
  const settings = settingsQuery.data
  const serverName = bot?.name ?? ''
  const serverTimezone = bot?.timezone ?? ''

  const [exportOpen, setExportOpen] = useState(false)
  const [importOpen, setImportOpen] = useState(false)

  const scopeKey = `${resolvedTeamId}:${botId}`

  // The target clears once navigation settles. Keep the file editor mounted for this visit.
  const promptTargeted = useTargetOrchestrator()?.activeTarget === 'bot.advanced.prompt'
  const [promptScope, setPromptScope] = useState<string | null>(null)
  if (promptTargeted && promptScope !== scopeKey) setPromptScope(scopeKey)
  useTargetAvailability('bot.advanced.desktop', workspaceBackend !== 'remote')

  const inheritedTimezoneLabel = (() => {
    const tz = settings?.inherited_timezone?.trim()
    if (!tz) return m.bots_timezoneInherited()
    return settings?.inherited_timezone_source === 'owner'
      ? m.bots_timezoneFollowOwner({ timezone: tz })
      : m.bots_timezoneFollowSystem({ timezone: tz })
  })()

  async function handleTimezoneChange(nextTimezone: string) {
    if (nextTimezone === serverTimezone) return
    try {
      await updateBot.mutateAsync({
        botId,
        teamId,
        body: {
          timezone: nextTimezone,
        },
      })
      void queryClient.invalidateQueries({
        queryKey: botKeys.settings(resolvedTeamId, botId),
      })
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleDeleteBot() {
    try {
      await deleteBot.mutateAsync({ botId, teamId: resolvedTeamId, expectedName: serverName, scope })
      if (scope !== currentWorkspaceSessionKey()) return false
      toast.success(m.bots_deleteRequested())
      onBotDeleted?.(botId)
      return true
    } catch (error) {
      if (scope === currentWorkspaceSessionKey()) toastApiError(error, m.bots_lifecycle_deleteFailed())
      return false
    }
  }

  return (
    <div className="space-y-3.5 md:space-y-7">
      <TargetScope prefix="bot.advanced">
        <SettingsSection
          title={m.bots_steps_basicInfo()}
          target="profile"
          copyLinkLabel={m.v15_workspace_copyLink()}
          copiedLabel={m.v15_workspace_copied()}
        >
          <SettingsRow first>
            <span className="shrink-0">{m.bots_timezone()}</span>
            <TimezoneSelect
              value={serverTimezone}
              allowEmpty
              aria-label={m.bots_timezone()}
              emptyLabel={inheritedTimezoneLabel}
              placeholder={m.bots_timezonePlaceholder()}
              variant="quiet"
              disabled={botQuery.isLoading || updateBot.isPending}
              onValueChange={(nextTimezone) => {
                void handleTimezoneChange(nextTimezone)
              }}
            />
          </SettingsRow>
          <SettingsRow target="address">
            <BotAddressField key={scopeKey} botId={botId} teamId={teamId} serverName={serverName} />
          </SettingsRow>
        </SettingsSection>

        {promptScope === scopeKey && (
          <BotInstructionsSection target="prompt" botId={botId} teamId={teamId} />
        )}
      </TargetScope>

      <ToolApprovalSection botId={botId} teamId={teamId} />
      <CompactionLogsSection botId={botId} teamId={teamId} />
      {workspaceBackend !== 'remote' && <DesktopDisplaySection botId={botId} teamId={teamId} />}

      <TargetScope prefix="bot.advanced">
        {workspaceBackend !== 'remote' && <NetworkSection target="network" key={scopeKey} botId={botId} />}
        <SettingsSection
          title={m.bots_backup_cardTitle()}
          target="backup"
          copyLinkLabel={m.v15_workspace_copyLink()}
          copiedLabel={m.v15_workspace_copied()}
        >
          <SettingsRow
            leading={<Download size={16} strokeWidth={1.7} aria-hidden />}
            label={m.bots_backup_exportBot()}
            disabled={botQuery.isLoading}
            onClick={() => setExportOpen(true)}
          />
          <SettingsRow
            leading={<Upload size={16} strokeWidth={1.7} aria-hidden />}
            label={m.bots_backup_importBot()}
            disabled={botQuery.isLoading}
            onClick={() => setImportOpen(true)}
          />
        </SettingsSection>
      </TargetScope>

      <BotDangerZone
        key={JSON.stringify([scope, botId, serverName])}
        botName={serverName}
        botId={botId}
        teamId={resolvedTeamId}
        deleteLoading={deleteBot.isPending}
        onDelete={handleDeleteBot}
      />

      <BotExportDialog
        botId={botId}
        botName={bot?.display_name || serverName}
        teamId={teamId}
        open={exportOpen}
        onOpenChange={setExportOpen}
      />

      <BotImportDialog
        targetBotId={botId}
        targetBotName={bot?.display_name || serverName}
        teamId={teamId}
        open={importOpen}
        onOpenChange={setImportOpen}
        onImported={imported => {
          if (imported.id === botId) invalidateBotScopedQueries(queryClient, resolvedTeamId, botId)
          else if (imported.id) void navigate({ to: buildSessionPath(imported.name?.trim() || imported.id) })
        }}
      />
    </div>
  )
}
