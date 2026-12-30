import {
  BOT_AGENT_RUNTIME_ACP,
  BOT_AGENT_RUNTIME_CODEX,
  normalizedRuntimeType,
  type BotAgentRuntime,
} from '@memohai/core/chat-engine'
import { onlineManager } from '@tanstack/react-query'
import { useRouterState } from '@tanstack/react-router'
import { Lightbulb, Plus, Shield, Target, X } from 'lucide-react'
import { useEffect, useRef } from 'react'
import { toast } from 'sonner'
import {
  MenuLabel,
  MenuSeparator,
  cn,
  toolbarSelectClass,
  touchFeedback,
  useIsMobileViewport,
} from '@memohai/ui'
import {
  acpOptions,
  startAcpSession,
  useAcpSession,
  type AcpSetting,
  useBotAcpOptionsQuery,
  useBotAgentRuntimeControlsQuery,
  useBotAgentsQuery,
  currentWorkspaceSessionKey,
  parseMemohError,
  UserFacingError,
  useOpenExternalSessionMutation,
  useCurrentTeamId,
  useSessionControlsQuery,
  useChangeSessionModeMutation,
  UnverifiedSessionMode,
  sessionModes,
  useWorkspaceSessionKey,
  isGoalCommand,
  sessionCommands,
  verifySessionCommand,
  verifyTypedGoalResume,
  type SessionCommand,
  type SessionCommandTarget,
  type SessionControlTarget,
  type SessionRecord,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { AgentIdentityIcon, AgentMenuIcon, agentIdentity } from './AgentIdentityIcon'
import { ComposerTool, ToolItem } from './ComposerMenu'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'
import { botAgentProvider } from '@/shared/format/agent'
import { localizeRuntimeMode } from '@/shared/format/runtime-mode'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useChatRuntimeStore, type ComposerSelection } from '../runtime/chat-runtime-store'
import {
  externalAgentDraft,
  isExternalAgentRuntimeType,
  type CreatedExternalAgentSession,
} from '../external-agent/external-agent-controller'

export interface ExternalAgentModeOption {
  readonly id: string
  readonly name: string
  readonly description?: string
  readonly warning?: boolean
}

export interface ExternalAgentModelOption {
  readonly id: string
  readonly name: string
  readonly description?: string
}

export interface ExternalAgentEffortOption {
  readonly id: string
  readonly name: string
  readonly description?: string
}

export interface BotAgentEntry {
  readonly id: string
  readonly name: string
  readonly runtime: string
  readonly acpAgentId: string
}

function formatRuntimeDisplayName(runtime: string): string {
  const normalized = runtime.trim().toLowerCase()
  if (normalized === 'claude_code' || normalized === 'claude-code') return 'Claude Code'
  if (normalized === 'codex') return 'Codex'
  if (normalized === 'grok_build' || normalized === 'grok-build') return 'Grok Build'
  if (normalized === 'acp' || normalized === 'acp_agent') return 'ACP'
  return runtime.trim() || 'Agent'
}

export interface ExternalAgentModelBridge {
  readonly enabled: boolean
  readonly isAcp: boolean
  readonly botAgentId: string
  readonly preferredExternalModelId: string
  readonly acpModels: readonly ExternalAgentModelOption[]
  readonly acpEfforts: readonly ExternalAgentEffortOption[]
  readonly acpCurrentModelId: string
  readonly acpCurrentEffort: string
  readonly acpLoading: boolean
  readonly draftModelId: string
  readonly draftReasoningEffort: string
  readonly onSelectDraftModel: (modelId: string, reasoningEffort: string) => void
  readonly onSelectLiveAcpModel: (modelId: string, effort?: string) => void
}

export interface ExternalAgentControlsState {
  readonly commandTarget?: SessionCommandTarget
  readonly directCommands?: readonly SessionCommand[]
  readonly goalTarget?: SessionControlTarget
  readonly goalCommand?: SessionCommand
  readonly goalRequiresDefaultMode: boolean
  readonly verifyGoalTurn: (objective: string, signal: AbortSignal) => Promise<void>
  readonly enabledAgents: readonly BotAgentEntry[]
  readonly activeAgent: BotAgentEntry | null
  readonly activeAgentName: string
  readonly isExternalAgent: boolean
  readonly isAcp: boolean
  readonly draftError: string | null
  readonly canSwitchAgent: boolean
  readonly modes: readonly ExternalAgentModeOption[]
  readonly currentModeId: string
  readonly modeKind: 'permission' | 'session'
  readonly applyOnNextTurn: boolean
  readonly modeChanging: boolean
  readonly acpPreparing: boolean
  readonly acpNeedsSelection: boolean
  readonly modeUnverified: boolean
  readonly refreshMode: () => void
  readonly planModeSupported: boolean
  readonly planModeEnabled: boolean
  readonly acpCommandNames: readonly string[]
  readonly verifyAcpTurn?: () => Promise<boolean>
  readonly resetAcpSession?: () => void
  readonly shouldCreateViaRest: boolean
  readonly modelBridge: ExternalAgentModelBridge
  readonly selectDraftAgent: (agentId: string | null) => void
  readonly selectMode: (modeId: string) => Promise<boolean>
  readonly togglePlanMode: () => Promise<boolean>
  readonly onOpenAgentsSettings?: () => void
  readonly createFirstSession: (workdirId?: string) => Promise<CreatedExternalAgentSession>
}

