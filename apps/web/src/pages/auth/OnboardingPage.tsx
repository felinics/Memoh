import { NextStepIcon } from '@memohai/icon/ui'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { toast } from 'sonner'
import {
  Avatar3D,
  Badge,
  Button,
  CalloutBanner,
  DEFAULT_NEW_BOT_AVATAR,
  Input,
  SecretInput,
  SegmentedControl,
  SegmentedItem,
  Select,
  SettingsRow,
  SettingsSection,
  Spinner,
  TargetScope,
  cn,
  prefersReducedMotion,
  validateBotAvatarConfig,
  useIsMobileViewport,
  type BotAvatarConfig,
} from '@memohai/ui'
import {
  ArrowRight,
  CalendarDays,
  Check,
  Lightbulb,
  PenLine,
  Plus,
  ChevronRight,
  Monitor,
  Moon,
  Sun,
  Wifi,
} from 'lucide-react'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import {
  LLM_PROVIDER_CLIENT_TYPES,
  botCreateProgressPercent,
  currentWorkspaceSessionKey,
  invalidateAccessSessionCache,
  isManagedOAuthClientType,
  readBotCreation,
  readOnboardingSession,
  rememberDraftBot,
  shouldSkipFirstBot,
  updateOnboardingSession,
  useBotsQuery,
  useCompleteWorkspaceOnboardingMutation,
  useCreateProviderMutation,
  useCurrentTeamId,
  useDataPlaneUserQuery,
  useProvidersQuery,
  useTestProviderMutation,
  useUpdateDataPlaneUserMutation,
  useWorkspaceSessionKey,
  workspaceSessionKey,
  type BotCreateProgressState,
  type BotDetailResult,
} from '@/data'
import { activeEdition } from '@/editions'
import { useLocale, useMessages, type Locale, type Messages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { BotAvatarPicker, ResumeBotCreation, useBotCreation, useCreationModels } from '@/modules/bots/create'
import { RandomNameButton, randomCatName } from '@/modules/bots/create/BotIdentityFields'
import { canStartWebChat, hasBotPermission } from '@/modules/bots/shared/permissions'
import { prepareOnboardingMessage, writeComposerDraft } from '@/modules/chat'
import { BotAvatar, readBotAvatarConfig } from '@/shared/bot-avatar'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { LanguageSelect } from '@/shared/i18n/LanguageSelect'
import { ModelSelect } from '@/shared/model-select'
import { ProviderModelsStep } from './ProviderModelsStep'
import {
  ONBOARDING_GUEST_PATH,
  ONBOARDING_REPLAY_PATH,
  buildLoginRedirectPath,
  buildSessionPath,
  consumeReturnTo,
  markAppEntryAnimation,
  normalizeRoutePath,
  resolveReturnTo,
} from '@/shared/routing'
import { useTheme, type ThemePreference } from '@/shared/theme'
import { FirstBotIdentity, FirstBotNameForm } from './FirstBotIdentity'
import { readOnboardingDraft, type OnboardingDraft } from './onboarding-draft'
import { OnboardingLayout } from './OnboardingLayout'
import { useSetupRequest } from './use-setup-request'

function canOpenOnboardingBot(bot: BotDetailResult): boolean {
  return Boolean(bot.id && bot.status === 'ready' && bot.is_active === true
    && hasBotPermission(bot.current_user_permissions, 'chat'))
}

type OnboardingStepId = 'welcome' | 'provider' | 'bot' | 'avatar' | 'sessions' | 'complete'

interface FinishOptions {
  readonly newBot?: BotDetailResult
  readonly starterPrompt?: string
  readonly skipBot?: boolean
}

interface ProviderPreset {
  readonly id: string
  readonly label: string
  readonly name: string
  readonly clientType: string
  readonly baseUrl: string
}

interface StarterPrompt {
  readonly id: string
  readonly icon: 'pen' | 'calendar' | 'lightbulb'
  readonly title: Readonly<Record<Locale, string>>
  readonly prompt: Readonly<Record<Locale, string>>
}

const OSS_PROVIDER_PRESETS: readonly ProviderPreset[] = [
  {
    id: 'openai',
    label: 'OpenAI',
    name: 'OpenAI',
    clientType: 'openai-responses',
    baseUrl: '',
  },
  {
    id: 'anthropic',
    label: 'Anthropic',
    name: 'Anthropic',
    clientType: 'anthropic-messages',
    baseUrl: '',
  },
  {
    id: 'google',
    label: 'Google Gemini',
    name: 'Google Gemini',
    clientType: 'google-generative-ai',
    baseUrl: '',
  },
  {
    id: 'deepseek',
    label: 'DeepSeek',
    name: 'DeepSeek',
    clientType: 'openai-completions',
    baseUrl: 'https://api.deepseek.com/v1',
  },
  {
    id: 'openrouter',
    label: 'OpenRouter',
    name: 'OpenRouter',
    clientType: 'openai-completions',
    baseUrl: 'https://openrouter.ai/api/v1',
  },
]

const ONBOARDING_STARTER_PROMPTS: readonly StarterPrompt[] = [
  {
    id: 'polish-writing',
    icon: 'pen',
    title: {
      en: 'Polish my writing',
      zh: '润色一段文字',
      ja: '文章を整える',
    },
    prompt: {
      en: 'Make this text clearer and more concise while keeping my tone. Explain the main changes afterwards:\n\n',
      zh: '帮我把下面这段文字改得更清楚、更简洁，保留我的语气，最后说明主要改了哪里：\n\n',
      ja: '次の文章を、私の口調を保ったまま、より分かりやすく簡潔にしてください。最後に主な変更点を説明してください：\n\n',
    },
  },
  {
    id: 'plan-my-week',
    icon: 'calendar',
    title: {
      en: 'Plan my week',
      zh: '安排这一周',
      ja: '今週の計画',
    },
    prompt: {
      en: 'Help me plan this week. Ask me about my deadlines and commitments first, then propose a realistic day-by-day schedule.',
      zh: '帮我安排这一周。先问我有哪些截止日期和固定安排，再给出一份切实可行的每日计划。',
      ja: '今週の計画を手伝ってください。まず締め切りや予定を質問し、そのうえで無理のない日ごとのスケジュールを提案してください。',
    },
  },
  {
    id: 'explain-concept',
    icon: 'lightbulb',
    title: {
      en: 'Explain a concept',
      zh: '讲清楚一个概念',
      ja: '概念をわかりやすく',
    },
    prompt: {
      en: 'Explain a concept to me step by step, starting from what I already know. Ask me which concept and how familiar I am with it first.',
      zh: '一步步给我讲清楚一个概念，从我已经知道的部分讲起。先问我想了解哪个概念、我对它有多熟悉。',
      ja: 'ある概念を、私がすでに知っていることから順を追って説明してください。まず、どの概念か、どのくらい知っているかを質問してください。',
    },
  },
]

function readQueryParam(searchStr: string, key: string): string {
  return new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    .get(key)
    ?.trim() ?? ''
}

function parseStepIndex(raw: string, stepCount: number): number {
  if (!raw) return 0
  const parsed = Number.parseInt(raw, 10)
  if (!Number.isInteger(parsed)) return 0
  return Math.max(0, Math.min(stepCount - 1, parsed))
}

function resolveProgressStageLabel(
  progressState: BotCreateProgressState,
  applyingSettings: boolean,
  m: Messages,
): string {
  if (applyingSettings) return m.bots_create_line_applyingSettings()
  const phase = progressState.progress?.phase
  switch (phase) {
    case 'pulling':
      return m.bots_create_line_pulling()
    case 'creating':
      return m.bots_create_line_creating()
    case 'restoring':
      return m.bots_create_line_restoring()
    case 'complete':
      return m.bots_create_line_creating()
    default:
      return progressState.bot ? m.bots_create_line_botCreated() : m.bots_createBotSettingUp()
  }
}

function extractCreatedProviderId(result: unknown): string {
  if (!result || typeof result !== 'object' || Array.isArray(result)) return ''
  const record = result as Record<string, unknown>
  if (typeof record.id === 'string' && record.id.trim()) return record.id.trim()
  if (record.provider && typeof record.provider === 'object' && !Array.isArray(record.provider)) {
    const nested = record.provider as Record<string, unknown>
    if (typeof nested.id === 'string' && nested.id.trim()) return nested.id.trim()
  }
  return ''
}

function StarterIcon({ kind }: { readonly kind: StarterPrompt['icon'] }) {
  switch (kind) {
    case 'pen':
      return <PenLine size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
    case 'calendar':
      return <CalendarDays size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
    case 'lightbulb':
      return <Lightbulb size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
  }
}

export function OnboardingPage() {
  const { path, searchStr } = useRouterState({
    select: ({ location }) => ({ path: normalizeRoutePath(location.pathname), searchStr: location.searchStr }),
  })
  const scope = useWorkspaceSessionKey()
  if (path !== '/onboarding' && path !== ONBOARDING_REPLAY_PATH) return null
  return <OnboardingSession key={path + scope} path={path} scope={scope} searchStr={searchStr} />
}

function OnboardingSession({ path, scope, searchStr }: { path: string; scope: string; searchStr: string }) {
  const m = useMessages()
  const router = useRouter()
  const replay = path === ONBOARDING_REPLAY_PATH
  // Keep real creation recovery tied to the actor, but leave their first-run
  // draft and completion state untouched when trying the flow again.
  const draftScope = replay && scope ? `replay:${scope}` : scope
  const { supportsMultiTeam, supportsPlatformAccount } = activeEdition.authProvider
  const { teamId } = useCurrentTeamId()
  const captureRequest = useSetupRequest(teamId)
  const { preference: themePreference, setPreference: setThemePreference, isDark } = useTheme()
  const { locale } = useLocale()
  const isMobile = useIsMobileViewport()

  // Only prompt for a provider when the workspace has no preconfigured models.
  const includeProviderStep = !supportsPlatformAccount
  const steps: readonly OnboardingStepId[] = includeProviderStep
    ? ['welcome', 'provider', 'bot', 'complete']
    : ['welcome', 'bot', 'avatar', 'sessions', 'complete']

  const returnToParam = readQueryParam(searchStr, 'return_to')
  const rawStepParam = readQueryParam(searchStr, 'step')
  const [initial] = useState(() => readOnboardingSession(draftScope))
  const [guestIdentity] = useState(() => {
    if (!replay || !ONBOARDING_GUEST_PATH || readQueryParam(searchStr, 'from') !== 'guest') return
    const { botName, botAvatar } = readOnboardingDraft(readOnboardingSession(ONBOARDING_GUEST_PATH).draft)
    if (botName?.trim() && botAvatar) return { botName, botAvatar }
  })
  const [initialDraft] = useState<OnboardingDraft>(() => guestIdentity ?? readOnboardingDraft(initial.draft))
  useEffect(() => {
    if (!guestIdentity || !draftScope || !ONBOARDING_GUEST_PATH) return
    updateOnboardingSession(draftScope, { draft: guestIdentity })
    updateOnboardingSession(ONBOARDING_GUEST_PATH, null)
  }, [draftScope, guestIdentity])
  const [suggestedName] = useState(() => randomCatName())
  const [draftName, setBotName] = useState(initialDraft.botName)
  const botName = draftName ?? suggestedName
  // An older draft can refer to a different Bot than the pending creation.
  // Finish the pending request before offering any completed Bot.
  const [selectedBotId, setSelectedBotId] = useState(() =>
    readBotCreation(scope, 'onboarding') ? undefined : initialDraft.createdBot?.id,
  )
  const savedIndex = parseStepIndex(rawStepParam || String(initial.step ?? 0), steps.length)

  const createProvider = useCreateProviderMutation()
  const testProvider = useTestProviderMutation()
  const OtherTeamActions = activeEdition.slots.switchWorkspace
  const updateDataPlaneUser = useUpdateDataPlaneUserMutation()
  const completeWorkspace = useCompleteWorkspaceOnboardingMutation()

  // Registration provisions the initial team. The access gate resolves
  // membership before this page opens. Keep legacy step numbers for links.
  const firstStep = includeProviderStep ? 0 : steps.indexOf('bot')
  const requestedIndex = Math.max(firstStep, savedIndex)
  const readiness = activeEdition.useReadiness(teamId, supportsMultiTeam && Boolean(teamId))
  const { query: runtimeQuery, failed: runtimeFailed } = readiness
  const runtimeUnauthorized = readiness.state === 'unauthorized'
  const runtimeReady = !supportsMultiTeam || readiness.state === 'active'

  const dataPlaneUserQuery = useDataPlaneUserQuery({
    enabled: runtimeReady,
    teamId: teamId || undefined,
  })
  const providersQuery = useProvidersQuery({
    enabled: runtimeReady && includeProviderStep,
    teamId: teamId || undefined,
  })
  const { modelsQuery, catalogError, catalogReady, chatModels, defaultModelId } = useCreationModels({
    teamId, enabled: runtimeReady, usePlatformDefault: supportsPlatformAccount,
  })
  const botsQuery = useBotsQuery({
    enabled: runtimeReady,
    teamId: teamId || undefined,
    verifyOnOpen: true,
    verifyOnFocus: true,
  })
  // Restore only the identity. On another visit the Bot might have been
  // deleted, renamed or unshared. A persisted query snapshot is not proof.
  const botsLoaded = botsQuery.isFetchedAfterMount && botsQuery.isSuccess
  const bots = botsLoaded ? botsQuery.data.items ?? [] : []
  const selectedBot = selectedBotId ? bots.find((bot) => bot.id === selectedBotId) : undefined
  const createdBot = selectedBot && canOpenOnboardingBot(selectedBot) ? selectedBot : undefined
  // A copied link can land past naming without a draft. A suggested name
  // becomes a draft only when the user edits it or accepts it.
  const requestedStep = steps[requestedIndex]
  const needsBot = !createdBot && (requestedStep === 'complete'
    || ((requestedStep === 'avatar' || requestedStep === 'sessions') && !draftName?.trim()))
  const verifying = needsBot && selectedBotId && !botsLoaded
  const stepIndex = supportsMultiTeam && createdBot
    ? steps.indexOf('complete')
    : needsBot && !verifying ? steps.indexOf('bot') : requestedIndex
  const activeStep: OnboardingStepId = needsBot ? 'bot' : steps[stepIndex] ?? 'welcome'

  // OSS provider step state
  const [selectedPresetId, setSelectedPresetId] = useState('openai')
  const [providerName, setProviderName] = useState('OpenAI')
  const [clientType, setClientType] = useState<string>('openai-responses')
  const [apiKey, setApiKey] = useState('')
  const [baseUrl, setBaseUrl] = useState('')
  const [savedProviderId, setSavedProviderId] = useState('')
  const [showModels, setShowModels] = useState(false)
  const [providerTestStatus, setProviderTestStatus] = useState<'idle' | 'ok' | 'failed'>('idle')
  const [savingProviderFlow, setSavingProviderFlow] = useState(false)

  // Bot step state (draft persisted in sessionStorage across refreshes)
  const [botAvatar, setBotAvatar] = useState<BotAvatarConfig>(
    () => initialDraft.botAvatar ?? { ...DEFAULT_NEW_BOT_AVATAR },
  )
  const [newBotMode, setNewBotMode] = useState(initialDraft.newBotMode ?? false)
  const [selectedModelId, setSelectedModelId] = useState(() => initialDraft.selectedModelId ?? '')
  const [modelTouched, setModelTouched] = useState(() => Boolean(initialDraft.modelTouched))

  const [createError, setCreateError] = useState<unknown>(null)

  const [completion, setCompletion] = useState<FinishOptions | null>(null)
  const finishing = completion !== null
  // StepExitShell exits in 140ms. The workbench owns the 450ms entrance.
  const exitDurationMs = prefersReducedMotion() ? 0 : 140
  const saving = useRef(false)
  const [stepError, setStepError] = useState('')

  const manualClientTypes = LLM_PROVIDER_CLIENT_TYPES.filter(
    (item) => !isManagedOAuthClientType(item.value),
  )
  const existingProviders = providersQuery.data ?? []
  const owned = bots.filter((bot) => bot.id && scope
    && workspaceSessionKey(bot.owner_user_id, teamId) === scope)
  const ready = owned.find(canOpenOnboardingBot)
  // Only self-hosted provider setup can continue with an existing Bot.
  const existingBots = supportsMultiTeam ? [] : bots.filter(canOpenOnboardingBot).sort((a, b) =>
    Number(canStartWebChat(b.current_user_permissions)) - Number(canStartWebChat(a.current_user_permissions)),
  )
  const choosingBot = existingBots.length > 0 && !newBotMode
  // A lost tab can leave an owned Bot provisioning on the server. Only
  // propose a unique target. The user still has to choose to resume it.
  const unfinished = owned.filter((bot) => bot.status === 'creating' || bot.status === 'failed')
  const resumable = unfinished.find((bot) => bot.id === selectedBotId)
    ?? (!replay && !ready && !initial.restarted && !initialDraft.botName && unfinished.length === 1 ? unfinished[0] : undefined)

  // Only the self-hosted form offers model selection. A legacy draft
  // must not silently override the current workspace default or block submit.
  const manualModel = includeProviderStep && (modelTouched || Boolean(selectedModelId))
  const modelDeferred = manualModel && !selectedModelId
  const effectiveModelId = manualModel ? selectedModelId : defaultModelId
  const staleChoice = Boolean(manualModel && catalogReady && selectedModelId && !chatModels.some((item) => item.id === selectedModelId))
  const canSubmitModel = supportsPlatformAccount
    ? !modelsQuery.isPending
    : modelDeferred || (catalogReady && !staleChoice)

  function selectBot(bot: BotDetailResult) {
    if (!bot.id || !canOpenOnboardingBot(bot)) return
    saveDraft({ createdBot: { id: bot.id } })
    if (supportsPlatformAccount) {
      void finishOnboarding({ newBot: bot })
      return
    }
    setSelectedBotId(bot.id)
    navigateToStep(steps.indexOf('complete'))
  }

  const serverOnboardingCompleted = dataPlaneUserQuery.data?.metadata?.onboarding_completed === true
  const creation = useBotCreation({
    flow: 'onboarding',
    scope,
    teamId,
    existingBotId: createdBot ? undefined : resumable?.id,
    onSuccess: selectBot,
    onError: (error) => {
      setCreateError(error)
      const view = formatLocalizedApiError(error, m.bots_create_failedSubtitle())
      setStepError(view.message)
      if (includeProviderStep) toastApiError(error, m.bots_create_failedSubtitle())
    },
  })
  const { busy: creatingBot, applying: applyingSettings, progress: progressState } = creation

  // The team may finish provisioning here or another tab may finish setup.
  // Never interrupt a creation stream, pending model save or completion page.
  const setupNotNeeded = (serverOnboardingCompleted && !initial.restarted)
    || (supportsMultiTeam && botsLoaded && shouldSkipFirstBot(scope, bots, initial))
  const returnToWorkspace =
    !replay
    && runtimeReady
    && setupNotNeeded
    && !creation.pending
    && !verifying
    && !createdBot
    && !creatingBot
    && !finishing

  function saveDraft(patch: Partial<OnboardingDraft>) {
    const draft: OnboardingDraft = {
      newBotMode,
      botName,
      botAvatar,
      selectedModelId,
      modelTouched,
      createdBot: createdBot?.id ? { id: createdBot.id } : null,
      ...patch,
    }
    updateOnboardingSession(draftScope, { draft })
  }

  function navigateToStep(nextIndex: number) {
    const clamped = Math.max(0, Math.min(steps.length - 1, nextIndex))
    const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    params.set('step', String(clamped))
    setStepError('')
    router.history.replace(`${path}?${params.toString()}`)
  }

  useEffect(() => {
    updateOnboardingSession(draftScope, { step: stepIndex })
  }, [draftScope, stepIndex])

  // Onboarding stays mounted while the next route loads. Restoring its
  // step after navigation would redirect the user back to the first step.
  useEffect(() => {
    if (returnToWorkspace || rawStepParam === String(stepIndex)) return
    if (normalizeRoutePath(router.history.location.pathname) !== path) return
    const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    params.set('step', String(stepIndex))
    router.history.replace(`${path}?${params.toString()}`)
  }, [path, rawStepParam, returnToWorkspace, router, searchStr, stepIndex])

  useEffect(() => {
    if (!runtimeUnauthorized || normalizeRoutePath(router.history.location.pathname) !== path) return
    router.history.replace(buildLoginRedirectPath(returnToParam || path))
  }, [path, returnToParam, router, runtimeUnauthorized])

  // Avoid a stale ONBOARDING_IN_PROGRESS lock trapping reloads after completion.
  useEffect(() => {
    if (!returnToWorkspace || normalizeRoutePath(router.history.location.pathname) !== path) return
    updateOnboardingSession(draftScope, null)
    router.history.replace(consumeReturnTo(returnToParam, '/'))
  }, [draftScope, path, returnToParam, router, returnToWorkspace])

  function handleBotNameChange(next: string) {
    setBotName(next)
    saveDraft({ botName: next })
  }

  function handleAvatarPatch(patch: Partial<BotAvatarConfig>) {
    const next = { ...botAvatar, ...patch }
    setBotAvatar(next)
    saveDraft({ botAvatar: next })
  }

  function handleModelChange(nextModelId: string) {
    setSelectedModelId(nextModelId)
    setModelTouched(true)
    saveDraft({ selectedModelId: nextModelId, modelTouched: true })
  }

  function applyProviderPreset(preset: ProviderPreset | null) {
    setSavedProviderId('')
    setProviderTestStatus('idle')
    setStepError('')
    if (!preset) {
      setSelectedPresetId('custom')
      setProviderName('')
      setClientType('openai-responses')
      setBaseUrl('')
      return
    }
    setSelectedPresetId(preset.id)
    setProviderName(preset.name)
    setClientType(preset.clientType)
    setBaseUrl(preset.baseUrl)
  }

  async function finishOnboarding(options: FinishOptions = {}) {
    if (saving.current || finishing || !runtimeReady) return
    const resolvedBot = options.skipBot ? undefined : options.newBot ?? createdBot
    if (supportsPlatformAccount && !resolvedBot?.id) return
    saving.current = true
    const { isCurrent, authVersion } = captureRequest()
    const stillHere = () => isCurrent() && scope === currentWorkspaceSessionKey()
    if (!options.newBot) creation.cancel()
    setStepError('')
    setCreateError(null)
    setCompletion(options)
    const exit = exitDurationMs > 0
      ? new Promise<void>((resolve) => window.setTimeout(resolve, exitDurationMs))
      : undefined

    try {
      if (supportsMultiTeam) {
        if (!replay) await completeWorkspace.mutateAsync({ scope, teamId, authVersion })
      } else {
        await updateDataPlaneUser.mutateAsync({ body: { metadata: { onboarding_completed: true } } })
      }
      if (!stillHere()) return
      updateOnboardingSession(draftScope, null)
      await Promise.all([invalidateAccessSessionCache(), exit])
    } catch (error) {
      if (!stillHere()) return
      if (options.newBot) setSelectedBotId(options.newBot.id)
      setCompletion(null)
      const view = formatLocalizedApiError(error, m.onboarding_complete_saveFailed())
      setStepError(view.message)
      if (includeProviderStep) toastApiError(error, m.onboarding_complete_saveFailed())
      return
    } finally {
      saving.current = false
      if (!stillHere()) setCompletion(null)
    }

    // Keep the original task across failed saves. Only an explicit starter or
    // model-settings action should override the link that brought the user here.
    if (!stillHere()) return
    // Handles can be reassigned to another Bot while completion is saving.
    const botTarget = resolvedBot?.id ? buildSessionPath(resolvedBot.id) : ''
    let target = replay ? botTarget || '/' : consumeReturnTo(returnToParam, botTarget || '/')
    if (botTarget && options.starterPrompt && resolvedBot?.id) {
      // The Bot route opens its main conversation when one exists. Starters
      // belong to a new draft and must leave that session and its text alone.
      const result = writeComposerDraft(resolvedBot.id, 'primary', options.starterPrompt, { onlyIfEmpty: true })
      if (result === 'occupied') toast.info(m.onboarding_complete_keptDraft())
      if (result === 'failed') toast.error(m.chat_draftRecoveryFailed())
      rememberDraftBot(scope, resolvedBot.id)
      target = '/'
    } else if (supportsPlatformAccount && resolvedBot?.id && target === botTarget
      && (replay || (!initial.restarted && !serverOnboardingCompleted && owned.every(bot => bot.id === resolvedBot.id)))) {
      prepareOnboardingMessage(resolvedBot.id, m.onboarding_bot_firstMessage({
        name: resolvedBot.display_name || resolvedBot.name || botName,
      }))
    }
    markAppEntryAnimation()
    router.history.replace(target, options.starterPrompt ? { openSelectedDraft: true } : undefined)
  }

  async function ensureSavedProviderId(): Promise<string> {
    if (savedProviderId) return savedProviderId
    const name = providerName.trim()
    const key = apiKey.trim()
    const created = await createProvider.mutateAsync({
      body: {
        name,
        client_type: clientType,
        config: {
          api_key: key,
          ...(baseUrl.trim() ? { base_url: baseUrl.trim() } : {}),
        },
      },
      teamId: teamId || undefined,
    })
    const id = extractCreatedProviderId(created)
    if (id) {
      setSavedProviderId(id)
    }
    return id
  }

  async function handleTestProvider() {
    if (!runtimeReady || savingProviderFlow || testProvider.isPending) return
    const name = providerName.trim()
    const key = apiKey.trim()
    if (!name || !key) {
      setStepError(m.onboarding_provider_form_requiredError())
      return
    }
    setStepError('')
    setProviderTestStatus('idle')
    try {
      const id = await ensureSavedProviderId()
      if (!id) {
        setProviderTestStatus('failed')
        return
      }
      await testProvider.mutateAsync({ id, teamId: teamId || undefined })
      setProviderTestStatus('ok')
    } catch (error) {
      setProviderTestStatus('failed')
      const view = formatLocalizedApiError(error, m.provider_testFailed())
      setStepError(view.message)
      toastApiError(error, m.provider_testFailed())
    }
  }

  async function handleSaveProvider(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!runtimeReady || savingProviderFlow) return
    setStepError('')
    const name = providerName.trim()
    const key = apiKey.trim()
    if (!name || !key) {
      setStepError(m.onboarding_provider_form_requiredError())
      return
    }
    setSavingProviderFlow(true)
    try {
      if (!await ensureSavedProviderId()) throw new Error(m.onboarding_provider_form_saveFailed())
      setShowModels(true)
    } catch (error) {
      const view = formatLocalizedApiError(error, m.onboarding_provider_form_saveFailed())
      setStepError(view.message)
      toastApiError(error, m.onboarding_provider_form_saveFailed())
    }
    setSavingProviderFlow(false)
  }

  function changeBotMode(create: boolean) {
    setNewBotMode(create)
    saveDraft({ newBotMode: create })
  }

  function startBotCreation() {
    if (!runtimeReady || !botsLoaded || !canSubmitModel || creatingBot || finishing) return
    const trimmed = botName.trim()
    if (!trimmed) {
      setStepError(m.bots_displayNamePlaceholder())
      return
    }
    setStepError('')
    setCreateError(null)
    saveDraft({ botName: trimmed })
    void creation.start({ displayName: trimmed, avatar: botAvatar, modelId: effectiveModelId })
  }

  function handleCreateFirstBot(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (supportsPlatformAccount && activeStep === 'bot') {
      const name = botName.trim()
      if (!name || !botsLoaded || creatingBot || finishing) return
      handleBotNameChange(name)
      navigateToStep(steps.indexOf('avatar'))
      return
    }
    if (!choosingBot) startBotCreation()
  }

  const runtimeGateActive = !runtimeReady
  const canReturnToList = activeStep === 'bot' && newBotMode && existingBots.length > 0
  const reviewingIdentity = activeStep === 'avatar' || activeStep === 'sessions'
  const canStepBack = (includeProviderStep || reviewingIdentity) && !runtimeGateActive && !verifying && (canReturnToList || stepIndex > firstStep)
    && !creatingBot && !creation.pending && !savingProviderFlow && !testProvider.isPending && !finishing

  function goBack() {
    if (activeStep === 'provider' && showModels) {
      setShowModels(false)
      return
    }
    if (reviewingIdentity) setCreateError(null)
    if (canReturnToList) {
      setStepError('')
      setCreateError(null)
      changeBotMode(false)
      return
    }
    if (activeStep === 'complete') changeBotMode(false)
    navigateToStep(stepIndex - 1)
  }

  useMobileBackHandler(
    () => {
      if (!canStepBack) return false
      goBack()
      return true
    },
    isMobile && canStepBack,
  )

  if (returnToWorkspace) return null

  const preparingChat = supportsPlatformAccount && (creatingBot || Boolean(completion?.newBot))
  const pending = creation.pending
  const restoring = pending && 'botId' in pending
  const pendingAvatar = restoring ? null : validateBotAvatarConfig(pending?.avatar)
  const pendingBot = completion?.newBot ?? progressState.bot ?? (restoring ? bots.find((item) => item.id === pending.botId) : undefined)
  const pendingName = pendingBot?.display_name || pendingBot?.name || (restoring ? '' : pending?.displayName || botName.trim())
  const showIdentity = supportsPlatformAccount && (preparingChat ? Boolean(pendingName) : botsLoaded && !pending)
  const identityAvatar = preparingChat
    ? readBotAvatarConfig(pendingBot?.metadata) ?? pendingAvatar ?? botAvatar
    : botAvatar
  const heading = (() => {
    if (runtimeGateActive) return { title: readiness.title, subtitle: readiness.subtitle }
    switch (activeStep) {
      case 'welcome':
        return { title: m.onboarding_welcome_title(), subtitle: m.onboarding_welcome_subtitle() }
      case 'provider':
        if (showModels) return { title: m.models_title(), subtitle: providerName }
        return { title: m.onboarding_provider_title(), subtitle: m.onboarding_provider_description() }
      case 'sessions':
      case 'avatar':
      case 'bot': {
        if (showIdentity) return {}
        const preview = !restoring && (
          <Avatar3D
            config={pendingAvatar ?? botAvatar}
            seedKey="onboarding-bot-preview"
            size={88}
            isDark={isDark}
            gazeScope="window"
            reducedMotion={prefersReducedMotion()}
          />
        )
        if (creatingBot || completion?.newBot) {
          return {
            title: pendingName ? m.bots_create_terminalTitle({ name: pendingName }) : m.bots_createBotSettingUp(),
            hero: pendingBot ? <BotAvatar bot={pendingBot} size={88} gazeScope="window" /> : preview,
          }
        }
        if (pending) return { title: m.bots_create_resumeSetup() }
        if (!botsLoaded) return { title: m.onboarding_welcome_title() }
        if (choosingBot) return { title: m.chat_selectBot(), subtitle: m.onboarding_bot_chooseHint() }
        return { title: existingBots.length ? m.bots_createBot() : m.onboarding_bot_title() }
      }
      case 'complete': {
        const name = createdBot?.display_name || createdBot?.name || botName.trim()
        return {
          hero: <BotAvatar bot={createdBot} size={84} gazeScope="window" clickToPoke />,
          title: m.onboarding_complete_title({ name }),
          subtitle: includeProviderStep && chatModels.length > 0 ? m.onboarding_complete_examplesHint() : undefined,
        }
      }
    }
  })()
  const hasReturnPage = !replay && Boolean(resolveReturnTo(returnToParam, ''))
  const progressPercent = progressState.progress?.phase === 'pulling' && !applyingSettings
    ? botCreateProgressPercent(progressState.progress)
    : 0

  return (
    <TargetScope prefix="onboarding">
      <OnboardingLayout
        {...heading}
        exitDurationMs={finishing ? exitDurationMs : 0}
        className={supportsPlatformAccount ? 'bg-page' : undefined}
        showPreferences={supportsPlatformAccount
          ? activeStep === 'bot' && !preparingChat && !pending
          : activeStep !== 'welcome'}
        onBack={canStepBack && !showIdentity ? goBack : undefined}
        backLabel={activeStep === 'complete' ? m.onboarding_complete_chooseAnother()
          : canReturnToList ? m.chat_selectBot() : m.onboarding_prev()}
      >
        {stepError && !runtimeGateActive && !preparingChat && (
          <CalloutBanner
            tone="danger"
            className="mb-4"
            description={stepError}
            details={<ErrorCorrelation error={createError ?? completeWorkspace.error} compact />}
          />
        )}

        {!runtimeGateActive && activeStep === 'bot' && botsLoaded && selectedBotId && !createdBot && !creatingBot && !pending && (
          <p className="mb-2 text-center text-sm text-ink-2" role="status">{m.bots_create_notAvailable()}</p>
        )}
        {runtimeGateActive ? (
          <div className="flex flex-col items-center gap-4 py-6 text-center">
            {!runtimeFailed && (
              <Spinner size="page" />
            )}
            {runtimeFailed && (
              <ErrorCorrelation error={runtimeQuery.error ?? runtimeQuery.data} compact />
            )}
            <div className="flex flex-wrap items-center justify-center gap-2 pt-1">
              {OtherTeamActions && <OtherTeamActions teamId={teamId} />}
              <Button
                type="button"
                variant="secondary"
                size="sm"
                onClick={() => void runtimeQuery.refetch()}
                disabled={runtimeQuery.isFetching}
              >
                {m.auth_instance_retry()}
              </Button>
            </div>
          </div>
        ) : activeStep === 'welcome' ? (
          <div className="flex flex-1 flex-col gap-4 md:flex-none">
            <div className="flex flex-col gap-1.5">
              <span className="text-[13px] font-medium text-ink-2">
                {m.onboarding_appearance_theme()}
              </span>
              <SegmentedControl label={m.onboarding_appearance_theme()} size="lg" className="w-full">
                {(['system', 'light', 'dark'] as const).map((pref: ThemePreference) => (
                  <SegmentedItem
                    key={pref}
                    active={themePreference === pref}
                    className="flex-1"
                    onClick={() => setThemePreference(pref)}
                  >
                    {pref === 'system' ? <Monitor size={15} aria-hidden="true" />
                      : pref === 'light' ? <Sun size={15} aria-hidden="true" /> : <Moon size={15} aria-hidden="true" />}
                    {pref === 'system'
                      ? m.v15_userMenu_themeSystem()
                      : pref === 'light'
                        ? m.v15_userMenu_themeLight()
                        : m.v15_userMenu_themeDark()}
                  </SegmentedItem>
                ))}
              </SegmentedControl>
            </div>

            <div className="flex items-center justify-between gap-3 rounded-xl border border-card-border bg-rail px-3 py-2">
              <span className="text-[13px] text-ink-2">{m.onboarding_appearance_language()}</span>
              <LanguageSelect syncWithAccount={supportsPlatformAccount} />
            </div>

            <div className="mt-2 flex items-center justify-between gap-2">
              <Button
                type="button"
                variant="ghost"
                disabled={finishing}
                loading={finishing}
                onClick={() => void finishOnboarding()}
              >
                {m.onboarding_skip()}
              </Button>
              <Button
                type="button"
                variant="primary"
                className="auth-native-cta max-md:w-full"
                disabled={finishing}
                onClick={() => navigateToStep(stepIndex + 1)}
              >
                {m.onboarding_next()}
              </Button>
            </div>
          </div>
        ) : activeStep === 'provider' && showModels ? (
          <ProviderModelsStep providerId={savedProviderId} clientType={clientType} onContinue={id => {
            if (id) handleModelChange(id)
            navigateToStep(stepIndex + 1)
          }} />
        ) : activeStep === 'provider' ? (
          <form onSubmit={handleSaveProvider} className="flex flex-1 flex-col gap-3.5 md:flex-none">
            {existingProviders.length > 0 && (
              <div className="flex items-center gap-2 rounded-xl border border-card-border bg-rail px-3 py-2 text-[13px] text-ink-2">
                <Check size={14} className="shrink-0 text-status-ok" aria-hidden="true" />
                <span>{`${m.provider_gallery_configured()} (${existingProviders.length})`}</span>
              </div>
            )}

            <div className="flex flex-wrap gap-1.5">
              {OSS_PROVIDER_PRESETS.map((preset) => (
                <Button
                  key={preset.id}
                  type="button"
                  size="xs"
                  variant={selectedPresetId === preset.id ? 'primary' : 'secondary'}
                  disabled={savingProviderFlow || testProvider.isPending}
                  onClick={() => applyProviderPreset(preset)}
                >
                  {preset.label}
                </Button>
              ))}
              <Button
                type="button"
                size="xs"
                variant={selectedPresetId === 'custom' ? 'primary' : 'secondary'}
                disabled={savingProviderFlow || testProvider.isPending}
                onClick={() => applyProviderPreset(null)}
              >
                {m.onboarding_provider_custom()}
              </Button>
            </div>

            <div className="flex flex-col gap-1.5">
              <label htmlFor="onboard-provider-name" className="text-[13px] font-medium text-ink-2">
                {m.onboarding_provider_form_name()}
              </label>
              <Input
                id="onboard-provider-name"
                placeholder={m.onboarding_provider_form_namePlaceholder()}
                value={providerName}
                onChange={(event) => {
                  setProviderName(event.target.value)
                  setSavedProviderId('')
                  setProviderTestStatus('idle')
                }}
                disabled={savingProviderFlow || testProvider.isPending}
              />
            </div>

            <div className="flex items-center justify-between gap-3 rounded-xl border border-card-border bg-rail px-3 py-2">
              <span className="text-[13px] text-ink-2">
                {m.onboarding_provider_form_clientType()}
              </span>
              <Select
                label={m.onboarding_provider_form_clientType()}
                value={clientType}
                options={manualClientTypes}
                onValueChange={(next) => {
                  setClientType(next)
                  setSavedProviderId('')
                  setProviderTestStatus('idle')
                }}
                disabled={savingProviderFlow || testProvider.isPending}
              />
            </div>

            <div className="flex flex-col gap-1.5">
              <label htmlFor="onboard-provider-key" className="text-[13px] font-medium text-ink-2">
                {m.onboarding_provider_form_apiKey()}
              </label>
              <SecretInput
                id="onboard-provider-key"
                value={apiKey}
                onChange={(next) => {
                  setApiKey(next)
                  setSavedProviderId('')
                  setProviderTestStatus('idle')
                }}
                placeholder={m.onboarding_provider_form_apiKeyPlaceholder()}
                showLabel={m.common_show()}
                hideLabel={m.common_hide()}
                disabled={savingProviderFlow || testProvider.isPending}
              />
            </div>

            <div className="flex flex-col gap-1.5">
              <label htmlFor="onboard-provider-url" className="text-[13px] font-medium text-ink-2">
                {`${m.onboarding_provider_form_baseUrl()} (${m.common_optional()})`}
              </label>
              <Input
                id="onboard-provider-url"
                placeholder={m.onboarding_provider_form_baseUrlPlaceholder()}
                value={baseUrl}
                onChange={(event) => {
                  setBaseUrl(event.target.value)
                  setSavedProviderId('')
                  setProviderTestStatus('idle')
                }}
                disabled={savingProviderFlow || testProvider.isPending}
              />
            </div>

            <div className="flex items-center justify-between gap-2 pt-0.5">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                leadingIcon={<Wifi size={13.5} aria-hidden="true" />}
                loading={testProvider.isPending}
                disabled={savingProviderFlow || testProvider.isPending || !providerName.trim() || !apiKey.trim()}
                onClick={() => void handleTestProvider()}
              >
                {m.provider_testConnection()}
              </Button>
              {providerTestStatus === 'ok' && (
                <Badge variant="ok" size="xs">
                  <Check size={11} aria-hidden="true" />
                  {m.provider_reachable()}
                </Badge>
              )}
              {providerTestStatus === 'failed' && (
                <Badge variant="danger" size="xs">
                  {m.provider_unreachable()}
                </Badge>
              )}
            </div>

            <div className="mt-2 flex items-center justify-between gap-2">
              <Button
                type="button"
                variant="ghost"
                disabled={savingProviderFlow || testProvider.isPending}
                onClick={() => navigateToStep(stepIndex + 1)}
              >
                {m.onboarding_skip()}
              </Button>
              <div className="flex-1 text-right">
                <Button
                  type="submit"
                  variant="primary"
                  className="auth-native-cta max-md:w-full"
                  loading={savingProviderFlow}
                  disabled={savingProviderFlow || testProvider.isPending || !providerName.trim() || !apiKey.trim()}
                >
                  {savingProviderFlow ? m.onboarding_provider_form_saving() : m.onboarding_provider_form_save()}
                </Button>
              </div>
            </div>
          </form>
        ) : activeStep === 'bot' || reviewingIdentity ? (
          showIdentity ? (
            <FirstBotIdentity
              onBack={canStepBack ? goBack : undefined}
              stage={preparingChat ? 'preparing' : activeStep === 'bot' ? 'name' : activeStep}
              onContinue={() => navigateToStep(steps.indexOf('sessions'))}
              name={(preparingChat && pendingName) || botName.trim()}
              avatar={identityAvatar}
              onAvatarChange={handleAvatarPatch}
            >
              {preparingChat ? (
                <div className="flex h-13 items-center justify-center text-sm text-ink-2" role="status">
                  {m.onboarding_bot_preparingChat()}
                </div>
              ) : activeStep === 'sessions' ? (
                <div className="flex flex-col items-center gap-3">
                  <Button
                    variant="primary"
                    size="lg"
                    className="auth-native-cta h-11 w-full"
                    trailingIcon={<NextStepIcon size={16} aria-hidden />}
                    onClick={startBotCreation}
                    loading={!canSubmitModel}
                    disabled={finishing || !canSubmitModel || !botName.trim()}
                  >
                    {createError ? m.bots_create_retry() : m.onboarding_bot_startChat()}
                  </Button>
                </div>
              ) : activeStep === 'bot' && (
                <FirstBotNameForm
                  name={botName}
                  disabled={finishing}
                  onChange={handleBotNameChange}
                  onSubmit={handleCreateFirstBot}
                />
              )}
            </FirstBotIdentity>
          ) : creatingBot ? (
            <div className="flex flex-col items-center gap-4" role="status">
              <span className="flex items-center gap-2 text-sm text-ink-2">
                {progressPercent === 0 && <Spinner aria-hidden />}
                {resolveProgressStageLabel(progressState, applyingSettings, m)}
              </span>
              {progressPercent > 0 && (
                <progress className="h-1.5 w-full accent-accent" value={progressPercent} max={100}
                  aria-label={m.bots_create_line_pulling()} />
              )}
            </div>
          ) : creation.pending ? (
            <ResumeBotCreation
              creation={creation}
              discardLabel={supportsMultiTeam ? m.onboarding_bot_discardSetup() : undefined}
              onDiscard={() => {
                setCreateError(null)
                setStepError('')
              }}
            />
          ) : (
            <div className="flex flex-col gap-2">
              {!botsLoaded ? (
                <div className="flex flex-col items-center gap-3 py-4">
                  {botsQuery.isError ? (
                    <>
                      <span role="alert">{m.common_requestFailed()}</span>
                      <ErrorCorrelation error={botsQuery.error} compact />
                      <Button type="button" onClick={() => void botsQuery.refetch()}>{m.common_retry()}</Button>
                    </>
                  ) : (
                    <Spinner size="page" />
                  )}
                </div>
              ) : choosingBot ? (
                <div className="flex flex-col gap-5">
                  <SettingsSection cardClassName="max-h-[42dvh] overflow-y-auto">
                    {existingBots.map((bot) => (
                      <SettingsRow
                        key={bot.id}
                        leading={<BotAvatar bot={bot} alt="" size={32} follow={false} />}
                        label={(
                          <span className="flex min-w-0 items-baseline gap-2">
                            <span className="truncate">{bot.display_name || bot.name || bot.id}</span>
                            {bot.display_name && bot.name && bot.name !== bot.display_name && (
                              <span className="max-w-[45%] truncate text-[13px] text-ink-2">@{bot.name}</span>
                            )}
                          </span>
                        )}
                        disabled={finishing}
                        onClick={() => selectBot(bot)}
                      >
                        <ChevronRight size={16} className="text-ink-3" aria-hidden />
                      </SettingsRow>
                    ))}
                  </SettingsSection>
                  <Button
                    type="button"
                    variant="secondary"
                    size="lg"
                    className="auth-native-cta w-full"
                    leadingIcon={<Plus size={16} aria-hidden />}
                    disabled={finishing}
                    onClick={() => changeBotMode(true)}
                  >
                    {m.bots_createBot()}
                  </Button>
                </div>
              ) : (
                <form onSubmit={handleCreateFirstBot} className="flex flex-col gap-4">
                  <BotAvatarPicker
                    centered
                    value={botAvatar}
                    onChange={handleAvatarPatch}
                    disabled={finishing}
                    seedKey="onboarding-bot-preview"
                  />

                  <div className="flex flex-col gap-1.5">
                    <label htmlFor="onboard-bot-name" className="text-[13px] font-medium text-ink-2">
                      {m.bots_displayName()}
                    </label>
                    <Input
                      id="onboard-bot-name"
                      autoFocus={!isMobile}
                      placeholder={m.bots_displayNamePlaceholder()}
                      value={botName}
                      onChange={(event) => handleBotNameChange(event.target.value)}
                      disabled={finishing}
                      trailing={(
                        <RandomNameButton
                          small
                          name={botName}
                          disabled={finishing}
                          onChange={handleBotNameChange}
                        />
                      )}
                    />
                  </div>

                  <div className="flex flex-col gap-1.5">
                    <span className="text-[13px] font-medium text-ink-2">
                      {m.bots_settings_chatModel()}
                    </span>
                    {catalogError ? (
                      <CalloutBanner
                        tone="danger"
                        description={m.onboarding_bot_model_loadFailed()}
                        action={
                          <Button
                            type="button"
                            variant="secondary"
                            size="xs"
                            onClick={() => void modelsQuery.refetch()}
                          >
                            {m.onboarding_bot_model_retry()}
                          </Button>
                        }
                      />
                    ) : (
                      <ModelSelect
                        value={effectiveModelId}
                        onValueChange={handleModelChange}
                        models={chatModels}
                        teamId={teamId || undefined}
                        placeholder={m.onboarding_bot_model_selectPlaceholder()}
                        noneLabel={!catalogReady && !modelDeferred ? m.onboarding_bot_model_loading() : m.common_none()}
                        disabled={finishing || !catalogReady}
                        invalid={staleChoice}
                        aria-label={m.bots_settings_chatModel()}
                      />
                    )}
                    {!catalogReady && !modelDeferred ? (
                      <Button type="button" variant="ghost" size="xs" disabled={finishing} onClick={() => handleModelChange('')}>
                        {m.bots_create_modelLater()}
                      </Button>
                    ) : (staleChoice || modelDeferred || chatModels.length > 0) && (
                      <p className={cn('text-[12px] leading-relaxed', staleChoice ? 'text-danger' : 'text-ink-3')} role="status">
                        {staleChoice ? m.onboarding_bot_model_stale()
                          : modelDeferred ? m.onboarding_bot_model_deferred()
                            : m.onboarding_bot_model_hint()}
                      </p>
                    )}
                  </div>
                  <Button
                    type="submit"
                    variant="primary"
                    size="lg"
                    className="auth-native-cta mt-2 w-full"
                    disabled={finishing || !canSubmitModel || !botName.trim()}
                  >
                    {createError ? m.bots_create_retry() : m.onboarding_bot_submit()}
                  </Button>
                </form>
              )}
              {includeProviderStep && (
                <div className="flex justify-center">
                  <Button
                    type="button"
                    variant="ghost"
                    disabled={finishing}
                    loading={finishing}
                    onClick={() => void finishOnboarding({ skipBot: true })}
                  >
                    {m.onboarding_skip()}
                  </Button>
                </div>
              )}
            </div>
          )
        ) : (
          <div className="flex flex-col gap-6">
            {includeProviderStep && chatModels.length > 0 && (
              <SettingsSection>
                {ONBOARDING_STARTER_PROMPTS.map((starter) => (
                  <SettingsRow
                    key={starter.id}
                    leading={<StarterIcon kind={starter.icon} />}
                    label={starter.title[locale]}
                    disabled={finishing}
                    onClick={() => void finishOnboarding({ starterPrompt: starter.prompt[locale] })}
                  >
                    <ArrowRight size={15} className="text-ink-3" aria-hidden />
                  </SettingsRow>
                ))}
              </SettingsSection>
            )}
            <div className="flex flex-col items-center gap-2">
              <Button
                type="button"
                variant="primary"
                size="lg"
                className="auth-native-cta w-full"
                loading={finishing}
                disabled={finishing}
                onClick={() => void finishOnboarding()}
              >
                {hasReturnPage ? m.onboarding_complete_resume() : m.onboarding_complete_openChat()}
              </Button>
            </div>
          </div>
        )}
      </OnboardingLayout>
    </TargetScope>
  )
}
