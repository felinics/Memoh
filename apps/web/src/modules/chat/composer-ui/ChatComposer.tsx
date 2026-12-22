import {
  createInvocationId,
  isRuntimeRunActive,
  type RequestedSkillSelection,
  type TranscriptController,
} from '@memohai/core/chat-engine'
import { ArrowUp, Check, Folder, Monitor, RotateCw, SlidersHorizontal, Square, X } from 'lucide-react'
import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
  type ClipboardEvent,
  type DragEvent,
  type KeyboardEvent,
  type ReactNode,
} from 'react'
import { useRouter } from '@tanstack/react-router'
import { create } from 'zustand'
import {
  ConfirmDialog,
  Button,
  IconButton,
  SolidDangerIcon,
  Spinner,
  Textarea,
  cn,
  composerSurfaceClass,
  useIsMobileViewport,
  touchFeedback,
} from '@memohai/ui'
import {
  useBotSkillsCatalogQuery,
  type PreferencesScope,
  useUserPreferences,
  UserFacingError,
  useRunSessionCommandMutation,
  type SessionCommand,
  verifyGoalResume,
  type SessionGoal,
  type BotSummary,
} from '@/data'
import { useMessages, type Messages } from '@/infra/i18n'
import { hasMobileInteraction } from '@/infra/mobile-native-bridge'
import { isNativeMobile } from '@/infra/native-mobile'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { TargetLinkedText, type TargetLinkMatchRule } from '@/shared/targets'
import { parseSlashCommand, resolveCommandScopeKey } from '../composer/commands'
import { composerLocalQuickActionID } from '../composer/runtime-commands'
import { droppedChatFiles, useComposerAttachments } from '../composer/useComposerAttachments'
import { takeOnboardingMessage, useComposerDrafts } from '../composer/useComposerDrafts'
import { hasVisiblePortalledOverlay, useComposerFocusController } from '../composer/useComposerFocusController'
import {
  useComposerPrefill,
  type ComposerPrefillRequest,
} from '../composer/useComposerPrefill'
import {
  VOICE_BAR_ACTIVE_LEVEL,
  VOICE_BAR_MAX_PX,
  useVoiceInput,
} from '../composer/useVoiceInput'
import { resolveComposerSubmitMode } from '../queue/session-queue-submission'
import { findLatestPendingPrompt } from '../prompts/pending-prompts'
import { DRAFT_SESSION_KEY, useChatRuntimeStore } from '../runtime/chat-runtime-store'
import type { ChatRuntimeHost } from '../runtime/runtime-host'
import { playSendButtonSpring, useSendFlight } from '../transcript'
import { AgentIdentityIcon, agentIdentity } from './AgentIdentityIcon'
import { AttachmentStrip } from './AttachmentStrip'
import { RuntimeGoalBar } from './RuntimeGoalBar'
import { SessionCommandNotice } from './SessionCommandNotice'
import { getIosComposer, type NativeEditor } from './IosComposer'
import { IosChatInput } from './IosChatInput'
import { ComposerMenu } from './ComposerMenu'
import { ComposerQueueBar } from './ComposerQueueBar'
import { ComposerWorkspace, type ComposerWorkspaceState } from './ComposerWorkspace'
import { ComposerSkills, ContextUsageRing } from './ComposerContextRow'
import {
  ExternalAgentControlBar,
  type ExternalAgentControlsState,
} from './ExternalAgentControlBar'
import { ModelSelector } from './ModelSelector'
import { PlusMenu } from './PlusMenu'
import { SingleBotPicker } from './SingleBotPicker'
import {
  SlashCommandPopover,
  buildSlashCommandItems,
  extractSlashQuery,
  filterSlashCommandItems,
  type SlashCommandItem,
} from './SlashCommandPopover'
import type { ChatModelSelection } from './useChatModelSelection'
import type { SendChatAction } from './useSendChatAction'
import { WelcomeStarterPrompts } from './WelcomeStarterPrompts'
import './composer.css'

interface ComposerPrefillStoreState {
  readonly request: ComposerPrefillRequest | null
  readonly enqueue: (
    request: Omit<ComposerPrefillRequest, 'requestId'> & { readonly requestId?: string },
  ) => string
  readonly consume: (requestId: string) => void
}

export const useComposerPrefillStore = create<ComposerPrefillStoreState>((set) => ({
  request: null,
  enqueue: (input) => {
    const requestId = input.requestId?.trim() || createInvocationId()
    set({
      request: {
        ...input,
        requestId,
      },
    })
    return requestId
  },
  consume: (requestId) =>
    set((state) => (state.request?.requestId === requestId ? { request: null } : state)),
}))

export function queueComposerPrefill(
  input: Omit<ComposerPrefillRequest, 'requestId'> & { readonly requestId?: string },
): string {
  return useComposerPrefillStore.getState().enqueue(input)
}

const STOP_AFTER_SEND_GUARD_MS = 350

export interface ChatComposerProps {
  readonly effectiveBotId: string
  readonly normalizedSessionId: string | null
  readonly workspace: ComposerWorkspaceState
  readonly scopeError?: string | null
  readonly isDraft: boolean
  readonly availableBots: readonly BotSummary[]
  readonly onSelectBot?: (botId: string) => void
  readonly contextModelId: string
  readonly modelSelection: ChatModelSelection
  readonly sendAction: SendChatAction
  readonly externalAgentControls: ExternalAgentControlsState
  readonly host: ChatRuntimeHost
  readonly transcript: TranscriptController | null
  readonly tabId: string
  readonly teamId?: string
  readonly draftScope: PreferencesScope
  readonly welcome: boolean
  /** Replaces the default welcome heading. */
  readonly welcomeHeader?: ReactNode
  readonly isMainSession: boolean
  readonly allowOnboardingMessage?: boolean
  readonly children?: ReactNode
  readonly disabled?: boolean
  readonly showStarterPrompts?: boolean
  readonly isStreaming: boolean
  readonly onNewSession?: () => void
  readonly onOpenAppsSettings?: () => void
  readonly onOpenModelSettings?: () => void
  readonly onBeforeSend?: () => void
}

function buildErrorBannerTargetRules(params: {
  m: Messages
  botHandle?: string
  onOpenModelSettings?: () => void
  onOpenAppsSettings?: () => void
}): readonly TargetLinkMatchRule[] {
  const { m, botHandle, onOpenModelSettings, onOpenAppsSettings } = params
  const botParams = botHandle ? { handle: botHandle } : undefined
  return [
    {
      phrase: m.targets_inlinePhrase_botModelPrompt(),
      target: 'bot.model.chat-model',
      params: botParams,
      onFallbackClick: onOpenModelSettings,
    },
    {
      phrase: m.targets_inlinePhrase_agentSetup(),
      target: 'bot.agents.list',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_agentCommand(),
      target: 'bot.agents.list',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_agentSettings(),
      target: 'bot.agents.list',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_botDependencies(),
      target: 'bot.apps.installed',
      params: botParams,
      onFallbackClick: onOpenAppsSettings,
    },
    {
      phrase: m.targets_inlinePhrase_containerWorkspace(),
      target: 'bot.container.runtime',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_botSkills(),
      target: 'bot.skills.skills',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_networkProvider(),
      target: 'bot.model.context',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_webAccess(),
      target: 'settings.providers.capabilities',
    },
    {
      phrase: m.targets_inlinePhrase_hookConfig(),
      target: 'bot.schedules.hooks',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_connectedAccounts(),
      target: 'settings.account.connected-accounts',
    },
    {
      phrase: m.targets_inlinePhrase_botWorkspacePage(),
      target: 'bot.container.runtime',
      params: botParams,
    },
    {
      phrase: m.targets_inlinePhrase_switchModels(),
      target: 'bot.model.chat-model',
      params: botParams,
      onFallbackClick: onOpenModelSettings,
    },
    {
      phrase: m.targets_inlinePhrase_botSettingsTitle(),
      target: 'bot.model.chat-model',
      params: botParams,
      onFallbackClick: onOpenModelSettings,
    },
    {
      phrase: m.targets_inlinePhrase_botSettings(),
      target: 'bot.model.chat-model',
      params: botParams,
      onFallbackClick: onOpenModelSettings,
    },
  ]
}