export interface UseExternalAgentControlsOptions {
  readonly defaultAgentId?: string
  readonly defaultRuntime?: string
  readonly allowSessionControls: boolean
  readonly failedAcpTurnId?: string
  readonly scope: string
  readonly selection: ComposerSelection | null
  readonly onOpenAgentsSettings?: () => void
  readonly workdirId?: string
  readonly projectPath?: string
  readonly canExecute: boolean
  readonly botId: string
  readonly sessionId: string | null
  readonly viewId: string
  readonly isDraft: boolean
  readonly isMainDraft?: boolean
  readonly session?: SessionRecord | null
  readonly teamId?: string
}

export function useExternalAgentControls({
  defaultAgentId,
  defaultRuntime,
  allowSessionControls,
  failedAcpTurnId,
  scope: composerScope,
  selection,
  onOpenAgentsSettings,
  canExecute,
  workdirId,
  projectPath,
  botId,
  sessionId,
  viewId,
  isDraft,
  isMainDraft,
  session,
  teamId,
}: UseExternalAgentControlsOptions): ExternalAgentControlsState {
  const m = useMessages()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId
  const normalizedBotId = botId.trim()
  const normalizedSessionId = sessionId?.trim() || null

  const agentsQuery = useBotAgentsQuery(normalizedBotId, {
    enabled: Boolean(normalizedBotId && canExecute),
    teamId,
  })
  const createSessionMutation = useOpenExternalSessionMutation()

  const enabledAgents: BotAgentEntry[] = (agentsQuery.data?.items ?? [])
    .filter((item) => item.enabled !== false && Boolean(item.id?.trim()))
    .map((item) => {
      const runtime = item.runtime?.trim() || BOT_AGENT_RUNTIME_ACP
      const metadata = item.metadata ?? {}
      const acpAgentId = botAgentProvider(item)
        || (typeof metadata.acp_agent_id === 'string' && metadata.acp_agent_id.trim())
        || (typeof metadata.agent_id === 'string' && metadata.agent_id.trim())
        || ''
      return {
        id: item.id!.trim(),
        name: item.name?.trim() || formatRuntimeDisplayName(acpAgentId || runtime),
        runtime,
        acpAgentId,
      }
    })

  const updateSelection = useChatRuntimeStore(state => state.updateComposerSelection)

  const defaultBotAgentId = defaultAgentId?.trim() ?? ''
  const defaultExternal = isExternalAgentRuntimeType(defaultRuntime)
  const explicit = selection?.agentId !== undefined

  const effectiveDraftAgentId = explicit ? selection.agentId : defaultExternal ? defaultBotAgentId : null
  const needsExternal = isDraft && (explicit ? Boolean(effectiveDraftAgentId) : defaultExternal)

  const sessionRuntimeType = session ? normalizedRuntimeType(session) : 'model'
  const isExternalSession = Boolean(normalizedSessionId && isExternalAgentRuntimeType(sessionRuntimeType))
  const isAcpSession = Boolean(normalizedSessionId && sessionRuntimeType === 'acp_agent')
  const sessionBotAgentId = session?.bot_agent_id?.trim() ?? ''

  const activeAgent: BotAgentEntry | null = normalizedSessionId
    ? (isExternalSession
        ? (enabledAgents.find((item) => item.id === sessionBotAgentId) ?? {
            id: sessionBotAgentId,
            name: formatRuntimeDisplayName(
              (typeof session?.runtime_metadata?.acp_agent_id === 'string'
                ? session.runtime_metadata.acp_agent_id
                : '')
                || session?.runtime_type
                || 'Agent',
            ),
            runtime: isAcpSession ? BOT_AGENT_RUNTIME_ACP : (session?.runtime_type ?? 'acp'),
            acpAgentId:
              (typeof session?.runtime_metadata?.acp_agent_id === 'string'
                ? session.runtime_metadata.acp_agent_id.trim()
                : '')
              || sessionBotAgentId,
          })
        : null)
    : (canExecute && effectiveDraftAgentId
        ? enabledAgents.find((item) => item.id === effectiveDraftAgentId) ?? null
        : null)

  const isExternalAgent = Boolean(activeAgent)
  const isAcp = isExternalAgent
    && (normalizedSessionId ? isAcpSession : activeAgent?.runtime === BOT_AGENT_RUNTIME_ACP)

  const draftScopeKey = activeAgent?.id ?? 'memoh'
  const draftConfig = selection?.configs?.[draftScopeKey] ?? {
    modelId: '',
    reasoningEffort: '',
    permissionMode: '',
    planMode: false,
  }

  const acpOptionsQuery = useBotAcpOptionsQuery(
    normalizedBotId,
    {
      acp_agent_id: activeAgent?.acpAgentId || '',
      project_path: workdirId ? projectPath : undefined,
      model_id: draftConfig.modelId || undefined,
      bot_agent_id: activeAgent?.id || undefined,
    },
    {
      enabled: Boolean(normalizedBotId && !normalizedSessionId && isAcp && activeAgent?.acpAgentId && allowSessionControls
        && (!workdirId || projectPath)),
      teamId,
    },
  )

  const draftDirectControlsQuery = useBotAgentRuntimeControlsQuery(
    normalizedBotId,
    activeAgent?.id ?? '',
    {
      workdirId,
      enabled: Boolean(normalizedBotId && !normalizedSessionId && isExternalAgent && !isAcp && activeAgent?.id),
      teamId,
    },
  )

  const controlTarget: SessionControlTarget = {
    scope: useWorkspaceSessionKey(),
    teamId: resolvedTeamId,
    botId: normalizedBotId,
    sessionId: normalizedSessionId ?? '',
  }
  // A response may arrive after the user has left and reopened the same
  // draft. Cancel its HTTP work even if all identifiers match again.
  const draftRoute = useRouterState({ select: ({ location }) => location.href })
  const openingDraft = useRef<AbortController | null>(null)
  const pendingAcp = useRef<{ signal: AbortSignal; key: string; id: string } | null>(null)
  useEffect(() => {
    if (!activeAgent?.id || normalizedSessionId || !isDraft) return
    const controller = new AbortController()
    openingDraft.current = controller
    return () => controller.abort()
  }, [activeAgent?.id, activeAgent?.runtime, controlTarget.scope, draftRoute, isDraft, normalizedBotId, normalizedSessionId, resolvedTeamId, viewId])

  const canControl = allowSessionControls && isExternalSession && !isAcpSession && resolvedTeamId === activeTeamId
  const liveDirectControlsQuery = useSessionControlsQuery(controlTarget, canControl)

  const canControlAcp = allowSessionControls && isAcpSession && resolvedTeamId === activeTeamId
  const acp = useAcpSession(controlTarget, canControlAcp)
  const draftAcp = !normalizedSessionId && acpOptionsQuery.isSuccess ? acpOptions(acpOptionsQuery.data) : undefined
  const activeAcpSource = normalizedSessionId ? acp.data : draftAcp
  const acpNeedsSelection = normalizedSessionId
    ? Boolean(acp.data?.mismatch)
    : Boolean(draftAcp && (
        (draftConfig.permissionMode && !draftAcp.modes.some(item => item.id === draftConfig.permissionMode))
        || (draftConfig.reasoningEffort && !draftAcp.efforts.some(item => item.id === draftConfig.reasoningEffort))
      ))
  const directControls = normalizedSessionId
    ? canControl && liveDirectControlsQuery.isSuccess ? liveDirectControlsQuery.data : undefined
    : draftDirectControlsQuery.isSuccess ? draftDirectControlsQuery.data : undefined

  // Modes
  const modes: ExternalAgentModeOption[] = isAcp
    ? activeAcpSource?.modes ?? []
    : sessionModes(directControls, 'permission').map((item) => {
        const { name, description } = localizeRuntimeMode(item, m)
        return { id: item.id, name: name || item.id, description, warning: item.warning }
      })

  const serverCurrentModeId = isAcp
    ? (acp.data?.current ?? draftAcp?.mode ?? '')
    : (typeof directControls?.modes?.current_mode_id === 'string' ? directControls.modes.current_mode_id.trim() : '')
  const currentModeId = normalizedSessionId
    ? serverCurrentModeId
    : (draftConfig.permissionMode || serverCurrentModeId || modes[0]?.id || '')

  const applyOnNextTurn = isAcp
    ? Boolean(acp.data && acp.data.mode !== acp.data.current)
    : directControls?.modes?.apply_on_next_turn === true
  const planModes = sessionModes(directControls, 'plan')
  const planModeSupported = !isAcp && ['plan', 'default'].every(id => planModes.some(mode => mode.id === id))
  const serverPlanModeEnabled = directControls?.plan_mode?.current_mode_id === 'plan'
  const planModeEnabled = normalizedSessionId
    ? serverPlanModeEnabled
    : draftConfig.planMode

  // Direct agents advertise operations separately from model turns. ACP
  // supplies command names, while its mode selection belongs to the session.
  const directCommands = isExternalAgent && !isAcp && directControls
    ? sessionCommands(directControls.commands)
    : undefined
  const commandTarget = normalizedSessionId && directCommands
    ? { ...controlTarget, controlErrors: liveDirectControlsQuery.errorUpdateCount }
    : undefined
  const goalCommand = directCommands?.find(isGoalCommand)
  const isCodex = activeAgent?.runtime === BOT_AGENT_RUNTIME_CODEX
  const goalRequiresDefaultMode = directControls?.capabilities?.goal === true || isCodex

  async function verifyGoalTurn(objective: string, signal: AbortSignal) {
    if (!goalCommand) throw new UserFacingError(m.errors_runtime_control_command_unavailable())
    // A paused controls refetch would resume the send on reconnect, before
    // the normal send path has a chance to reject the offline submission.
    if (!onlineManager.isOnline() || navigator.onLine === false) {
      throw new UserFacingError(m.chat_offlineError())
    }
    if (isCodex && objective === 'resume') {
      if (!commandTarget) throw new UserFacingError(m.chat_goal_changed())
      return verifyTypedGoalResume(commandTarget, currentModeId, signal)
    }
    // Draft commands depend on the selected project. Once a session exists
    // only its own live command list is authoritative.
    const controls = commandTarget
      ? await verifySessionCommand(commandTarget, goalCommand, signal)
      : (await draftDirectControlsQuery.refetch({ throwOnError: true })).data
    if (!controls || (!commandTarget && controls.session_id) || !sessionCommands(controls.commands).some(isGoalCommand)) {
      throw new UserFacingError(m.errors_runtime_control_command_unavailable())
    }
    if (goalRequiresDefaultMode && controls.plan_mode?.current_mode_id?.trim().toLowerCase() === 'plan') {
      throw new UserFacingError(m.errors_runtime_control_goal_requires_default_mode())
    }
    const modes = controls.modes
    if (commandTarget ? (modes?.current_mode_id?.trim() ?? '') !== currentModeId
      : currentModeId && !modes?.available_modes?.some(mode => mode.id === currentModeId)) {
      throw new UserFacingError(m.errors_runtime_control_mode_unavailable())
    }
  }

  const acpCommandNames: string[] = isExternalAgent
    ? (isAcp
        ? (activeAcpSource?.commands ?? [])
        : (directCommands ?? []).map((cmd) => cmd.name))
    : []

  function selectDraftAgent(agentId: string | null) {
    if (normalizedSessionId) return
    updateSelection(composerScope, { agentId: agentId?.trim() || null })
  }

  function updateDraftConfig(patch: Partial<typeof draftConfig>) {
    updateSelection(composerScope, {
      configs: {
        ...selection?.configs,
        [draftScopeKey]: { ...draftConfig, ...patch },
      },
    })
  }

  // Cancel a preflight when leaving the view, including leave-and-return to
  // the same session. A dispatched write still needs a read from the server.
  const modeLifetime = useRef<AbortController | null>(null)
  useEffect(() => {
    if ((!canControl && !canControlAcp) || !normalizedSessionId) return
    const owner = new AbortController()
    modeLifetime.current = owner
    return () => owner.abort()
  }, [canControl, canControlAcp, controlTarget.scope, draftRoute, normalizedBotId, normalizedSessionId, resolvedTeamId, viewId])

  const changingMode = useRef<AbortSignal | null>(null)
  const { pending, mutation: saveMode } = useChangeSessionModeMutation(controlTarget)
  const saving = saveMode.variables
  const sameSession = canControl && saving?.scope === controlTarget.scope && saving.teamId === resolvedTeamId
    && saving.botId === normalizedBotId && saving.sessionId === normalizedSessionId
  const acpPreparing = isAcp && (isAcpSession ? acp.loading : acpOptionsQuery.isFetching)
  const modeChanging = isAcp ? acp.pending || acpPreparing : pending
  const modeError = (sameSession && saveMode.error) || liveDirectControlsQuery.error
  const modeUnverified = isAcp
    ? (isAcpSession ? acp.unavailable : !draftAcp && !acpPreparing)
    : canControl && modeError instanceof UnverifiedSessionMode

  async function verifyAcpTurn() {
    const signal = modeLifetime.current?.signal
    if (!signal || signal.aborted || changingMode.current === signal || !canControlAcp || modeChanging || modeUnverified) return false
    changingMode.current = signal
    try {
      const verified = await acp.verifyTurn(signal)
      const state = useChatRuntimeStore.getState()
      if (signal.aborted || state.activeBotId !== normalizedBotId || state.activeSessionId !== normalizedSessionId
        || state.focusedViewId !== viewId || currentWorkspaceSessionKey() !== controlTarget.scope) return false
      if (!verified) toastApiError(new UserFacingError(m.chat_acpTurnChanged()))
      else if (!state.wsConnected) toastApiError(new UserFacingError(m.chat_tools_userInputConnectionLost()))
      return verified && state.wsConnected
    } catch {
      // The query supplies the inline retry. A departed view must stay silent.
      return false
    } finally {
      if (changingMode.current === signal) changingMode.current = null
    }
  }

  async function resetAcpSession() {
    const signal = modeLifetime.current?.signal
    if (!signal || signal.aborted || changingMode.current === signal || !canControlAcp || modeChanging || !failedAcpTurnId) return
    changingMode.current = signal
    try {
      await acp.reset(failedAcpTurnId, signal)
      if (!signal.aborted && currentWorkspaceSessionKey() === controlTarget.scope) {
        toast.success(m.chat_externalAgent_resetSessionDone())
      }
    } catch (error) {
      if (!signal.aborted && currentWorkspaceSessionKey() === controlTarget.scope) {
        const known = lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
        toastApiError(new UserFacingError(known ?? m.chat_externalAgent_resetSessionFailed()))
      }
    } finally {
      if (changingMode.current === signal) changingMode.current = null
    }
  }

  async function changeAcp(setting: AcpSetting) {
    const signal = modeLifetime.current?.signal
    if (!signal || signal.aborted || changingMode.current === signal || !canControlAcp || modeChanging || modeUnverified) return false
    changingMode.current = signal
    try {
      await acp.change(setting, signal)
      return !signal.aborted
    } catch (error) {
      if (!signal.aborted && currentWorkspaceSessionKey() === controlTarget.scope) {
        const known = lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
        toastApiError(new UserFacingError(known ?? m.chat_acpChangeUnconfirmed()))
      }
      return false
    } finally {
      if (changingMode.current === signal) changingMode.current = null
    }
  }

  async function changeMode(kind: 'permission' | 'plan', id?: string) {
    const signal = modeLifetime.current?.signal
    if (!signal || signal.aborted || changingMode.current === signal || !canControl || modeChanging) return false
    changingMode.current = signal
    try {
      await saveMode.mutateAsync({
        ...controlTarget,
        controlErrors: liveDirectControlsQuery.errorUpdateCount,
        kind,
        signal,
        choice: id ? {
          id,
          permission: currentModeId,
          plan: directControls?.plan_mode?.current_mode_id ?? '',
          warning: kind === 'permission' && modes.some(mode => mode.id === id && mode.warning),
        } : undefined,
      })
      return !signal.aborted
    } catch (error) {
      if (!signal.aborted && currentWorkspaceSessionKey() === controlTarget.scope && !(error instanceof UnverifiedSessionMode)) {
        const known = lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
        toastApiError(error instanceof UserFacingError ? error : new UserFacingError(known ?? m.chat_runtimeModeReceipt()))
      }
      return false
    } finally {
      if (changingMode.current === signal) changingMode.current = null
    }
  }

  async function selectMode(modeId: string) {
    const trimmed = modeId.trim()
    if (!trimmed || modeChanging || modeUnverified || !modes.some(item => item.id === trimmed)) return false
    if (!normalizedSessionId) {
      updateDraftConfig({ permissionMode: trimmed })
      return true
    }
    if (!normalizedBotId) return false
    if (trimmed === currentModeId) return true
    return isAcpSession ? changeAcp({ mode: trimmed }) : changeMode('permission', trimmed)
  }

  async function togglePlanMode() {
    if (!planModeSupported || modeChanging || modeUnverified) return false
    if (!normalizedSessionId) {
      updateDraftConfig({ planMode: !planModeEnabled })
      return true
    }
    return changeMode('plan', planModeEnabled ? 'default' : 'plan')
  }

  async function createFirstSession(workdirId?: string): Promise<CreatedExternalAgentSession> {
    const signal = openingDraft.current?.signal
    if (!signal || !normalizedBotId || !activeAgent || normalizedSessionId) {
      throw new UserFacingError(m.chat_openExternalAgentFailed())
    }
    const current = () => {
      const state = useChatRuntimeStore.getState()
      return !signal.aborted && state.activeBotId === normalizedBotId && !state.activeSessionId && state.focusedViewId === viewId
    }
    const stage = externalAgentDraft({
      botAgentId: activeAgent.id,
      agentId: activeAgent.acpAgentId || activeAgent.id,
      runtime: activeAgent.runtime as BotAgentRuntime,
      acpModelId: draftConfig.modelId || undefined,
      acpReasoningEffort: draftConfig.reasoningEffort || undefined,
      permissionMode: draftConfig.permissionMode || undefined,
      planMode: draftConfig.planMode,
    })
    try {
      const isAcpStage = stage.runtime === BOT_AGENT_RUNTIME_ACP
      const runtimeType = isAcpStage ? 'acp_agent' : stage.runtime
      const runtimeMetadata: Record<string, unknown> = {
        ...(isAcpStage && !stage.botAgentId && stage.agentId ? { acp_agent_id: stage.agentId } : {}),
        ...(isAcpStage && stage.acpModelId ? { acp_model_id: stage.acpModelId } : {}),
        ...(isAcpStage && stage.acpReasoningEffort
          ? { acp_reasoning_effort: stage.acpReasoningEffort }
          : {}),
        ...(stage.permissionMode ? { permission_mode: stage.permissionMode } : {}),
        ...(stage.planMode ? { collaboration_mode: 'plan' } : {}),
      }
      const key = JSON.stringify([stage, workdirId])
      const pending = pendingAcp.current
      const session = await createSessionMutation.mutateAsync({
        botId: normalizedBotId,
        teamId: resolvedTeamId,
        scope: controlTarget.scope,
        signal,
        current,
        acp: isAcpStage ? {
          retrySessionId: pending?.signal === signal && pending.key === key ? pending.id : undefined,
          prepare: async (created) => {
            pendingAcp.current = { signal, key, id: created.id }
            await startAcpSession({ ...controlTarget, sessionId: created.id }, signal, created, stage)
            if (pendingAcp.current?.signal === signal) pendingAcp.current = null
          },
        } : undefined,
        body: {
          is_main: isMainDraft || undefined,
          bot_agent_id: stage.botAgentId || undefined,
          workdir_id: workdirId,
          type: 'chat',
          session_mode: 'chat',
          runtime_type: runtimeType,
          metadata: {},
          runtime_metadata: runtimeMetadata,
          ...(stage.acpModelId && !isAcpStage ? { preferred_chat_model_id: stage.acpModelId } : {}),
          ...(stage.acpReasoningEffort ? { preferred_reasoning_effort: stage.acpReasoningEffort } : {}),
        },
      })
      if (!current() || currentWorkspaceSessionKey() !== controlTarget.scope) {
        throw new UserFacingError(m.chat_externalSessionUnconfirmed())
      }
      return session
    } catch (error) {
      if (error instanceof UserFacingError) throw error
      const message = lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
      throw new UserFacingError(message ?? m.chat_externalSessionUnconfirmed())
    }
  }

  const acpModels: readonly ExternalAgentModelOption[] = activeAcpSource?.models ?? []
  const acpEfforts: readonly ExternalAgentEffortOption[] = activeAcpSource?.efforts ?? []
  const draftModelId = normalizedSessionId ? '' : draftConfig.modelId
  const draftReasoningEffort = normalizedSessionId ? '' : draftConfig.reasoningEffort

  return {
    enabledAgents: canExecute ? enabledAgents : [],
    activeAgent,
    directCommands,
    commandTarget,
    goalCommand,
    goalRequiresDefaultMode,
    verifyGoalTurn,
    goalTarget: normalizedSessionId && directControls?.capabilities?.goal === true ? controlTarget : undefined,
    activeAgentName: activeAgent ? activeAgent.name : m.chat_agentMemoh(),
    isExternalAgent,
    isAcp,
    onOpenAgentsSettings,
    draftError: needsExternal && !activeAgent
      ? !canExecute ? m.chat_defaultAgentNoWorkspaceExec()
        : agentsQuery.isLoading ? m.chat_defaultExternalAgentLoading()
          : explicit ? m.chat_externalAgent_agentNotFound() : m.chat_defaultAgentUnavailable()
      : null,
    canSwitchAgent: isDraft && !normalizedSessionId && Boolean(
      (canExecute && (enabledAgents.length || onOpenAgentsSettings)) || needsExternal,
    ),
    modes,
    currentModeId,
    modeKind: isAcp ? 'session' : 'permission',
    applyOnNextTurn,
    modeChanging,
    acpPreparing,
    acpNeedsSelection,
    modeUnverified,
    refreshMode: () => {
      if (!modeUnverified) return
      if (isAcpSession) acp.retry()
      else if (isAcp && allowSessionControls && acpOptionsQuery.isEnabled) void acpOptionsQuery.refetch()
      else if (modeError instanceof UnverifiedSessionMode) void changeMode(modeError.kind)
    },
    planModeSupported,
    planModeEnabled,
    acpCommandNames,
    verifyAcpTurn: isAcpSession ? verifyAcpTurn : undefined,
    resetAcpSession: canControlAcp && !modeChanging && failedAcpTurnId && acp.lastResetTurn !== failedAcpTurnId
      ? resetAcpSession : undefined,
    shouldCreateViaRest: !normalizedSessionId && isExternalAgent,
    modelBridge: {
      enabled: isExternalAgent,
      isAcp,
      botAgentId: activeAgent?.id ?? '',
      preferredExternalModelId: session?.preferred_external_model_id?.trim() ?? '',
      acpModels,
      acpEfforts,
      acpCurrentModelId: normalizedSessionId ? acp.data?.modelId ?? '' : draftModelId || draftAcp?.modelId || '',
      acpCurrentEffort: normalizedSessionId ? acp.data?.effort ?? '' : draftReasoningEffort || draftAcp?.effort || '',
      acpLoading: acpPreparing,
      draftModelId,
      draftReasoningEffort,
      onSelectDraftModel: (modelId, reasoningEffort) =>
        updateDraftConfig({ modelId, reasoningEffort }),
      onSelectLiveAcpModel: (model, effort) => { void changeAcp({ model, effort }) },
    },
    selectDraftAgent,
    selectMode,
    togglePlanMode,
    createFirstSession,
  }
}

