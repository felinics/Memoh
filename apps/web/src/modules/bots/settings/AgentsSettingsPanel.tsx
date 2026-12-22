import { useQueryClient } from '@tanstack/react-query'
import { Plus, Settings, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  Badge,
  Button,
  CalloutBanner,
  ConfirmPopover,
  DetailSubView,
  IconButton,
  Input,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Spinner,
  Switch,
  TargetScope,
} from '@memohai/ui'
import {
  agentKeys,
  botKeys,
  currentWorkspaceSessionKey,
  useAcpProfilesQuery,
  useBotAgentsQuery,
  useCurrentTeamId,
  useDeleteBotAgentMutation,
  useUpdateBotAgentMutation,
  useWorkspaceSessionKey,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { useTargetOrchestrator } from '@/shared/targets'
import type { BotSettingsSectionId } from './types'
import { useAgentDraft } from './agents/use-agent-draft'
import { AddBotAgentDialog } from './agents/AddBotAgentDialog'
import { DefaultAgentSection } from './agents/DefaultAgentSection'
import { AgentBrandIcon } from './agents/AgentBrandIcon'
import {
  DependencyEnableFlowDialogs,
  useDependencyEnableFlow,
} from './agents/DependencyEnableFlow'
import { SettingsAcpDetail } from './agents/SettingsAcpDetail'
import { SettingsDirectAgentDetail } from './agents/SettingsDirectAgentDetail'
import {
  agentDependencyRequirement,
  botAgentName,
  botAgentProvider,
  findMissingRequiredManagedField,
  isDirectBotAgentConfigured,
  isDirectBotAgentRuntime,
  normalizeAgentID,
  normalizeBotAgentRuntime,
  readACPAgentForm,
  withACPAgentForm,
  type ACPAgentForm,
  type AcpProfile,
  type BotAgentItem,
} from './agents/agent-helpers'

export interface AgentsSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

export function AgentsSettingsPanel({
  botId,
  teamId,
  onNavigateSettings,
}: AgentsSettingsPanelProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const agentsQuery = useBotAgentsQuery(botId, { teamId })
  const profilesQuery = useAcpProfilesQuery({ teamId })
  const updateAgent = useUpdateBotAgentMutation()
  const deleteAgent = useDeleteBotAgentMutation()

  const scope = useWorkspaceSessionKey()
  const enableFlow = useDependencyEnableFlow({ botId, teamId, scope })

  // Capture a 1.0 sign-in link before navigation consumes its parameters.
  // Only an agent in this bot's own list can become the selected detail.
  const invocation = useTargetOrchestrator()?.activeInvocation
  const requestedAgent = invocation?.source === 'url' && invocation.target === 'bot.agents'
    && (!invocation.params?.botId || invocation.params.botId === botId)
    ? invocation.params?.openAgent?.trim() ?? ''
    : null
  const requestedAdd = requestedAgent === '' && invocation?.params?.addAgent === botId
  const [previousRequest, setPreviousRequest] = useState({ requestedAgent, requestedAdd })
  const [addOpen, setAddOpen] = useState(requestedAdd)
  const [selectedId, setSelectedId] = useState(requestedAgent ?? '')
  const [pendingCreatedAgent, setPendingCreatedAgent] = useState<BotAgentItem | null>(null)
  const [checkingAgentId, setCheckingAgentId] = useState('')
  const [busyAgentIds, setBusyAgentIds] = useState<ReadonlySet<string>>(() => new Set())
  const names = useAgentDraft<string>()
  const setups = useAgentDraft<ACPAgentForm>()

  if (requestedAgent !== previousRequest.requestedAgent || requestedAdd !== previousRequest.requestedAdd) {
    setPreviousRequest({ requestedAgent, requestedAdd })
    if (requestedAgent !== null) {
      setSelectedId(requestedAgent)
      setPendingCreatedAgent(null)
      setAddOpen(requestedAdd)
    }
  }

  const agents = agentsQuery.data?.items ?? []
  const profiles = profilesQuery.data?.items ?? []

  if (pendingCreatedAgent?.id && agents.some((agent) => agent.id === pendingCreatedAgent.id)) {
    setPendingCreatedAgent(null)
  }

  const selectedAgent = selectedId
    ? agents.find((agent) => agent.id === selectedId) ??
      (pendingCreatedAgent?.id === selectedId ? pendingCreatedAgent : null)
    : null

  function profileFor(agent: BotAgentItem | null | undefined): AcpProfile | null {
    const provider = botAgentProvider(agent)
    if (!provider) return null
    return profiles.find((profile) => normalizeAgentID(profile.id) === provider) ?? null
  }

  function resolveAcpSetup(agent: BotAgentItem, profile: AcpProfile): ACPAgentForm {
    return setups.drafts[agent.id ?? '']?.value ?? readACPAgentForm(agent, profile)
  }

  function agentNeedsConfig(agent: BotAgentItem): boolean {
    const directConfigured = isDirectBotAgentConfigured(agent)
    if (directConfigured !== null) return !directConfigured
    const profile = profileFor(agent)
    if (!profile) return true
    const config = resolveAcpSetup(agent, profile)
    if (config.setup_mode === 'self') return false
    return findMissingRequiredManagedField(profile, config.managed, config.setup_mode) !== null
  }

  function addBusy(id: string) {
    setBusyAgentIds((prev) => {
      const next = new Set(prev)
      next.add(id)
      return next
    })
  }

  function removeBusy(id: string) {
    setBusyAgentIds((prev) => {
      if (!prev.has(id)) return prev
      const next = new Set(prev)
      next.delete(id)
      return next
    })
  }

  function openAgent(agent: BotAgentItem) {
    const id = agent.id ?? ''
    if (!id) return
    setSelectedId(id)
  }

  function closeDetail() {
    setSelectedId('')
    setPendingCreatedAgent(null)
  }

  async function ensureAgentDependency(agent: BotAgentItem): Promise<boolean> {
    if (!agentDependencyRequirement(agent)) return true
    setCheckingAgentId(agent.id ?? '')
    try {
      return await enableFlow.run(agent)
    } finally {
      setCheckingAgentId('')
    }
  }

  async function handleSetAgentEnabled(agent: BotAgentItem, enabled: boolean) {
    const id = agent.id ?? ''
    if (!id || busyAgentIds.has(id)) return
    addBusy(id)
    try {
      if (enabled && !(await ensureAgentDependency(agent))) return
      await updateAgent.mutateAsync({
        botId,
        agentId: id,
        teamId,
        scope,
        body: { enabled },
      })
      void queryClient.invalidateQueries({ queryKey: botKeys.settings(resolvedTeamId, botId) })
      if (enabled && agentNeedsConfig(agent)) {
        openAgent({ ...agent, enabled: true })
      }
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    } finally {
      removeBusy(id)
    }
  }

  async function handleAgentCreated(agent: BotAgentItem) {
    const id = agent.id ?? ''
    setPendingCreatedAgent(agent)
    if (id && agent.enabled === false && agentDependencyRequirement(agent) && !busyAgentIds.has(id)) {
      addBusy(id)
      try {
        if (await ensureAgentDependency(agent)) {
          await updateAgent.mutateAsync({
            botId,
            agentId: id,
            teamId,
            scope,
            body: { enabled: true },
          })
          setPendingCreatedAgent({ ...agent, enabled: true })
          void queryClient.invalidateQueries({ queryKey: botKeys.settings(resolvedTeamId, botId) })
        }
      } catch (error) {
        toastApiError(error, m.common_saveFailed())
      } finally {
        removeBusy(id)
      }
    }
    openAgent(agent)
  }

  async function saveAgentEdit(agentId: string, body: { name: string } | { metadata: Record<string, unknown> }) {
    if (!scope || currentWorkspaceSessionKey() !== scope) return false
    try {
      await updateAgent.mutateAsync({ botId, agentId, teamId, scope, body })
      void queryClient.invalidateQueries({ queryKey: botKeys.settings(resolvedTeamId, botId) })
      return true
    } catch (error) {
      if (currentWorkspaceSessionKey() === scope) toastApiError(error, m.common_saveFailed())
      return false
    }
  }

  function handleSaveSelectedName() {
    void names.commit(selectedId, async (value) => {
      const name = value.trim()
      return !name || saveAgentEdit(selectedId, { name })
    })
  }

  async function handleDeleteAgent(agent: BotAgentItem) {
    const id = agent.id ?? ''
    if (!id || busyAgentIds.has(id)) return
    addBusy(id)
    try {
      await deleteAgent.mutateAsync({ botId, agentId: id, teamId })
      if (selectedId === id) {
        closeDetail()
      }
      void queryClient.invalidateQueries({ queryKey: botKeys.settings(resolvedTeamId, botId) })
      toast.success(m.bots_agent_deleted())
    } catch (error) {
      toastApiError(error, m.bots_agent_deleteFailed())
    } finally {
      removeBusy(id)
    }
  }

  function handleAcpFieldChange(agent: BotAgentItem, profile: AcpProfile, fieldId: string, value: string) {
    const id = agent.id ?? ''
    if (!id) return
    const current = resolveAcpSetup(agent, profile)
    setups.edit(id, {
      setup_mode: current.setup_mode,
      managed: { ...current.managed, [fieldId]: value },
    })
  }

  function handleRefreshDirectRuntimeModels() {
    const agentId = selectedAgent?.id
    if (!agentId) return
    void queryClient.invalidateQueries({
      queryKey: agentKeys.models(resolvedTeamId, botId, agentId),
    })
  }

  const selectedProfile = selectedAgent ? profileFor(selectedAgent) : null
  const selectedRuntime = normalizeBotAgentRuntime(selectedAgent?.runtime)
  const selectedDirectRuntime = isDirectBotAgentRuntime(selectedRuntime) ? selectedRuntime : ''
  const selectedSetup =
    selectedAgent && selectedProfile ? resolveAcpSetup(selectedAgent, selectedProfile) : null

  return (
    <TargetScope prefix="bot.agents">
      {selectedAgent ? (
        <DetailSubView backLabel={m.bots_agent_title()} onBack={closeDetail}>
          <div className="space-y-5">
            <SettingsSection>
              <SettingsRow
                first
                label={m.common_name()}
                description={m.bots_agent_nameDescription()}
                stack="sm"
              >
                <Input
                  value={names.drafts[selectedId]?.value ?? botAgentName(selectedAgent)}
                  onValueChange={(value) => names.edit(selectedId, value)}
                  className="w-full @[420px]/settings-card:w-56"
                  aria-label={m.common_name()}
                  onBlur={handleSaveSelectedName}
                  onKeyDown={(event) => {
                    if (event.nativeEvent.isComposing || event.keyCode === 229) return
                    if (event.key === 'Enter') {
                      event.preventDefault()
                      handleSaveSelectedName()
                    }
                  }}
                />
              </SettingsRow>
            </SettingsSection>

            {selectedProfile && selectedSetup ? (
              <SettingsAcpDetail
                key={`${botId}:${selectedAgent.id}:${selectedProfile.id}`}
                profile={selectedProfile}
                setup={selectedSetup}
                onFieldChange={(fieldId, value) =>
                  handleAcpFieldChange(selectedAgent, selectedProfile, fieldId, value)
                }
                onCommit={() => {
                  void setups.commit(selectedId, (setup) =>
                    saveAgentEdit(selectedId, { metadata: withACPAgentForm(selectedAgent, setup) }))
                }}
              />
            ) : selectedDirectRuntime ? (
              <SettingsDirectAgentDetail
                key={`${botId}:${selectedAgent.id}:${selectedDirectRuntime}`}
                botId={botId}
                teamId={teamId}
                agent={selectedAgent}
                onAuthorized={handleRefreshDirectRuntimeModels}
                onMissingDependency={() => {
                  void ensureAgentDependency(selectedAgent)
                }}
              />
            ) : null}
          </div>
        </DetailSubView>
      ) : (
        <div className="space-y-5">
          <DefaultAgentSection
            botId={botId}
            teamId={teamId}
            agentsQuery={agentsQuery}
            profilesQuery={profilesQuery}
          />
          <SettingsSection
            title={m.bots_agent_title()}
            target="list"
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
          >
            {agents.length > 0 && (
              <SettingsRow
                label={m.bots_agent_add()}
                leading={<Plus size={16} strokeWidth={1.65} aria-hidden="true" />}
                onClick={() => setAddOpen(true)}
              />
            )}
            {agentsQuery.isLoading && agents.length === 0 ? (
              <>
                {[0, 1].map((index) => (
                  <SettingsRow key={index} first={index === 0} summary>
                    <Skeleton className="size-8 shrink-0 rounded-full" />
                    <div className="min-w-0 flex-1 space-y-1.5">
                      <Skeleton className="h-4 w-32 rounded-md" />
                      <Skeleton className="h-3 w-20 rounded-md" />
                    </div>
                    <Skeleton className="h-5 w-8 shrink-0 rounded-full" />
                  </SettingsRow>
                ))}
              </>
            ) : agentsQuery.isError && agents.length === 0 ? (
              <div className="p-3">
                <CalloutBanner
                  tone="danger"
                  title={m.common_loadFailed()}
                  description={
                    formatLocalizedApiError(agentsQuery.error, m.common_loadFailed(), { m }).message
                  }
                  details={<ErrorCorrelation error={agentsQuery.error} compact />}
                  action={
                    <Button
                      type="button"
                      variant="secondary"
                      size="xs"
                      onClick={() => {
                        void agentsQuery.refetch()
                      }}
                    >
                      {m.common_retry()}
                    </Button>
                  }
                />
              </div>
            ) : agents.length === 0 ? (
              <div className="flex flex-col items-center justify-center gap-3 px-4 py-6 text-center">
                <p className="text-[14px] text-ink-2">{m.bots_agent_emptyTitle()}</p>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
                  onClick={() => setAddOpen(true)}
                >
                  {m.bots_agent_add()}
                </Button>
              </div>
            ) : (
              agents.map((agent, index) => {
                const agentId = agent.id ?? ''
                const agentName = botAgentName(agent)
                const provider = botAgentProvider(agent)
                const busy = busyAgentIds.has(agentId)
                const checking = checkingAgentId === agentId && enableFlow.checking
                const needsConfig = agent.enabled !== false && agentNeedsConfig(agent)

                return (
                  <SettingsRow
                    key={agentId || index}
                    inset={index === 0 ? undefined : 'left-[58px]'}
                    summary
                  >
                    <button
                      type="button"
                      disabled={!agentId}
                      onClick={() => openAgent(agent)}
                      className="flex min-w-0 flex-1 items-center gap-3 rounded-lg text-left outline-none focus-visible:ring-2 focus-visible:ring-accent"
                    >
                      <span className="grid size-8 shrink-0 place-items-center rounded-lg border border-card-border bg-rail">
                        <AgentBrandIcon provider={provider} size={18} />
                      </span>
                      <span className="min-w-0 flex-1">
                        <span className="block truncate text-[14px] font-medium text-ink">
                          {agentName}
                        </span>
                        {(checking || needsConfig) && (
                          <span className="mt-0.5 flex flex-wrap items-center gap-1.5">
                            {checking && (
                              <span className="inline-flex items-center gap-1.5 text-[12px] text-ink-3">
                                <Spinner size="xs" />
                                <span>{m.bots_agent_dependencyChecking()}</span>
                              </span>
                            )}
                            {needsConfig && (
                              <Badge variant="warning" size="xs">
                                {m.bots_agent_statusNeedsConfig()}
                              </Badge>
                            )}
                          </span>
                        )}
                      </span>
                    </button>

                    <div className="flex shrink-0 items-center gap-1.5">
                      <IconButton
                        label={m.common_edit()}
                        size="xs"
                        quiet
                        disabled={!agentId}
                        onClick={() => openAgent(agent)}
                      >
                        <Settings size={14} strokeWidth={1.7} aria-hidden="true" />
                      </IconButton>

                      <ConfirmPopover
                        title={m.bots_agent_deleteTitle()}
                        description={m.bots_agent_deleteDescription({ name: agentName })}
                        cancelLabel={m.common_cancel()}
                        confirmLabel={m.common_delete()}
                        destructive
                        disabled={!agentId || busy}
                        onConfirm={() => handleDeleteAgent(agent)}
                        trigger={
                          <IconButton
                            label={m.common_delete()}
                            size="xs"
                            quiet
                            disabled={!agentId || busy}
                          >
                            <Trash2 size={13.5} strokeWidth={1.7} aria-hidden="true" />
                          </IconButton>
                        }
                      />

                      <Switch
                        checked={agent.enabled !== false}
                        disabled={!agentId || busy}
                        aria-label={agentName}
                        onCheckedChange={(checked) => {
                          void handleSetAgentEnabled(agent, checked)
                        }}
                      />
                    </div>
                  </SettingsRow>
                )
              })
            )}
          </SettingsSection>
        </div>
      )}

      <DependencyEnableFlowDialogs flow={enableFlow} onNavigateSettings={onNavigateSettings} />

      <AddBotAgentDialog
        open={addOpen && !agentsQuery.isLoading && !profilesQuery.isLoading}
        onOpenChange={setAddOpen}
        botId={botId}
        teamId={teamId}
        profiles={profiles}
        agents={agents}
        onCreated={(agent) => {
          void handleAgentCreated(agent)
        }}
      />
    </TargetScope>
  )
}
