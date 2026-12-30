import { AgentIcon } from '@memohai/icon/ui'
import { Clock, MessageSquare } from 'lucide-react'
import {
  InlineLoadingRow,
  SearchableSelect,
  Select,
  SettingsRow,
  type SearchableSelectOption,
  type SelectOption,
} from '@memohai/ui'
import {
  useAcpProfilesQuery,
  useBotAcpOptionsQuery,
  useBotAgentsQuery,
  useBotSettingsQuery,
  useBotWorkdirsQuery,
  useModelsQuery,
  useProvidersQuery,
  useSessionsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { TargetLink } from '@/shared/targets'
import {
  ModelSelect,
  REASONING_EFFORT_DISABLE,
  formatReasoningEffortLabel,
  reconcileStoredEffort,
  selectableEfforts,
  type CustomReasoningOption,
  type ModelSelectItem,
  type ModelSelectProvider,
} from '@/shared/model-select'
import {
  botAgentName,
  botAgentProvider,
  isAgentRuntimeType,
  normalizeAgentID,
  normalizedRuntimeType,
  normalizedSessionMode,
  resolveSessionDisplayTitle,
  sessionAgentProvider,
  sessionRuntimeForAgent,
  type ScheduleExecutionForm,
  type SessionLike,
} from './schedule-runtime'

const TARGET_SESSION_MODES = ['chat', 'schedule']
const EXTERNAL_AGENT_PROVIDER_ID = '__external_agents__'
const EXTERNAL_AGENT_VALUE_PREFIX = 'agent:'
const NO_PROVIDERS: readonly ModelSelectProvider[] = []

export interface ScheduleExecutionFieldsProps {
  readonly botId: string
  readonly teamId?: string
  readonly form: ScheduleExecutionForm
  readonly submitted?: boolean
  readonly onPatch: (patch: Partial<ScheduleExecutionForm>) => void
  readonly onBeforeNavigate?: () => void
}

export function ScheduleExecutionFields({
  botId,
  teamId,
  form,
  submitted = false,
  onPatch,
  onBeforeNavigate,
}: ScheduleExecutionFieldsProps) {
  const m = useMessages()
  const modelsQuery = useModelsQuery({ teamId })
  const providersQuery = useProvidersQuery({ teamId })
  const acpProfilesQuery = useAcpProfilesQuery({ teamId })
  const botAgentsQuery = useBotAgentsQuery(botId, { teamId })
  const settingsQuery = useBotSettingsQuery(botId, undefined, { teamId })
  const workdirsQuery = useBotWorkdirsQuery(botId, undefined, { teamId })
  const sessionsQuery = useSessionsQuery(
    botId,
    { limit: 200 },
    { enabled: form.runTarget === 'existing_session', teamId },
  )

  const chatModels = (modelsQuery.data ?? []).filter(
    (item) => item.type === 'chat' && item.enable !== false,
  )
  const providers = providersQuery.data ?? []
  const acpProfiles = acpProfilesQuery.data?.items ?? []
  const botAgents = botAgentsQuery.data?.items ?? []
  const enabledAgents = botAgents.filter((agent) => agent.enabled !== false && Boolean(agent.id))
  const allWorkdirs = workdirsQuery.data?.workdirs ?? []

  const botDefaultModelId =
    settingsQuery.data !== undefined ? (settingsQuery.data.chat_model_id?.trim() ?? '') : undefined

  const liveWorkdirs = allWorkdirs.filter((wd) => !wd.archived && Boolean(wd.id))
  const selectableWorkdirs = isAgentRuntimeType(form.runtimeType)
    ? liveWorkdirs.filter((wd) => wd.target_kind !== 'remote')
    : liveWorkdirs

  const listedSessions = (sessionsQuery.data?.items ?? []).filter((session) =>
    TARGET_SESSION_MODES.includes(normalizedSessionMode(session)),
  )

  const selectedSession: SessionLike | null =
    listedSessions.find((session) => session.id === form.targetSessionId) ?? null

  const selectedSessionRuntime = selectedSession ? normalizedRuntimeType(selectedSession) : ''
  const selectedSessionIsAcp = Boolean(selectedSession && selectedSessionRuntime === 'acp_agent')
  const selectedSessionIsExternalAgent = Boolean(
    selectedSession && isAgentRuntimeType(selectedSessionRuntime),
  )

  const selectedSessionAgentId =
    selectedSessionIsAcp && selectedSession
      ? sessionAgentProvider(selectedSessionRuntime, selectedSession, botAgents)
      : ''

  const selectedSessionSummary = (() => {
    if (!selectedSession) return ''
    if (selectedSessionIsExternalAgent) {
      const botAgent = botAgents.find((agent) => agent.id === selectedSession.bot_agent_id)
      const profile = acpProfiles.find(
        (item) => normalizeAgentID(item.id) === selectedSessionAgentId,
      )
      const agentLabel = botAgent
        ? botAgentName(botAgent)
        : profile?.display_name || selectedSessionAgentId || m.chat_sessionTypeACPAgent()
      return m.bots_schedule_execution_sessionRuntimeAgent({ agent: agentLabel })
    }
    return m.bots_schedule_execution_sessionRuntimeNative()
  })()

  const externalAgentInPlay =
    form.runTarget === 'new_session'
      ? isAgentRuntimeType(form.runtimeType)
      : selectedSessionIsExternalAgent

  const acpAgentInPlay =
    form.runTarget === 'new_session' ? form.runtimeType === 'acp_agent' : selectedSessionIsAcp

  const activeAgentId =
    form.runTarget === 'new_session' ? form.acpAgentId : selectedSessionAgentId
  const activeBotAgentId = form.runTarget === 'new_session' ? form.botAgentId : ''

  const acpOptionsQuery = useBotAcpOptionsQuery(
    botId,
    {
      acp_agent_id: activeAgentId,
      bot_agent_id: activeBotAgentId || undefined,
    },
    {
      enabled: Boolean(activeAgentId && acpAgentInPlay),
      teamId,
    },
  )

  const modelRequired =
    form.runTarget === 'new_session'
    && botDefaultModelId !== undefined
    && botDefaultModelId === ''
    && !externalAgentInPlay

  const newSessionPlaceholder = modelRequired
    ? m.bots_schedule_execution_pickModel()
    : m.bots_schedule_execution_botDefault()

  const modelHelp = !modelRequired
    ? undefined
    : chatModels.length === 0 ? (
        <span>
          {m.bots_schedule_execution_noModelAvailable()}{' '}
          <TargetLink
            targetKey="settings.providers"
            onBeforeNavigate={onBeforeNavigate}
          >
            {m.targets_actions_addChatModel()}
          </TargetLink>
        </span>
      ) : (
        <span>
          {m.bots_schedule_execution_noBotDefaultModel()}{' '}
          <TargetLink
            targetKey="bot.model.chat-model"
            onBeforeNavigate={onBeforeNavigate}
          >
            {m.targets_actions_chooseChatModel()}
          </TargetLink>
        </span>
      )

  const firstChatModelId = chatModels[0]?.id ?? ''
  const effectiveModelId = form.modelId || (modelRequired ? firstChatModelId : '')

  const runtimePickerModels: ModelSelectItem[] = [
    ...chatModels,
    ...enabledAgents.flatMap<ModelSelectItem>((agent) => {
      const id = agent.id?.trim() ?? ''
      if (!id) return []
      return [
        {
          id: `${EXTERNAL_AGENT_VALUE_PREFIX}${id}`,
          model_id: id,
          name: botAgentName(agent),
          provider_id: EXTERNAL_AGENT_PROVIDER_ID,
          type: 'chat',
        },
      ]
    }),
  ]

  const runtimePickerProviders: ModelSelectProvider[] = [
    ...providers,
    { id: EXTERNAL_AGENT_PROVIDER_ID, name: m.bots_schedule_execution_externalAgents() },
  ]

  const runtimeModelValue =
    isAgentRuntimeType(form.runtimeType) && form.botAgentId
      ? `${EXTERNAL_AGENT_VALUE_PREFIX}${form.botAgentId}`
      : effectiveModelId

  const acpPickerModels: ModelSelectItem[] = (
    acpOptionsQuery.data?.models?.available_models ?? []
  ).flatMap<ModelSelectItem>((model) => {
    const id = model.id?.trim() ?? ''
    if (!id) return []
    return [
      {
        id,
        model_id: id,
        name: model.name?.trim() || id,
        provider_id: '',
        type: 'chat',
        config: { description: model.description?.trim() || undefined },
      },
    ]
  })

  const nativeModel =
    !externalAgentInPlay && effectiveModelId
      ? chatModels.find((item) => item.id === effectiveModelId)
      : undefined
  const nativeReasoning = nativeModel?.reasoning ?? null
  const nativeEffortTiers = selectableEfforts(nativeReasoning)
  const nativeReasoningOptions: CustomReasoningOption[] = nativeEffortTiers.map((effort) => ({
    value: effort,
    label: formatReasoningEffortLabel(effort, m),
  }))

  const acpReasoningOptions: CustomReasoningOption[] = (
    acpOptionsQuery.data?.reasoning?.available_efforts ?? []
  ).flatMap((effort) => {
    const value = effort.id?.trim() ?? ''
    if (!value) return []
    return [
      {
        value,
        label: effort.name?.trim() || value,
        description: effort.description?.trim() || undefined,
      },
    ]
  })

  const nativeAllowedEfforts = nativeReasoningOptions.map((o) => o.value)
  const effectiveNativeReasoningEffort =
    nativeAllowedEfforts.length === 0
      ? form.reasoningEffort
      : form.reasoningEffort && nativeAllowedEfforts.includes(form.reasoningEffort)
        ? form.reasoningEffort
        : reconcileStoredEffort(form.reasoningEffort ?? '', nativeReasoning)
          || REASONING_EFFORT_DISABLE

  const acpAllowedEfforts = acpReasoningOptions.map((o) => o.value)
  const acpCurrentEffort = acpOptionsQuery.data?.reasoning?.current_effort?.trim() ?? ''
  const effectiveAcpReasoningEffort =
    !acpAgentInPlay || acpAllowedEfforts.length === 0
      ? form.reasoningEffort
      : form.reasoningEffort && acpAllowedEfforts.includes(form.reasoningEffort)
        ? form.reasoningEffort
        : acpAllowedEfforts.includes(acpCurrentEffort)
          ? acpCurrentEffort
          : (acpAllowedEfforts[0] ?? '')

  // Build session picker options grouped by workdir / recents matching 1.0 session-select.
  const sessionOptions: SearchableSelectOption<string>[] = (() => {
    const nameById = new Map(
      allWorkdirs.flatMap((wd) => (wd.id ? [[wd.id, wd.name ?? ''] as const] : [])),
    )
    const buckets = new Map<string, SessionLike[]>([['', []]])
    for (const wd of allWorkdirs) {
      if (wd.id && !wd.archived) buckets.set(wd.id, [])
    }
    for (const session of listedSessions) {
      const key = (session.workdir_id ?? '').trim()
      const existing = buckets.get(key)
      if (existing) existing.push(session)
      else buckets.set(key, [session])
    }

    const nonEmptyGroups = [...buckets].filter(([, items]) => items.length > 0)
    const hasFolders = nonEmptyGroups.some(([key]) => key !== '')
    const out: SearchableSelectOption<string>[] = []

    for (const [key, items] of nonEmptyGroups) {
      const groupLabel =
        key === ''
          ? hasFolders
            ? m.chat_recents()
            : ''
          : nameById.get(key) || m.chat_folderUnavailable()

      for (const session of items) {
        const id = session.id ?? ''
        if (!id) continue
        const label = resolveSessionDisplayTitle(session, m)
        const mode = normalizedSessionMode(session)
        const runtime = normalizedRuntimeType(session)
        const icon =
          mode === 'schedule' ? (
            <Clock size={13.5} strokeWidth={1.7} aria-hidden="true" />
          ) : isAgentRuntimeType(runtime) ? (
            <AgentIcon size={13.5} aria-hidden="true" />
          ) : (
            <MessageSquare size={13.5} strokeWidth={1.7} aria-hidden="true" />
          )
        out.push({
          value: id,
          label,
          icon,
          group: key || '__recents__',
          groupLabel,
          keywords: [label, groupLabel, id],
        })
      }
    }
    return out
  })()

  const runTargetOptions: SelectOption<'new_session' | 'existing_session'>[] = [
    { value: 'new_session', label: m.bots_schedule_execution_newSession() },
    { value: 'existing_session', label: m.bots_schedule_execution_existingSession() },
  ]

  const workdirOptions: SelectOption<string>[] = [
    { value: 'default', label: m.bots_schedule_execution_noWorkdir() },
    ...selectableWorkdirs
      .filter((wd): wd is typeof wd & { id: string } => Boolean(wd.id))
      .map((wd) => ({
        value: wd.id,
        label: wd.path ? `${wd.name || wd.id} (${wd.path})` : wd.name || wd.id,
      })),
  ]

  function handleRunTargetChange(next: 'new_session' | 'existing_session') {
    if (next === form.runTarget) return
    onPatch({
      runTarget: next,
      targetSessionId: '',
      runtimeType: '',
      botAgentId: '',
      acpAgentId: '',
      modelId: '',
      acpModelId: '',
      reasoningEffort: '',
      workdirId: '',
    })
  }

  function handleSessionChange(nextSessionId: string) {
    onPatch({
      targetSessionId: nextSessionId,
      modelId: '',
      acpModelId: '',
      reasoningEffort: '',
    })
  }

  function handleRuntimeChange(nextValue: string) {
    if (nextValue.startsWith(EXTERNAL_AGENT_VALUE_PREFIX)) {
      const botAgentId = nextValue.slice(EXTERNAL_AGENT_VALUE_PREFIX.length)
      const agent = enabledAgents.find((item) => item.id === botAgentId)
      const runtimeType = sessionRuntimeForAgent(agent)
      const nextWorkdirs = liveWorkdirs.filter((wd) => wd.target_kind !== 'remote')
      const keepWorkdir = nextWorkdirs.some((wd) => wd.id === form.workdirId)
      onPatch({
        runtimeType,
        botAgentId,
        acpAgentId: runtimeType === 'acp_agent' ? botAgentProvider(agent) : '',
        modelId: '',
        acpModelId: '',
        reasoningEffort: '',
        workdirId: keepWorkdir ? form.workdirId : '',
      })
      return
    }

    const picked = chatModels.find((item) => item.id === nextValue)
    const tiers = selectableEfforts(picked?.reasoning)
    const nextEffort =
      tiers.length > 0
        ? reconcileStoredEffort('', picked?.reasoning) || REASONING_EFFORT_DISABLE
        : ''
    onPatch({
      runtimeType: '',
      botAgentId: '',
      acpAgentId: '',
      modelId: nextValue,
      acpModelId: '',
      reasoningEffort: nextEffort,
    })
  }

  function handleNativeModelChange(nextModelId: string) {
    const picked = chatModels.find((item) => item.id === nextModelId)
    const tiers = selectableEfforts(picked?.reasoning)
    const nextEffort =
      tiers.length > 0
        ? reconcileStoredEffort('', picked?.reasoning) || REASONING_EFFORT_DISABLE
        : ''
    onPatch({
      modelId: nextModelId,
      reasoningEffort: nextEffort,
    })
  }

  const acpErrorMessage = acpOptionsQuery.error
    ? formatLocalizedApiError(
        acpOptionsQuery.error,
        m.bots_schedule_execution_agentModelsFailed(),
        { m },
      ).message
    : ''

  return (
    <>
      <SettingsRow first label={m.bots_schedule_execution_runsIn()} stack="sm">
        <div className="w-full sm:w-56">
          <Select
            variant="field"
            label={m.bots_schedule_execution_runsIn()}
            value={form.runTarget}
            options={runTargetOptions}
            onValueChange={handleRunTargetChange}
            width="w-[240px]"
          />
        </div>
      </SettingsRow>

      {form.runTarget === 'existing_session' && (
        <SettingsRow label={m.bots_schedule_execution_session()} stack="sm" align="start">
          <div className="w-full space-y-1.5 sm:w-56">
            <SearchableSelect
              options={sessionOptions}
              value={form.targetSessionId}
              onValueChange={handleSessionChange}
              invalid={submitted && !form.targetSessionId}
              placeholder={
                form.targetSessionId && sessionsQuery.isLoading
                  ? m.common_loading()
                  : m.bots_schedule_execution_sessionPlaceholder()
              }
              searchPlaceholder={m.chat_searchSessionPlaceholder()}
              emptyText={sessionsQuery.isLoading ? m.common_loading() : m.chat_noSearchResults()}
              align="end"
              aria-label={m.bots_schedule_execution_session()}
            />
            {selectedSession && (
              <p className="text-[12px] leading-relaxed text-ink-3">{selectedSessionSummary}</p>
            )}
          </div>
        </SettingsRow>
      )}

      <SettingsRow
        label={m.bots_schedule_execution_model()}
        description={modelHelp}
        stack="sm"
        align="start"
      >
        <div className="w-full space-y-2 sm:w-56">
          {form.runTarget === 'new_session' ? (
            <ModelSelect
              value={runtimeModelValue}
              onValueChange={handleRuntimeChange}
              models={runtimePickerModels}
              providers={runtimePickerProviders}
              modelType="chat"
              teamId={teamId}
              invalid={submitted && modelRequired && !effectiveModelId}
              placeholder={newSessionPlaceholder}
              noneLabel={modelRequired ? undefined : m.bots_schedule_execution_botDefault()}
              showReasoning={!acpAgentInPlay && nativeReasoningOptions.length > 0}
              reasoningEffort={effectiveNativeReasoningEffort}
              onReasoningEffortChange={(effort) =>
                onPatch({
                  ...(modelRequired && !form.modelId && effectiveModelId
                    ? { modelId: effectiveModelId }
                    : {}),
                  reasoningEffort: effort,
                })
              }
              reasoningOptions={nativeReasoningOptions}
              popoverAlign="end"
              aria-label={m.bots_schedule_execution_model()}
            />
          ) : !selectedSessionIsExternalAgent ? (
            <ModelSelect
              value={form.modelId}
              onValueChange={handleNativeModelChange}
              models={chatModels}
              providers={providers}
              modelType="chat"
              teamId={teamId}
              placeholder={m.bots_schedule_execution_sessionDefault()}
              noneLabel={m.bots_schedule_execution_sessionDefault()}
              showReasoning={nativeReasoningOptions.length > 0}
              reasoningEffort={effectiveNativeReasoningEffort}
              onReasoningEffortChange={(effort) => onPatch({ reasoningEffort: effort })}
              reasoningOptions={nativeReasoningOptions}
              popoverAlign="end"
              aria-label={m.bots_schedule_execution_model()}
            />
          ) : !selectedSessionIsAcp ? (
            <p className="py-2 text-[12.5px] text-ink-3">
              {m.bots_schedule_execution_agentDefaultModel()}
            </p>
          ) : null}

          {acpAgentInPlay && (
            <>
              {acpOptionsQuery.isLoading ? (
                <InlineLoadingRow size="sm">
                  {m.bots_schedule_execution_loadingAgentModels()}
                </InlineLoadingRow>
              ) : acpOptionsQuery.isError ? (
                <div className="space-y-1">
                  <p className="text-[12px] leading-snug text-danger">{acpErrorMessage}</p>
                  <ErrorCorrelation error={acpOptionsQuery.error} compact />
                </div>
              ) : acpOptionsQuery.data ? (
                <ModelSelect
                  value={form.acpModelId}
                  onValueChange={(next) => onPatch({ acpModelId: next })}
                  models={acpPickerModels}
                  providers={NO_PROVIDERS}
                  modelType="chat"
                  teamId={teamId}
                  placeholder={m.bots_schedule_execution_agentDefaultModel()}
                  noneLabel={m.bots_schedule_execution_agentDefaultModel()}
                  showReasoning={acpReasoningOptions.length > 0}
                  reasoningEffort={effectiveAcpReasoningEffort}
                  onReasoningEffortChange={(effort) => onPatch({ reasoningEffort: effort })}
                  reasoningOptions={acpReasoningOptions}
                  popoverAlign="end"
                  aria-label={m.bots_schedule_execution_agentDefaultModel()}
                />
              ) : null}
            </>
          )}
        </div>
      </SettingsRow>

      {form.runTarget === 'new_session' && selectableWorkdirs.length > 0 && (
        <SettingsRow label={m.bots_schedule_execution_workdir()} stack="sm">
          <div className="w-full sm:w-56">
            <Select
              variant="field"
              label={m.bots_schedule_execution_workdir()}
              value={form.workdirId || 'default'}
              options={workdirOptions}
              onValueChange={(next) => onPatch({ workdirId: next === 'default' ? '' : next })}
              width="w-[260px]"
            />
          </div>
        </SettingsRow>
      )}
    </>
  )
}