export interface ExternalAgentControlBarProps {
  readonly modePicker: ReturnType<typeof useChatPicker>
  readonly controls: ExternalAgentControlsState
  readonly goalDraft: boolean
  readonly onToggleGoal: () => void
  readonly goalDisabled: boolean
  readonly unavailableModes?: readonly string[]
  readonly remoteFolder?: boolean
  readonly disabled?: boolean
}

export type AgentOptions = Omit<ExternalAgentControlBarProps, 'modePicker'>

export function useAgentChoices({ controls, goalDraft, goalDisabled, remoteFolder, unavailableModes, disabled }: AgentOptions) {
  const m = useMessages()
  const { isExternalAgent, modeKind, modes, modeChanging, currentModeId } = controls
  const showGoal = Boolean(controls.goalCommand) && !controls.modeUnverified
  const goalLabel = goalDraft ? m.chat_goal_cancelDraft() : m.chat_goal_description()
  const activeMode = modes.find((item) => item.id === currentModeId) ?? null
  const modeLabel = modeKind === 'session' ? m.chat_sessionMode() : m.chat_permissionMode()
  const agents = controls.enabledAgents.map(agent => ({
    id: agent.id,
    label: agent.name,
    identity: agentIdentity(agent),
    checked: controls.activeAgent?.id === agent.id,
    disabled: disabled || remoteFolder,
    run: () => controls.selectDraftAgent(agent.id),
  }))
  const modeChoices = modes.map(mode => {
    const unavailable = unavailableModes?.includes(mode.id)
    return {
      id: mode.id,
      label: mode.name,
      warning: mode.warning,
      checked: mode.id === currentModeId,
      disabled: disabled || modeChanging || unavailable,
      detail: unavailable ? m.chat_runtimeModeModelUnavailable() : mode.description,
      run: () => controls.selectMode(mode.id),
    }
  })
  return {
    agents, modeChoices, showGoal, goalLabel, activeMode, modeLabel,
    goalLocked: disabled || goalDisabled,
    showModes: isExternalAgent && !controls.modeUnverified && (modes.length > 0 || controls.planModeSupported),
  }
}