async function runComposerSubmit(params: {
  send: () => Promise<void>
  onSuccess: () => void
  onError: () => void
  onFinally: () => void
}): Promise<void> {
  try {
    await params.send()
    params.onSuccess()
  } catch {
    params.onError()
  } finally {
    params.onFinally()
  }
}

function VoiceWaveformGlyph() {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="2.5"
      strokeLinecap="round"
      className="size-[19px]"
      aria-hidden="true"
    >
      <path d="M3 11.5v1" />
      <path d="M7.5 8.5v7" />
      <path d="M12 5v14" />
      <path d="M16.5 8.5v7" />
      <path d="M21 11.5v1" />
    </svg>
  )
}

// Measure the natural content separately so wrapping, file removal and rapid edits
// can retarget the animation without feeding the animated height back into layout.
function ComposerHeight({ scope, children, className }: { scope: string; children: ReactNode; className: string }) {
  const contentRef = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const content = contentRef.current
    const container = content?.parentElement
    if (!content || !container || typeof ResizeObserver === 'undefined' || !container.animate) return
    const reduced = window.matchMedia('(prefers-reduced-motion: reduce)')
    const stage = content.closest('[data-chat-stage]')
    let stageHeight = stage?.clientHeight
    let height = content.offsetHeight
    container.style.height = `${height}px`
    let motion: Animation | undefined
    const observer = new ResizeObserver(() => {
      const next = content.offsetHeight
      const resized = stageHeight !== stage?.clientHeight
      stageHeight = stage?.clientHeight
      if (next === height) return
      const from = container.offsetHeight
      height = next
      container.style.height = `${next}px`
      motion?.cancel()
      // Keyboard motion belongs to the viewport, not a second height animation.
      if (resized || reduced.matches || from === next) return
      motion = container.animate(
        [{ height: `${from}px` }, { height: `${next}px` }],
        { duration: 230, easing: 'cubic-bezier(0.25, 0.1, 0.25, 1)' },
      )
    })
    observer.observe(content)
    return () => {
      observer.disconnect()
      motion?.cancel()
      container.style.removeProperty('height')
    }
  }, [scope])

  return (
    <div className="content-end overflow-clip">
      <div ref={contentRef} className={className}>{children}</div>
    </div>
  )
}