export function ExternalAgentControlBar(props: ExternalAgentControlBarProps) {
  const { modePicker, controls, goalDraft, onToggleGoal, remoteFolder, disabled = false } = props
  const { agents, modeChoices, showGoal, goalLabel, activeMode, modeLabel, goalLocked, showModes } = useAgentChoices(props)
  const m = useMessages()
  const {
    activeAgent,
    activeAgentName,
    isExternalAgent,
    canSwitchAgent,
    modes,
    currentModeId,
    applyOnNextTurn,
    modeChanging,
    planModeSupported,
    planModeEnabled,
  } = controls

  const isMobile = useIsMobileViewport()
  const [agentsOpen, setAgentsOpen] = useChatPicker('agent', isMobile)
  const [modesOpen, setModesOpen] = modePicker

  if (!canSwitchAgent && !isExternalAgent) return null

  const triggerHeight = 'h-8 text-[13px] max-md:h-(--phone-hit-target)'

  return (
    <div className={cn('flex min-w-0 max-w-full flex-wrap items-center gap-1 max-md:flex-col max-md:items-stretch max-md:gap-0', isExternalAgent && 'max-md:-order-1')}>
      {canSwitchAgent ? (
        <ComposerTool
          label={m.chat_agent()}
          value={activeAgentName}
          icon={<AgentIdentityIcon identity={agentIdentity(activeAgent)} size={isMobile ? 18 : 14} className="text-ink-3" />}
          disabled={disabled}
          open={agentsOpen}
          onOpenChange={setAgentsOpen}
          width="w-[220px]"
          className="max-w-[min(160px,100%)]"
        >
          {!isMobile && <MenuLabel>{m.chat_agent()}</MenuLabel>}
          <ToolItem
            className="group/agent"
            icon={<AgentMenuIcon identity={null} checked={!isExternalAgent} />}
            checked={!isExternalAgent}
            onClick={() => controls.selectDraftAgent(null)}
          >
            {m.chat_agentMemoh()}
          </ToolItem>
          {agents.map((agent) => (
            <ToolItem
              key={agent.id}
              className="group/agent"
              icon={<AgentMenuIcon identity={agent.identity} checked={agent.checked} />}
              disabled={agent.disabled}
              checked={agent.checked}
              onClick={agent.run}
            >
              <span className="truncate">{agent.label}</span>
            </ToolItem>
          ))}
          {remoteFolder && agents.length > 0 && (
            <MenuLabel>{m.chat_agentNativeFolderOnly()}</MenuLabel>
          )}
          {controls.onOpenAgentsSettings && (
            <>
              <MenuSeparator />
              <ToolItem icon={<Plus size={14} />} closeOnClick={!isMobile} onClick={controls.onOpenAgentsSettings}>
                {m.bots_agent_add()}
              </ToolItem>
            </>
          )}
        </ComposerTool>
      ) : isExternalAgent ? (
        <span
          className={cn(
            'inline-flex max-w-[160px] items-center gap-1.5 max-md:max-w-[34vw] rounded-full bg-rail px-2.5 text-[13px] font-medium text-ink-2 select-none',
            triggerHeight,
          )}
          title={activeAgentName}
        >
          <AgentIdentityIcon identity={agentIdentity(activeAgent)} size={13.5} className="text-ink-3" />
          <span className="truncate">{activeAgentName}</span>
        </span>
      ) : null}

      {showModes && (
        <ComposerTool
          label={modeLabel}
          value={modeChanging ? m.common_loading() : activeMode?.name || currentModeId || undefined}
          icon={
            <Shield
              size={isMobile ? 18 : 13.5}
              strokeWidth={1.7}
              className={cn('shrink-0', activeMode?.warning ? 'text-status-warning' : 'text-ink-3')}
              aria-hidden
            />
          }
          disabled={disabled || modeChanging}
          open={modesOpen}
          onOpenChange={setModesOpen}
          width="w-[280px]"
          className="max-w-[152px]"
        >
          {!isMobile && <MenuLabel>{modeLabel}</MenuLabel>}
          {applyOnNextTurn && <MenuLabel>{m.chat_runtimeModeNextTurn()}</MenuLabel>}
          {modeChoices.map((mode) => (
            <ToolItem
              key={mode.id}
              className="h-auto min-h-[34px] py-1.5"
              checked={mode.checked}
              disabled={mode.disabled}
              onClick={mode.run}
            >
              <span className="min-w-0 flex-1">
                <span className={cn('block truncate', mode.warning && 'text-status-warning')}>
                  {mode.label}
                </span>
                {mode.detail && (
                  <span className="block whitespace-normal text-[12px] text-ink-3">
                    {mode.detail}
                  </span>
                )}
              </span>
            </ToolItem>
          ))}
          {showGoal && (
            <ToolItem
              icon={<Target size={14} strokeWidth={1.7} aria-hidden="true" />}
              checked={goalDraft}
              disabled={goalLocked}
              onClick={onToggleGoal}
            >
              {goalLabel}
            </ToolItem>
          )}
          {planModeSupported && (
            <>
              {modes.length > 0 && <MenuSeparator />}
              <ToolItem
                icon={<Lightbulb size={14} strokeWidth={1.7} aria-hidden="true" />}
                checked={planModeEnabled}
                disabled={disabled || modeChanging}
                onClick={controls.togglePlanMode}
              >
                {planModeEnabled ? m.chat_planMode_disable() : m.chat_planMode_enable()}
              </ToolItem>
            </>
          )}
        </ComposerTool>
      )}

      {showGoal && (goalDraft || (!modes.length && !planModeSupported)) && (
        <button
          {...touchFeedback}
          type="button"
          disabled={goalLocked}
          aria-label={goalLabel}
          title={goalLabel}
          onClick={onToggleGoal}
          className={toolbarSelectClass()}
        >
          <Target size={14} strokeWidth={1.7} aria-hidden="true" />
          {m.chat_goal_label()}
          {goalDraft && <X size={12} strokeWidth={1.7} aria-hidden="true" />}
        </button>
      )}

      {isExternalAgent && !controls.modeUnverified && planModeSupported && planModeEnabled && (
        <button
          {...touchFeedback}
          type="button"
          disabled={disabled || modeChanging}
          aria-label={m.chat_planMode_disable()}
          title={m.chat_planMode_disable()}
          onClick={controls.togglePlanMode}
          className={cn(
            'inline-flex shrink-0 items-center gap-1 rounded-full border border-accent/40 bg-selected px-2.5 text-[13px] font-medium text-accent transition-colors duration-150 hover:bg-hover-layer disabled:opacity-50',
            triggerHeight,
          )}
        >
          <Lightbulb size={13.5} strokeWidth={1.75} aria-hidden="true" />
          <span>{m.chat_planMode_label()}</span>
          <X size={12} strokeWidth={1.8} aria-hidden="true" />
        </button>
      )}

      {isExternalAgent && !controls.modeUnverified && planModeSupported && !planModeEnabled && modes.length === 0 && (
        <button
          {...touchFeedback}
          type="button"
          disabled={disabled || modeChanging}
          aria-label={m.chat_planMode_enable()}
          title={m.chat_planMode_enable()}
          onClick={controls.togglePlanMode}
          className={toolbarSelectClass()}
        >
          <Lightbulb size={13.5} strokeWidth={1.7} className="shrink-0 text-ink-3" aria-hidden="true" />
          <span className="text-ink-2">{m.chat_planMode_label()}</span>
        </button>
      )}
    </div>
  )
}