export function ChatComposer({
  effectiveBotId,
  normalizedSessionId,
  workspace,
  scopeError,
  isDraft,
  availableBots,
  onSelectBot,
  contextModelId,
  modelSelection,
  sendAction,
  externalAgentControls,
  host,
  transcript,
  tabId,
  teamId,
  draftScope: scope,
  welcome,
  welcomeHeader,
  isMainSession,
  allowOnboardingMessage,
  children,
  disabled = false,
  showStarterPrompts,
  isStreaming,
  onNewSession,
  onOpenAppsSettings,
  onOpenModelSettings,
  onBeforeSend,
}: ChatComposerProps) {
  const errorScopeKey = effectiveBotId ? `${effectiveBotId}:${normalizedSessionId ?? DRAFT_SESSION_KEY}` : ''
  const commandScopeKey = resolveCommandScopeKey({
    botId: effectiveBotId,
    sessionId: normalizedSessionId,
    composerScope: `${effectiveBotId}:${tabId}`,
  })
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const { history } = useRouter()
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const nativeEditor = useRef<NativeEditor>(null)
  const [nativeFailed, setNativeFailed] = useState(false)
  const cardRef = useRef<HTMLDivElement>(null)
  const sendBtnRef = useRef<HTMLButtonElement>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)
  const voiceStripRef = useRef<HTMLDivElement>(null)
  const submittingRef = useRef(false)
  const lastSubmitRef = useRef<{ botId: string; at: number } | null>(null)
  const [resuming, setResuming] = useState(false)
  const [draggingOver, setDraggingOver] = useState(false)
  const sendFlight = useSendFlight()
  const { composerSendKey } = useUserPreferences()
  const skillsCatalogQuery = useBotSkillsCatalogQuery(effectiveBotId, undefined, {
    enabled: Boolean(effectiveBotId) && !externalAgentControls.isExternalAgent,
    teamId,
  })

  const draftLocation = workspace.stored ?? {
    folderId: workspace.folderId,
    folderTargetId: workspace.selection?.folderTargetId ?? workspace.folder?.workspace_target_id,
    targetId: workspace.selection?.targetId,
  }
  const {
    draftKey, draft, setDraft: writeDraft, requestedSkills, setRequestedSkills,
    savedDraft, switchDraft, discardSavedDraft, queueRetryForSubmit,
  } = useComposerDrafts(effectiveBotId, tabId, normalizedSessionId, scope, draftLocation, isMainSession)
  // After a reload only the text slot knows the selected location. Keep
  // the visible picker stable while a send is pending or text is replaced.
  function retainLocation() {
    const saved = workspace.stored
    if (saved?.folderId) workspace.selectFolder(saved.folderId, saved.folderTargetId)
    else if (saved?.targetId) workspace.selectTarget(saved.targetId)
  }

  const draftEdits = useRef(0)
  function setDraft(value: string) {
    draftEdits.current++
    if (!value) retainLocation()
    writeDraft(value)
  }

  const attachmentState = useComposerAttachments({
    scopeKey: draftKey,
    location: draftLocation,
    acceptsPdf: modelSelection.activeModel?.acceptsPdf,
  })

  function handleRemoveSkill(skillName: string): void {
    setRequestedSkills(requestedSkills.filter((item) => item.name !== skillName))
  }

  function handleClipboardData(
    clipboard: DataTransfer | null | undefined,
    preventDefault: () => void,
  ): void {
    if (!clipboard) return
    const files = Array.from(clipboard.files ?? [])
    if (files.length > 0) {
      preventDefault()
      attachmentState.addFiles(files, 'paste')
      return
    }
    const text = clipboard.getData('text/plain')
    if (text && attachmentState.handlePasteText(text)) {
      preventDefault()
    }
  }

  function insertTextAtTextareaCursor(text: string): void {
    const el = textareaRef.current
    if (!el) {
      setDraft(draft + text)
      return
    }
    const start = el.selectionStart ?? draft.length
    const end = el.selectionEnd ?? start
    const nextValue = `${draft.slice(0, start)}${text}${draft.slice(end)}`
    setDraft(nextValue)
    const caret = start + text.length
    requestAnimationFrame(() => {
      const activeEl = textareaRef.current
      if (!activeEl) return
      activeEl.focus({ preventScroll: true })
      activeEl.setSelectionRange(caret, caret)
    })
  }

  const { focusComposer: focusWeb, isImeComposing } = useComposerFocusController({
    textareaRef,
    enabled: !disabled && Boolean(effectiveBotId),
    onPaste: (nativeEvent) => {
      handleClipboardData(nativeEvent.clipboardData, () => nativeEvent.preventDefault())
    },
    onPasteText: insertTextAtTextareaCursor,
  })

  function currentInput() {
    return nativeEditor.current ?? textareaRef.current
  }

  function focusComposer() {
    if (nativeEditor.current) nativeEditor.current.focus()
    else focusWeb()
  }

  const prefillRequest = useComposerPrefillStore((state) => state.request)
  const prefill = useComposerPrefill({
    request: prefillRequest,
    currentBotId: effectiveBotId || null,
    currentDraft: draft,
    hasActiveSession: Boolean(normalizedSessionId),
    applyDraft: (text) => {
      setDraft(text)
      requestAnimationFrame(() => {
        focusComposer()
      })
    },
    openNewDraft: () => {
      onNewSession?.()
    },
    onConsumed: (requestId) => {
      useComposerPrefillStore.getState().consume(requestId)
    },
  })

  const voice = useVoiceInput({
    botId: effectiveBotId,
    draftKey,
    teamId,
    disabled,
    stripRef: voiceStripRef,
    onTranscript: (transcriptText) => {
      const trimmedExisting = draft.trimEnd()
      const nextDraft = trimmedExisting ? `${trimmedExisting} ${transcriptText}` : transcriptText
      setDraft(nextDraft)
      requestAnimationFrame(() => {
        focusComposer()
      })
    },
    onNotConfigured: onOpenModelSettings,
  })
  const isVoiceActive = voice.state !== 'idle'
  const voiceBusy = voice.state === 'transcribing' || voice.state === 'acquiring'
  const voiceNotice = {
    acquiring: m.chat_voiceInput_acquiring(),
    transcribing: m.chat_voiceInput_transcribing(),
    failed: m.chat_voiceInput_retry(),
    interrupted: m.chat_voiceInput_interrupted(),
    limited: m.chat_voiceInput_limited(),
    recording: voice.nearLimit ? m.chat_voiceInput_nearLimit() : '',
    idle: '',
  }[voice.state]
  const primaryButtonSize = 'size-[34px] max-md:size-(--phone-hit-target) max-md:border-4 max-md:border-transparent max-md:bg-clip-padding'
  const inputLine = 'px-2 pt-1 pb-2.5 leading-[24px] max-md:py-0'

  const storeErrorBanner = useChatRuntimeStore((state) =>
    errorScopeKey ? (state.errorBannerByScope[errorScopeKey] ?? null) : null,
  )
  const errorBanner = scopeError ?? (
    storeErrorBanner && typeof storeErrorBanner !== 'string' ? m.chat_sendOutcomeUnknown() : storeErrorBanner
  )
  const effectiveBot = availableBots.find((bot) => bot.id === effectiveBotId)
  const effectiveBotHandle = effectiveBot?.handle
  const errorBannerRules = buildErrorBannerTargetRules({
    m,
    botHandle: effectiveBotHandle,
    onOpenModelSettings,
    onOpenAppsSettings,
  })
  const commandEvent = useChatRuntimeStore((state) =>
    commandScopeKey ? (state.commandEventsByScope[commandScopeKey] ?? null) : null,
  )

  const ios = isMobile && !nativeFailed ? getIosComposer() : undefined
  const mobileDraft = isMobile && welcome && !disabled && !normalizedSessionId
  useEffect(() => {
    const editor = currentInput()
    if (!editor || disabled || !effectiveBotId || cardRef.current?.closest('[inert]') || hasVisiblePortalledOverlay()) return
    if (isMobile) {
      // A cold launch may start typing in a blank chat. After the first
      // interaction, opening the keyboard belongs to the user.
      if (!mobileDraft || editor.value || history.location.hash || history.location.search) return
      if (hasMobileInteraction() || document.activeElement !== document.body) return
      if (!isNativeMobile() && !window.matchMedia('(display-mode: standalone)').matches) return
    }
    editor.focus({ preventScroll: true })
  }, [effectiveBotId, normalizedSessionId, isMobile, mobileDraft, history, disabled])

  const hasAttachments = attachmentState.attachments.length > 0

  const command = useRunSessionCommandMutation()
  const commandTarget = externalAgentControls.commandTarget
  const showCommand = commandTarget && command.variables?.scope === commandTarget.scope
    && command.variables.botId === commandTarget.botId && command.variables.teamId === commandTarget.teamId
    && command.variables.sessionId === commandTarget.sessionId && command.variables.controlErrors === commandTarget.controlErrors
  const commanding = showCommand && command.isPending
  const [checkingGoal, setCheckingGoal] = useState(false)
  const turnRequest = useRef<AbortController | null>(null)
  const turnSelection = JSON.stringify([
    modelSelection.wireOptions, modelSelection.activeModel?.id, externalAgentControls.activeAgent?.id,
    externalAgentControls.currentModeId, externalAgentControls.planModeEnabled,
    externalAgentControls.isAcp ? isStreaming : externalAgentControls.modeChanging,
    externalAgentControls.goalCommand?.kind, workspace.folderId, scopeError, isVoiceActive, disabled,
  ])
  const turnFiles = attachmentState.attachments.map(item => item.id).join(',')
  const turnSkills = requestedSkills.map(item => item.name).join(',')
  // Cancel the outstanding permission check when its target or content changes.
  useEffect(() => () => turnRequest.current?.abort(), [draftKey, draft, turnSelection, turnFiles, turnSkills])
  const hasExtras = hasAttachments || requestedSkills.length > 0
  const hasContent = draft.trim().length > 0 || hasExtras
  const acpCommandNames = externalAgentControls.acpCommandNames
  // A draft with files or skills cannot be a queue retry. Use the same command
  // routing as submission, including names reserved by external agents.
  const nonTextMode = hasExtras
    ? resolveComposerSubmitMode(draft, { isStreaming, acpCommandNames })
    : null
  const queueTextOnly = nonTextMode === 'steer' || nonTextMode === 'follow-up'
  const canSend = Boolean(effectiveBotId && !disabled && !checkingGoal && !resuming && !commanding && !sendAction.sending && hasContent)
  const showStopPrimary = isStreaming && (!canSend || queueTextOnly)
  const showVoicePrimary = voice.hasModelConfigured && !checkingGoal && !resuming && !commanding && !showStopPrimary && !canSend && !sendAction.sending
  const waitingForMode = Boolean(externalAgentControls.modeChanging || externalAgentControls.modeUnverified)
  const primaryButtonDisabled = showVoicePrimary
    ? !effectiveBotId || disabled || voice.isSettingsPending
    : !showStopPrimary && (!canSend || queueTextOnly || waitingForMode || externalAgentControls.acpNeedsSelection || Boolean(scopeError))
  const inputPlaceholder =
    externalAgentControls.planModeEnabled && !isStreaming
      ? m.chat_planMode_placeholder()
      : m.chat_inputPlaceholder()

  const usableSkills: RequestedSkillSelection[] = (skillsCatalogQuery.data?.skills ?? [])
    .filter((item) => Boolean(item.name?.trim()) && (item.state ?? '').toLowerCase() !== 'disabled')
    .map((item) => ({
      name: item.name!.trim(),
      display_name: item.display_name,
      description: item.description,
      source_kind: item.source_kind,
      state: item.state,
    }))

  const openModels = useRef<() => void>(null)
  const modePicker = useChatPicker('mode', isMobile)
  const [toolsOpen, setToolsOpen] = useChatPicker('tools', isMobile)
  const slashQuery = !isVoiceActive && !disabled && Boolean(effectiveBotId)
    ? extractSlashQuery(draft)
    : null
  const [dismissedSlashDraft, setDismissedSlashDraft] = useState<string | null>(null)
  const [slashNav, setSlashNav] = useState<{ readonly query: string; readonly index: number }>({
    query: '',
    index: 0,
  })
  const slashOpen = slashQuery !== null && dismissedSlashDraft !== draft
  const slashItems = slashOpen
    ? filterSlashCommandItems(
        buildSlashCommandItems({
          hasSession: Boolean(normalizedSessionId),
          isExternalAgent: externalAgentControls.isExternalAgent,
          directCommands: externalAgentControls.directCommands,
          modelName: modelSelection.activeModel?.displayName || m.chat_modelDefault(),
          showPermission: Boolean(externalAgentControls.modes.length),
          showPlan: Boolean(externalAgentControls.planModeSupported),
          acpCommandNames,
          skills: usableSkills,
          m,
        }),
        slashQuery ?? '',
      )
    : []
  const rawSlashIndex = slashNav.query === (slashQuery ?? '') ? slashNav.index : 0
  const activeSlashIndex =
    slashItems.length > 0
      ? ((rawSlashIndex % slashItems.length) + slashItems.length) % slashItems.length
      : 0

  function handleStop() {
    if (!effectiveBotId) return
    const lastSubmit = lastSubmitRef.current
    if (lastSubmit && lastSubmit.botId === effectiveBotId && Date.now() - lastSubmit.at < STOP_AFTER_SEND_GUARD_MS) {
      return
    }
    host.engine.abort(
      {
        botId: effectiveBotId,
        sessionId: normalizedSessionId,
        viewId: tabId,
      },
      { awaitOutcome: true },
    )
  }

  const goalDraft = Boolean(externalAgentControls.goalCommand && /^\/goal(?:\s|$)/.test(draft.trimStart()))
  const goalRequiresDefault = externalAgentControls.goalRequiresDefaultMode && externalAgentControls.planModeEnabled
  const goalDisabled = !goalDraft && (Boolean(goalRequiresDefault) || isStreaming || isVoiceActive || commanding
    || Boolean(externalAgentControls.modeChanging) || draft.trimStart().startsWith('/'))

  function toggleGoal() {
    if (goalDisabled || submittingRef.current) return
    // Keep the command in the draft itself so navigation, login and reload
    // cannot silently change a goal into a normal message.
    setDraft(goalDraft ? draft.trimStart().replace(/^\/goal\s?/, '') : '/goal ' + draft)
    requestAnimationFrame(() => focusComposer())
  }

  const goalTarget = externalAgentControls.goalTarget
  const resumeBlocked = externalAgentControls.planModeEnabled ? m.errors_runtime_control_goal_requires_default_mode()
    : externalAgentControls.modeUnverified ? (externalAgentControls.isAcp ? m.chat_acpUnavailable() : m.chat_runtimeModeUnconfirmed())
    : externalAgentControls.acpNeedsSelection ? m.chat_acpSelectionChanged()
    : externalAgentControls.modeChanging ? m.chat_composer_modeChanging()
    : commanding ? m.common_loading()
    : isStreaming || sendAction.sending ? m.errors_session_runtime_session_busy()
    : storeErrorBanner && typeof storeErrorBanner !== 'string' ? m.chat_sendOutcomeUnknown()
    : modelSelection.isLoading || isVoiceActive ? m.common_loading()
    : !modelSelection.activeModel ? m.chat_composer_selectModel()
    : scopeError ?? undefined

  async function resumeGoal(previous: SessionGoal, connected: () => boolean) {
    if (submittingRef.current || disabled || resumeBlocked || !goalTarget || !normalizedSessionId) return
    submittingRef.current = true
    setResuming(true)
    const current = () => {
      const state = useChatRuntimeStore.getState()
      return connected() && state.activeBotId === effectiveBotId && state.activeSessionId === normalizedSessionId
    }
    try {
      await verifyGoalResume(goalTarget, previous, externalAgentControls.currentModeId)
      if (!current()) return
      const state = useChatRuntimeStore.getState()
      if (!state.wsConnected) throw new UserFacingError(m.chat_tools_userInputConnectionLost())
      requireIdleSession(normalizedSessionId)
      const captured = modelSelection.captureSend()
      try {
        lastSubmitRef.current = { botId: effectiveBotId, at: Date.now() }
        onBeforeSend?.()
        await sendAction.send({
          text: '/goal resume',
          tabId,
          wireOptions: captured.wire,
          attachments: [],
          directMessage: true,
        })
        captured.finish(true)
      } catch {
        captured.finish(false)
        if (current() && !useChatRuntimeStore.getState().errorBannerByScope[errorScopeKey]) {
          host.setScopeError(errorScopeKey, m.chat_sendFailed())
        }
      }
    } catch (error) {
      if (current()) host.setScopeError(errorScopeKey, error instanceof UserFacingError ? error.message : m.errors_runtime_control_failed())
    } finally {
      submittingRef.current = false
      setResuming(false)
    }
  }

  function requireIdleSession(sessionId: string) {
    const run = host.engine.currentRun(sessionId) ?? useChatRuntimeStore.getState().activeRunsBySession[sessionId]
    const messages = transcript?.getSnapshot().visibleMessages ?? []
    if ((run && isRuntimeRunActive(run.status)) || messages.some((item) => item.streaming) || findLatestPendingPrompt(messages)) {
      throw new UserFacingError(m.errors_session_runtime_session_busy())
    }
  }

  function runCommand(selected: SessionCommand) {
    const input = currentInput()
    if (!commandTarget || !input) return
    const current = (beforeSend: boolean) => {
      const state = useChatRuntimeStore.getState()
      if (!input.isConnected || state.activeBotId !== commandTarget.botId || state.activeSessionId !== commandTarget.sessionId) return false
      if (beforeSend && input.value !== draft) return false
      if (beforeSend && selected.kind === 'operation') requireIdleSession(commandTarget.sessionId)
      return true
    }
    submittingRef.current = true
    host.clearCommand({ botId: effectiveBotId, sessionId: normalizedSessionId })
    host.setScopeError(errorScopeKey, null)
    command.mutate({ ...commandTarget, command: selected, connected: current }, {
      onSuccess: (result) => {
        if (result && current(false) && input.value === draft) setDraft('')
      },
      onSettled: () => { submittingRef.current = false },
    })
  }

  // Claim only the new main composer's preset. The entrance transition
  // must settle before the normal Enter path measures the flight origin.
  const preset = useRef<{ key: string; text: string; revision: number } | null>(null)
  const submitPreset = useEffectEvent(() => {
    const pending = preset.current
    preset.current = null
    if (!pending || pending.key !== draftKey || draftEdits.current !== pending.revision
      || draft !== pending.text || currentInput()?.value !== pending.text
      || !allowOnboardingMessage || !canSend || hasExtras || isVoiceActive || isStreaming
      || transcript?.getSnapshot().visibleMessages.length) return
    handleSubmit()
  })
  const readyForPreset = allowOnboardingMessage && !modelSelection.isLoading && !waitingForMode && !scopeError
  useEffect(() => {
    if (tabId !== 'primary') return
    const text = takeOnboardingMessage(draftKey)
    if (text) preset.current = { key: draftKey, text, revision: draftEdits.current }
    const pending = preset.current
    if (!pending) return
    if (pending.key !== draftKey || draft !== pending.text || hasExtras || isVoiceActive || isStreaming) {
      preset.current = null
      return
    }
    if (!readyForPreset) return
    const timer = window.setTimeout(submitPreset, 500)
    return () => window.clearTimeout(timer)
  }, [draftKey, tabId, draft, hasExtras, isVoiceActive, isStreaming, readyForPreset])

  function handleSubmit(overrideText?: string) {
    void submitDraft(overrideText)
  }

  async function submitDraft(overrideText?: string) {
    if (waitingForMode || externalAgentControls.acpNeedsSelection) return
    const textToSend = overrideText !== undefined ? overrideText : draft
    const filesToSend = overrideText !== undefined ? [] : [...attachmentState.attachments]
    const skillsToSend = overrideText !== undefined ? [] : [...requestedSkills]
    const hasSubmitContent =
      textToSend.trim().length > 0 || filesToSend.length > 0 || skillsToSend.length > 0
    if (submittingRef.current || !effectiveBotId || disabled || sendAction.sending || !hasSubmitContent) {
      return
    }
    if (scopeError || (overrideText === undefined && queueTextOnly)) return
    const block = (message: string) => host.setScopeError(errorScopeKey, message)
    const agent = externalAgentControls
    const parsed = parseSlashCommand(textToSend)
    const permission = agent.isExternalAgent && parsed?.kind === 'permission' ? parsed : null
    const local = composerLocalQuickActionID(
      textToSend,
      agent.isExternalAgent,
      agent.planModeSupported,
      Boolean(agent.goalCommand),
    )
    if (permission || local || overrideText !== undefined) {
      if (hasAttachments) return block(m.chat_slash_attachmentsUnsupported())
      if (requestedSkills.length) return block(m.errors_slash_skill_syntax_invalid())
    }
    if (permission || local) {
      if (checkingGoal || resuming || isVoiceActive || commanding) return
      if (isStreaming) return block(m.errors_session_runtime_session_busy())
      if (local === 'model') {
        if ((!openModels.current && !nativeEditor.current) || (modelSelection.isLoading && !modelSelection.models.length)) return block(m.common_loading())
        setDraft('')
        if (nativeEditor.current) nativeEditor.current.command('models')
        else openModels.current?.()
        return
      }
      if (workspace.locked || !agent.isExternalAgent) return
      if (local === 'goal') {
        if (goalRequiresDefault) return block(m.errors_runtime_control_goal_requires_default_mode())
        if (goalDraft) return block(m.chat_goal_placeholder())
        setDraft('/goal ')
        return
      }
      if (permission) {
        if (!permission.mode) {
          if (!agent.modes.length) return block(m.errors_runtime_control_mode_unavailable())
          setDraft('')
          if (nativeEditor.current) nativeEditor.current.command('tools')
          else modePicker[1](true)
          return
        }
        if (!agent.modes.some(mode => mode.id === permission.mode)) return block(m.errors_runtime_control_mode_unavailable())
        if (modelSelection.isLoading) return block(m.common_loading())
        if (modelSelection.activeModel?.unavailablePermissionModes?.includes(permission.mode)) {
          return block(m.chat_runtimeModeModelUnavailable())
        }
      }
      // A mode write can outlive this view or finish after another edit.
      const input = currentInput()
      const revision = draftEdits.current
      const applied = await (permission ? agent.selectMode(permission.mode) : agent.togglePlanMode())
      if (applied && input?.isConnected && input === currentInput() && draftEdits.current === revision && input.value === draft) {
        setDraft('')
      }
      return
    }
    const selector = /^\/(\S+)/.exec(textToSend.trim())?.[1]
    if (selector && externalAgentControls.isExternalAgent && !externalAgentControls.isAcp) {
      const { directCommands } = externalAgentControls
      const selected = directCommands?.find((item) => item.name === selector)
      if (!selected && (/^(status|skills|mcp|compact|goal|review)$/i.test(selector) || /^\/plan$/i.test(textToSend.trim())
        || directCommands?.some((item) => item.name.toLowerCase() === selector.toLowerCase()))) {
        return block(m.errors_runtime_control_command_unavailable())
      }
      if (isStreaming && (selected ? selected.kind !== 'read' : !directCommands && !/^(queue|steer|help|new|clear)$/i.test(selector))) {
        return block(m.errors_session_runtime_session_busy())
      }
      if (selector === 'goal') {
        if (!externalAgentControls.goalCommand) return block(m.errors_runtime_control_command_unavailable())
        if (hasExtras) return block(m.chat_goal_textOnly())
        if (goalRequiresDefault) return block(m.errors_runtime_control_goal_requires_default_mode())
        if (isVoiceActive || modelSelection.isLoading || commanding) return block(m.common_loading())
        if (!modelSelection.activeModel) return block(m.chat_composer_selectModel())
        if (storeErrorBanner && typeof storeErrorBanner !== 'string') return
        const objective = textToSend.trim().slice('/goal'.length).trim()
        if (!objective) return block(m.chat_goal_placeholder())
        const input = currentInput()
        if (!input || overrideText !== undefined) return
        const request = new AbortController()
        turnRequest.current = request
        submittingRef.current = true
        setCheckingGoal(true)
        const current = () => {
          const state = useChatRuntimeStore.getState()
          return !request.signal.aborted && input.isConnected && input.value === draft
            && state.activeBotId === effectiveBotId && state.activeSessionId === normalizedSessionId
        }
        try {
          await externalAgentControls.verifyGoalTurn(objective, request.signal)
          if (!current()) return
          if (!useChatRuntimeStore.getState().wsConnected) return block(m.chat_tools_userInputConnectionLost())
          if (normalizedSessionId) requireIdleSession(normalizedSessionId)
        } catch (error) {
          if (current()) block(error instanceof UserFacingError ? error.message : m.errors_runtime_control_failed())
          return
        } finally {
          turnRequest.current = null
          submittingRef.current = false
          setCheckingGoal(false)
        }
      }
      if (selected && selected.kind !== 'turn') {
        if (!commandTarget) return block(m.errors_runtime_control_thread_unavailable())
        if (hasAttachments) return block(m.chat_slash_attachmentsUnsupported())
        if (requestedSkills.length) return block(m.errors_slash_skill_syntax_invalid())
        if (textToSend.trim() !== '/' + selected.name) return block(m.errors_runtime_control_request_invalid())
        return runCommand(selected)
      }
    }
    // Leave the draft intact while the active Agent is rechecked. An
    // intervening edit or route change cancels this submission.
    if (agent.verifyAcpTurn) {
      const request = new AbortController()
      turnRequest.current = request
      submittingRef.current = true
      try {
        if (!await agent.verifyAcpTurn() || request.signal.aborted) return
        if (overrideText === undefined && currentInput()?.value !== draft) return
      } finally {
        turnRequest.current = null
        submittingRef.current = false
      }
    }
    if (showCommand) command.reset()
    submittingRef.current = true

    const captured = modelSelection.captureSend()
    const queueRetry = overrideText === undefined && !filesToSend.length && !skillsToSend.length
      ? queueRetryForSubmit() : undefined
    const submitMode = resolveComposerSubmitMode(textToSend, {
      isStreaming,
      acpCommandNames,
      restored: queueRetry,
      retry: filesToSend.length || skillsToSend.length
        ? undefined : { gate: sendAction.queueSubmissionGate, botId: effectiveBotId, sessionId: normalizedSessionId },
    })

    if (submitMode === 'message') {
      lastSubmitRef.current = { botId: effectiveBotId, at: Date.now() }
      const existingMessages = transcript?.getSnapshot().visibleMessages ?? []
      sendFlight?.capture({
        scopeKey: errorScopeKey,
        textarea: textareaRef.current,
        composer: cardRef.current,
        wasDraft: isDraft && existingMessages.length === 0,
        previousMessageIds: new Set(existingMessages.map((item) => item.id)),
      })
    }
    playSendButtonSpring(sendBtnRef.current)

    onBeforeSend?.()
    retainLocation()
    nativeEditor.current?.command('submitted')
    if (overrideText === undefined) attachmentState.clearSubmittedDraft()
    else writeDraft('')

    const shouldCreateExternal = Boolean(
      !normalizedSessionId && externalAgentControls.shouldCreateViaRest,
    )

    void runComposerSubmit({
      send: () =>
        sendAction.send({
          text: textToSend,
          queueRetry,
          attachments: filesToSend,
          wireOptions: captured.wire,
          ...workspace.sendOptions(externalAgentControls.isExternalAgent),
          folderTargetId: workspace.folder?.workspace_target_id,
          requestedSkills: skillsToSend,
          tabId,
          draftScope: scope,
          acpCommandNames,
          createExternalSession: shouldCreateExternal
            ? externalAgentControls.createFirstSession
            : undefined,
        }),
      onSuccess: () => {
        captured.finish(true)
      },
      onError: () => {
        sendFlight?.cancel(errorScopeKey)
        captured.finish(false)
      },
      onFinally: () => {
        submittingRef.current = false
      },
    })
  }

  function handleSelectSlashItem(item: SlashCommandItem) {
    setDismissedSlashDraft(null)
    if (item.skill) {
      const skill = item.skill
      if (!requestedSkills.some((entry) => entry.name === skill.name)) {
        setRequestedSkills([...requestedSkills, skill])
      }
      setDraft('')
      requestAnimationFrame(() => {
        focusComposer()
      })
      return
    }
    if (item.submitImmediately) {
      handleSubmit(item.insertText)
      return
    }
    const el = currentInput()
    setDraft(item.insertText)
    requestAnimationFrame(() => {
      // Fast typing can beat the next frame. Keep the user's new caret in that case.
      if (!el || el !== currentInput() || el.value !== item.insertText) return
      el.focus({ preventScroll: true })
      if (!(el instanceof HTMLTextAreaElement)) return
      const caret = item.insertText.length
      el.setSelectionRange(caret, caret)
    })
  }

  function handleKeyDown(event: KeyboardEvent<HTMLTextAreaElement>) {
    if (isImeComposing(event)) return
    if (isMobile && event.key === 'Enter') return
    if (slashOpen) {
      if (event.key === 'ArrowDown' && slashItems.length > 0) {
        event.preventDefault()
        setSlashNav({ query: slashQuery ?? '', index: activeSlashIndex + 1 })
        return
      }
      if (event.key === 'ArrowUp' && slashItems.length > 0) {
        event.preventDefault()
        setSlashNav({ query: slashQuery ?? '', index: activeSlashIndex - 1 })
        return
      }
      if (event.key === 'Escape') {
        event.preventDefault()
        setDismissedSlashDraft(draft)
        return
      }
      if ((event.key === 'Tab' || event.key === 'Enter') && !event.shiftKey && !event.altKey && slashItems.length > 0) {
        const selected = slashItems[activeSlashIndex]
        if (selected) {
          event.preventDefault()
          // Tab completes the input. Only a confirmed selection may
          // change the session, compact history or switch permissions.
          if (event.key === 'Tab' && selected.submitImmediately) {
            handleSelectSlashItem({ ...selected, insertText: selected.insertText + ' ', submitImmediately: false })
          } else {
            handleSelectSlashItem(selected)
          }
          return
        }
      }
    }
    if (event.key !== 'Enter') return
    const shouldSend =
      composerSendKey === 'mod-enter'
        ? (event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
        : !event.shiftKey && !event.altKey
    if (shouldSend) {
      event.preventDefault()
      if (canSend) {
        handleSubmit()
      }
    }
  }

  function handlePaste(event: ClipboardEvent<HTMLTextAreaElement>) {
    handleClipboardData(event.clipboardData, () => event.preventDefault())
  }

  function handleDragOver(event: DragEvent<HTMLDivElement>) {
    if (!event.dataTransfer?.types?.includes('Files')) return
    event.preventDefault()
    if (!draggingOver) setDraggingOver(true)
  }

  function handleDragLeave(event: DragEvent<HTMLDivElement>) {
    if (event.currentTarget.contains(event.relatedTarget as Node | null)) return
    setDraggingOver(false)
  }

  const addFilesRef = useRef(attachmentState.addFiles)
  useEffect(() => {
    addFilesRef.current = attachmentState.addFiles
  }, [attachmentState.addFiles])

  useEffect(() => {
    if (typeof window === 'undefined' || !effectiveBotId) return
    const onStageDrop = (event: Event) => {
      const detail = (
        event as CustomEvent<{
          readonly botId?: string
          readonly sessionId?: string | null
          readonly files?: readonly File[]
        }>
      ).detail
      if (!detail?.files?.length) return
      if (detail.botId && detail.botId !== effectiveBotId) return
      if ((detail.sessionId ?? null) !== (normalizedSessionId ?? null)) return
      addFilesRef.current([...detail.files], 'upload')
    }
    window.addEventListener('memoh:chat-stage-drop', onStageDrop)
    return () => {
      window.removeEventListener('memoh:chat-stage-drop', onStageDrop)
    }
  }, [effectiveBotId, normalizedSessionId])

  function handleDrop(event: DragEvent<HTMLDivElement>) {
    event.preventDefault()
    event.stopPropagation()
    setDraggingOver(false)
    const files = droppedChatFiles(event.dataTransfer)
    if (files.length > 0) {
      attachmentState.addFiles(files, 'upload')
    }
  }

  const commandNotice =
    commandEvent && commandEvent.type !== 'pending' && commandEvent.message
      ? commandEvent
      : null

  const usage = effectiveBotId && normalizedSessionId && !isDraft && (
    <ContextUsageRing
      botId={effectiveBotId}
      sessionId={normalizedSessionId}
      modelId={contextModelId}
      teamId={teamId}
    />
  )
  const hasTools = workspace.canRead || externalAgentControls.canSwitchAgent || externalAgentControls.isExternalAgent
  const agentOptions = {
    controls: externalAgentControls,
    goalDraft,
    onToggleGoal: toggleGoal,
    goalDisabled: goalDisabled || checkingGoal,
    unavailableModes: modelSelection.activeModel?.unavailablePermissionModes,
    remoteFolder: workspace.folder?.target_kind === 'remote',
    disabled: disabled || sendAction.sending || workspace.locked || isStreaming || Boolean(commanding) || resuming,
  }
  const tools = effectiveBotId && hasTools && (
    <div className={cn('flex min-w-0 items-start gap-1 px-1 max-md:flex-col max-md:items-stretch max-md:gap-0 max-md:px-0', isVoiceActive && 'invisible')}>
      <div
        data-composer-workspace
        data-no-pager-drag
        className="flex min-w-0 flex-1 flex-col empty:hidden md:mt-1 md:flex-row md:flex-wrap md:items-center md:gap-x-1 md:gap-y-0.5"
      >
        <ComposerWorkspace
          key={workspace.scope}
          workspace={workspace}
          external={externalAgentControls.isExternalAgent}
          disabled={disabled || sendAction.sending}
        />
        <ExternalAgentControlBar
          modePicker={modePicker}
          {...agentOptions}
        />
      </div>
      {usage}
    </div>
  )
  const ToolIcon = workspace.folderId ? Folder : workspace.target?.kind === 'remote' ? Monitor : SlidersHorizontal
  const toolsTrigger = externalAgentControls.isExternalAgent
    ? <AgentIdentityIcon identity={agentIdentity(externalAgentControls.activeAgent)} size={19} />
    : <ToolIcon size={19} strokeWidth={1.8} aria-hidden />

  const primary = showStopPrimary ? 'stop' : showVoicePrimary ? 'voice' : 'send'
  const primaryLabel = showStopPrimary ? m.v15_chat_stopGenerating() : showVoicePrimary ? m.chat_voiceInput_start() : m.chat_send()
  function activatePrimary() {
    if (primaryButtonDisabled) return
    if (showStopPrimary) handleStop()
    else if (showVoicePrimary) void voice.start()
    else void handleSubmit()
  }

  const composer = (
    <div data-ime-dock={welcome && !ios ? '' : undefined} className={cn('chat-composer relative w-full', welcome && 'max-w-[740px]')}>
      <div className="composer-notices">
        {!ios && <SlashCommandPopover
          open={slashOpen}
          items={slashItems}
          activeIndex={activeSlashIndex}
          onActiveIndexChange={(index) => setSlashNav({ query: slashQuery ?? '', index })}
          onSelect={handleSelectSlashItem}
        />}
        {queueTextOnly && (
          <p role="status" className="mb-1 rounded-2xl bg-surface px-3 py-2 text-[13px] leading-snug text-status-warning max-md:py-1 max-md:text-[12px] max-md:leading-4">
            {m.chat_queue_textOnly()}
          </p>
        )}
        {externalAgentControls.modeUnverified ? (
          <div role="alert" className="mb-2 flex items-center gap-2 px-2 text-[13px] text-danger">
            <span className="min-w-0 flex-1">{externalAgentControls.isAcp ? m.chat_acpUnavailable() : m.chat_runtimeModeUnconfirmed()}</span>
            <button {...touchFeedback} type="button" className="shrink-0 underline" onClick={externalAgentControls.refreshMode}>
              {m.common_refresh()}
            </button>
          </div>
        ) : externalAgentControls.acpNeedsSelection ? (
          <div role="alert" className="mb-2 px-2 text-[13px] text-danger">{m.chat_acpSelectionChanged()}</div>
        ) : externalAgentControls.modeChanging && (
          <div role="status" className="mb-2 px-2 text-[13px] text-ink-3">
            {externalAgentControls.acpPreparing ? m.chat_acpPreparing() : m.chat_composer_modeChanging()}
          </div>
        )}
        {errorBanner && (
          <div
            role="alert"
            className="mb-2 flex items-center gap-3 rounded-2xl border border-card-border bg-surface px-4 py-3 text-[13.5px] leading-snug text-ink"
          >
            <SolidDangerIcon />
            <span className="min-w-0 flex-1 break-words select-text">
              <TargetLinkedText
                text={errorBanner}
                rules={errorBannerRules}
                linkClassName="text-ink decoration-ink-3 hover:decoration-ink"
              />
            </span>
            {scopeError && workspace.pickable && (workspace.stored || workspace.folderId || workspace.selection?.targetId) && (
              <button {...touchFeedback} type="button" className="shrink-0 text-ink-2 underline hover:text-ink" onClick={() => workspace.selectFolder()}>
                {m.chat_draftResetLocation()}
              </button>
            )}
            {!scopeError && (
              <IconButton
                size="xs"
                quiet
                tip={false}
                label={m.bots_files_compare_close()}
                onClick={() => host.setScopeError(errorScopeKey, null)}
              >
                <X size={13} strokeWidth={1.7} aria-hidden="true" />
              </IconButton>
            )}
          </div>
        )}

        <div className="mb-2 flex flex-col gap-2 empty:hidden">
          {children}
        </div>
        {savedDraft && (
          <div className="mb-2 flex items-center gap-2 px-2 text-[13px] text-ink-2">
            <span className="min-w-0 flex-1 truncate">
              {savedDraft.text || savedDraft.files[0]?.file.name || savedDraft.requestedSkills[0]?.name}
            </span>
            <Button size="sm" variant="ghost" onClick={switchDraft}>
              {hasContent ? m.chat_switchDraft() : m.chat_restoreDraft()}
            </Button>
            <IconButton size="xs" quiet label={m.chat_discardDraft()} onClick={discardSavedDraft}>
              <X size={13} strokeWidth={1.7} aria-hidden="true" />
            </IconButton>
          </div>
        )}

        {goalTarget && (
          <RuntimeGoalBar
            key={JSON.stringify(goalTarget)}
            target={goalTarget}
            resuming={resuming}
            resumeBlocked={resumeBlocked}
            modelKey={JSON.stringify([modelSelection.wireOptions, externalAgentControls.currentModeId])}
            onResume={resumeGoal}
            disabled={disabled || Boolean(commanding) || waitingForMode}
          />
        )}

        {showCommand && <SessionCommandNotice request={command} />}
        {commandNotice && (
          <div
            role={commandNotice.type === 'command_error' ? 'alert' : 'status'}
            className={cn(
              'mb-2 flex items-center gap-3 rounded-2xl border border-card-border bg-surface px-4 py-3 text-[13.5px] leading-snug',
              commandNotice.type === 'command_error' ? 'text-ink' : 'text-ink-2',
            )}
          >
            {commandNotice.type === 'command_error' && <SolidDangerIcon />}
            <span className="min-w-0 flex-1 break-words select-text">
              {commandNotice.message}
            </span>
            <IconButton
              size="xs"
              quiet
              tip={false}
              label={m.bots_files_compare_close()}
              onClick={() =>
                host.clearCommand({
                  botId: effectiveBotId,
                  sessionId: normalizedSessionId,
                  composerScope: `${effectiveBotId}:${tabId}`,
                })
              }
            >
              <X size={13} strokeWidth={1.7} aria-hidden="true" />
            </IconButton>
          </div>
        )}
        {normalizedSessionId && (
          <ComposerQueueBar
            key={draftKey}
            botId={effectiveBotId}
            sessionId={normalizedSessionId}
            active={isStreaming}
            teamId={teamId}
          />
        )}
      </div>

      {!ios && <input
        ref={fileInputRef}
        type="file"
        multiple
        tabIndex={-1}
        aria-hidden="true"
        className="hidden"
        onChange={(event) => {
          const files = Array.from(event.target.files ?? [])
          if (files.length > 0) {
            attachmentState.addFiles(files, 'upload')
          }
          event.target.value = ''
        }}
      />}

      <div
        ref={cardRef}
        data-composer-card={ios ? undefined : ''}
        onDragOver={handleDragOver}
        onDragLeave={handleDragLeave}
        onDrop={handleDrop}
        onMouseDown={(event) => {
          const target = event.target as HTMLElement
          if (!event.currentTarget.contains(target) || target.closest('button, textarea, input, a, [role="menu"], [role="menuitem"]')) {
            return
          }
          event.preventDefault()
          focusComposer()
        }}
        className={cn(
          'flex flex-col',
          !ios && composerSurfaceClass(),
          !isVoiceActive && 'cursor-text',
          !ios && 'p-3 max-md:px-1.5 max-md:py-[5px]',
          draggingOver && 'ring-2 ring-accent/50',
        )}
      >
        {!ios && <ComposerHeight scope={draftKey} className="composer-uploads flex flex-col overflow-x-auto overscroll-x-contain [scrollbar-width:none] max-md:flex-row max-md:items-center">
          <AttachmentStrip
            attachments={attachmentState.attachments}
            previewIndex={attachmentState.previewIndex}
            onPreviewChange={attachmentState.setPreviewIndex}
            onRemove={attachmentState.removeAttachment}
          />
          {!isVoiceActive && effectiveBotId && (
            <ComposerSkills
              disabled={disabled || sendAction.sending}
              requestedSkills={requestedSkills}
              onRemoveSkill={handleRemoveSkill}
            />
          )}
        </ComposerHeight>}
        {ios ? (
          <IosChatInput
            workspace={workspace}
            workspaceDisabled={disabled || sendAction.sending}
            modelSelection={modelSelection}
            agentOptions={agentOptions}
            contextModelId={contextModelId}
            sessionId={!isDraft ? normalizedSessionId : null}
            onOpenAppsSettings={onOpenAppsSettings}
            attachments={attachmentState}
            skills={requestedSkills}
            onRemoveSkill={handleRemoveSkill}
            slashItems={slashItems}
            onSlash={handleSelectSlashItem}
            voice={voice}
            key={draftKey}
            plugin={ios}
            editorRef={nativeEditor}
            draft={draft}
            controls={{
              recording: isVoiceActive ? {
                time: voice.formattedSeconds, notice: voiceNotice, busy: voiceBusy,
                confirm: voice.state === 'failed' ? m.common_retry() : m.chat_voiceInput_confirm(),
                cancel: m.chat_voiceInput_cancel(), failed: voice.state === 'failed', bars: voice.bars,
              } : undefined,
              welcome, placeholder: inputPlaceholder, inputDisabled: disabled || !effectiveBotId,
              primary, primaryLabel, primaryDisabled: primaryButtonDisabled, busy: sendAction.sending && !showStopPrimary,
              showStop: false, stopLabel: m.v15_chat_stopGenerating(),
              addLabel: m.common_add(), toolsLabel: tools || usage ? m.chat_composerOptions() : undefined,
              model: !effectiveBotId || (modelSelection.isExternalAgent && !modelSelection.isLoading && !modelSelection.models.length)
                ? undefined : modelSelection.activeModel?.displayName || m.chat_modelDefault(),
              modelDisabled: disabled || waitingForMode || (modelSelection.isLoading && !modelSelection.models.length),
            }}
            onAction={(action, value) => {
              if (action === 'edit') {
                setDismissedSlashDraft(null)
                setDraft(value)
              } else if (action === 'image') {
                const bytes = Uint8Array.from(atob(value), char => char.charCodeAt(0))
                attachmentState.addFiles([new File([bytes], 'pasted-image.png', { type: 'image/png' })], 'paste')
              } else if (action === 'paste') attachmentState.handlePasteText(value)
              else if (action === 'stop' && isStreaming) handleStop()
              else if (action === primary && currentInput()?.value === draft) activatePrimary()
            }}
            onFailure={error => {
              console.error('Could not display iOS composer', error)
              setNativeFailed(true)
            }}
          />
        ) : (
          <ComposerHeight scope={draftKey} className="composer-editor flex items-start max-md:py-2">
            {isVoiceActive ? (
              <div
                className={cn('w-full', inputLine)}
              >
                <div
                  ref={voiceStripRef}
                  aria-hidden="true"
                  className="flex h-[1lh] items-center justify-between gap-[3px] overflow-hidden"
                >
                  {voice.bars.map((level, index) => (
                    <div
                      key={index}
                      className={cn(
                        'max-h-full w-0.5 shrink-0 rounded-full motion-safe:transition-[height] motion-safe:duration-75',
                        level > VOICE_BAR_ACTIVE_LEVEL ? 'bg-ink' : 'bg-ink-3/60',
                      )}
                      style={{
                        height: `${Math.max(2, Math.round(level * VOICE_BAR_MAX_PX))}px`,
                      }}
                    />
                  ))}
                </div>
              </div>
            ) : (
              <Textarea
                variant="composer"
                autoResize
                ref={textareaRef}
                rows={1}
                enterKeyHint={isMobile ? 'enter' : 'send'}
                value={draft}
                disabled={disabled || !effectiveBotId}
                placeholder={inputPlaceholder}
                aria-label={inputPlaceholder}
                onChange={(event) => {
                  setDismissedSlashDraft(null)
                  setDraft(event.target.value)
                }}
                onKeyDown={handleKeyDown}
                onPaste={handlePaste}
                className={cn(
                  'flex-1 overflow-y-auto',
                  'min-h-[28px] max-h-[160px] text-[16px] max-md:min-h-[1lh] max-md:max-h-(--composer-text-limit)',
                  inputLine,
                )}
              />
            )}
          </ComposerHeight>
        )}

        {!ios && <div className="flex min-w-0 flex-nowrap items-center gap-1">
          {!isVoiceActive && (
            <div className="flex shrink-0 items-center gap-1 max-md:gap-0">
              <PlusMenu
                anchor={cardRef}
                botId={effectiveBotId}
                teamId={teamId}
                disabled={disabled || !effectiveBotId}
                onPickFiles={() => fileInputRef.current?.click()}
                onOpenAppsSettings={onOpenAppsSettings}
              />

              {isMobile && !hasTools && usage}
              {isMobile && tools && (
                <ComposerMenu
                  anchor={cardRef}
                  label={m.chat_composerOptions()}
                  open={toolsOpen}
                  onOpenChange={setToolsOpen}
                  trigger={toolsTrigger}
                  triggerClassName={cn((externalAgentControls.isExternalAgent || ToolIcon !== SlidersHorizontal) && 'text-accent')}
                >
                  {tools}
                </ComposerMenu>
              )}
              {!isMobile && isDraft && !isMainSession && onSelectBot && (
                <SingleBotPicker
                  bots={availableBots}
                  selectedBotId={effectiveBotId || null}
                  onSelectBot={onSelectBot}
                  disabled={disabled}
                />
              )}
            </div>
          )}

          {isVoiceActive ? (
            <div className="flex min-w-0 flex-1 items-center gap-1.5">
              <span role="timer" className="shrink-0 pl-2 text-[13px] text-ink-2 tabular-nums max-md:pl-1.5">
                {voice.formattedSeconds}
              </span>
              <span role="status" className="min-w-0 flex-1 truncate px-1 text-[13px] text-ink-2">
                {voiceNotice || <span className="sr-only">{m.chat_voiceInput_barLabel()}</span>}
              </span>
              <IconButton
                label={m.chat_voiceInput_cancel()}
                onClick={voice.cancel}
                className={cn(
                  primaryButtonSize,
                  'bg-hover text-ink hover:bg-press pointer-fine:enabled:active:bg-ink/15 focus-visible:ring-2 focus-visible:ring-accent',
                )}
              >
                <X size={20} strokeWidth={2.2} aria-hidden="true" />
              </IconButton>
              <button
                {...touchFeedback}
                type="button"
                disabled={voiceBusy}
                onClick={voice.stop}
                aria-label={voiceBusy ? voiceNotice : voice.state === 'failed' ? m.common_retry() : m.chat_voiceInput_confirm()}
                className={cn(
                  'grid shrink-0 place-items-center rounded-full bg-send text-send-ink outline-none hover:bg-action-hover pointer-fine:active:bg-action-press focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-composer disabled:pointer-events-none disabled:opacity-50',
                  primaryButtonSize,
                )}
              >
                {voiceBusy ? (
                  <Spinner size="sm" />
                ) : voice.state === 'failed' ? (
                  <RotateCw size={18} strokeWidth={2} aria-hidden="true" />
                ) : (
                  <Check size={18} strokeWidth={2.4} aria-hidden="true" />
                )}
              </button>
            </div>
          ) : (
            <div className="flex min-w-0 flex-1 items-center justify-end gap-1">
              {effectiveBotId && (
                <ModelSelector
                  anchor={cardRef}
                  openMenuRef={openModels}
                  selection={modelSelection}
                  disabled={disabled || waitingForMode}
                />
              )}

              <button
                {...touchFeedback}
                ref={sendBtnRef}
                type="button"
                disabled={primaryButtonDisabled}
                onClick={activatePrimary}
                aria-label={primaryLabel}
                title={primaryLabel}
                className={cn(
                  'grid shrink-0 place-items-center rounded-full bg-send text-send-ink outline-none hover:bg-action-hover pointer-fine:active:bg-action-press focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-composer disabled:pointer-events-none disabled:opacity-40',
                  primaryButtonSize,
                )}
              >
                {showStopPrimary ? (
                  <Square size={12} fill="currentColor" aria-hidden="true" />
                ) : sendAction.sending ? (
                  <Spinner size="sm" />
                ) : showVoicePrimary ? (
                  <VoiceWaveformGlyph />
                ) : (
                  <ArrowUp
                    size={19}
                    strokeWidth={2.5}
                    aria-hidden="true"
                  />
                )}
              </button>
            </div>
          )}
        </div>}
      </div>

      {!isMobile && (tools || usage)}

      <ConfirmDialog
        open={Boolean(prefill.pendingConfirmation)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) {
            prefill.dismissConfirmation()
          }
        }}
        title={m.chatExamples_replaceDraft_title()}
        description={m.chatExamples_replaceDraft_description()}
        cancelLabel={m.common_cancel()}
        confirmLabel={m.chatExamples_replaceDraft_confirm()}
        variant="primary"
        onConfirm={prefill.confirmReplace}
      />
    </div>
  )

  if (!welcome && !ios) return composer
  const hideWelcome = !welcome || Boolean(draft) || hasExtras || isVoiceActive
  return (
    <>
      <div
        className={cn('composer-welcome flex min-h-0 flex-1 flex-col overflow-y-auto', ios && 'composer-ios-welcome')}
        inert={Boolean(ios && hideWelcome)}
      >
        <div className="my-auto">
          <div className="composer-welcome-heading">
            {welcomeHeader ?? (
              <h1 className="text-center text-[23px] font-medium tracking-tight text-ink md:text-[28px]">
                {m.chat_welcome_g7()}
              </h1>
            )}
          </div>
          <div className="composer-suggestions flex w-full flex-col items-center md:order-last">
            {welcome && showStarterPrompts && (
              <WelcomeStarterPrompts
                key={draftKey}
                botId={effectiveBotId}
                teamId={teamId}
                onSelectPrompt={(text, verify) => {
                  prefill.offer({ text, requestId: createInvocationId() }, verify)
                }}
              />
            )}
          </div>
        </div>
      </div>
      {composer}
    </>
  )
}
